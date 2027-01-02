// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	nodefixture "github.com/blinklabs-io/adder/internal/plugintest"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	ochainsync "github.com/blinklabs-io/gouroboros/protocol/chainsync"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func newRecordingTopic(t *testing.T) ([]string, string) {
	t.Helper()
	brokers := plugin.SplitAndTrim(os.Getenv("ADDER_TEST_KAFKA_BROKERS"))
	topic := fmt.Sprintf("adder-recording-%d", time.Now().UnixNano())
	if len(brokers) == 0 {
		cluster, err := kfake.NewCluster(kfake.SeedTopics(1, topic))
		require.NoError(t, err)
		t.Cleanup(cluster.Close)
		brokers = cluster.ListenAddrs()
	} else {
		createRecordingTopic(t, brokers, topic)
	}
	return brokers, topic
}

func TestKafkaRecordingRecovery(t *testing.T) {
	brokers, topic := newRecordingTopic(t)
	exerciseRecorder(t, func() (func(context.Context, []byte) error, func()) {
		client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.AllowIdempotentProduceCancellation())
		require.NoError(t, err)
		return KafkaPublisher(client, topic), client.Close
	})
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{
		topic: {0: kgo.NewOffset().AtStart()},
	}))
	require.NoError(t, err)
	defer client.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	var records [][]byte
	for len(records) < 5 {
		fetches := client.PollFetches(ctx)
		require.NoError(t, fetches.Err())
		fetches.EachRecord(func(record *kgo.Record) {
			require.Equal(t, topic, record.Topic)
			require.Equal(t, []byte("adder.chainsync"), record.Key)
			require.Equal(t, int64(len(records)), record.Offset)
			records = append(records, record.Value)
		})
	}
	checkRecording(t, records)
}

func TestKafkaRecordingOversizedBlockRecovery(t *testing.T) {
	blockType, block := recordingBlock(t)
	// Give every input of the fixture's largest transaction the same
	// compressible asset bundle. The producer limit applies before compression.
	names := make(map[cbor.ByteString]common.MultiAssetTypeOutput)
	for i := range 768 {
		names[cbor.NewByteString([]byte(fmt.Sprintf("%032d", i)))] = big.NewInt(1)
	}
	assets := common.NewMultiAsset(map[common.Blake2b224]map[cbor.ByteString]common.MultiAssetTypeOutput{
		common.NewBlake2b224([]byte("policy")): names,
	})
	addr, err := common.NewAddress(testAddress)
	require.NoError(t, err)
	resolved := make([]*ResolvedTransactionOutput, len(block.Transactions()[7].Inputs()))
	for i := range resolved {
		resolved[i] = &ResolvedTransactionOutput{AddressField: addr, AmountField: 2_000_000, AssetsField: &assets}
	}
	record := Record{
		Kind: RecordBlock, Point: ocommon.NewPoint(block.SlotNumber(), block.Hash().Bytes()),
		BlockType: blockType, BlockCBOR: block.Cbor(), ResolvedInputs: map[uint32][]*ResolvedTransactionOutput{7: resolved},
	}
	brokers, topic := newRecordingTopic(t)
	path := filepath.Join(t.TempDir(), "feed.sqlite")
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	open := func(limit int) *ChainSync {
		t.Helper()
		c := mustConfiguredPlugin(t, map[string]any{
			"recording-id": "feed", "recording-topic": topic, "recording-brokers": strings.Join(brokers, ","),
			"state-path": path, "recording-batch-max-bytes": limit,
		}).(*ChainSync)
		rec, err := c.kafkaRecording.open(ctx)
		require.NoError(t, err)
		c.recorder = rec
		t.Cleanup(func() { require.NoError(t, c.closeRecording()) })
		return c
	}
	pending := func(rec *Recorder) []byte {
		t.Helper()
		raw, ok, err := rec.store.Get(rec.key())
		require.NoError(t, err)
		require.True(t, ok)
		var saved recordingCursor
		_, err = cbor.DecodeExact(raw, &saved)
		require.NoError(t, err)
		require.Equal(t, record.Point, saved.Point)
		return saved.Pending
	}
	const limit = 1_000_012
	first := open(limit)
	_, err = first.recorder.begin(ctx, recordingMagic, func() (*ochainsync.Tip, error) {
		return &ochainsync.Tip{Point: ocommon.NewPoint(block.SlotNumber()-1, block.PrevHash().Bytes())}, nil
	})
	require.NoError(t, err)
	require.ErrorIs(t, first.recorder.append(ctx, record), kerr.MessageTooLarge)
	want := pending(first.recorder)
	require.Greater(t, len(want), limit)
	require.NoError(t, first.closeRecording())

	restarted := open(2 << 20)
	point, err := restarted.recorder.begin(ctx, recordingMagic, func() (*ochainsync.Tip, error) {
		return nil, errors.New("restart unexpectedly requested a new tip")
	})
	require.NoError(t, err)
	require.Equal(t, record.Point, point)
	require.Zero(t, len(pending(restarted.recorder)))
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{
		topic: {0: kgo.NewOffset().At(1)},
	}))
	require.NoError(t, err)
	defer client.Close()
	fetches := client.PollRecords(ctx, 1)
	require.NoError(t, fetches.Err())
	require.Len(t, fetches.Records(), 1)
	got := fetches.Records()[0]
	if got.Offset != 1 || !bytes.Equal(want, got.Value) {
		t.Fatalf("expected the %d pending bytes at offset 1, got %d bytes at offset %d", len(want), len(got.Value), got.Offset)
	}
}

func createRecordingTopic(t *testing.T, brokers []string, topic string) {
	t.Helper()
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	create := kmsg.NewPtrCreateTopicsRequest()
	create.Topics = []kmsg.CreateTopicsRequestTopic{{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}}
	created, err := create.RequestWith(ctx, client)
	require.NoError(t, err)
	require.Len(t, created.Topics, 1)
	require.NoError(t, kerr.ErrorForCode(created.Topics[0].ErrorCode))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 15*time.Second)
		defer cancel()
		del := kmsg.NewPtrDeleteTopicsRequest()
		del.TopicNames = []string{topic}
		del.Topics = []kmsg.DeleteTopicsRequestTopic{{Topic: &topic}}
		deleted, err := del.RequestWith(ctx, client)
		require.NoError(t, err)
		require.Len(t, deleted.Topics, 1)
		require.NoError(t, kerr.ErrorForCode(deleted.Topics[0].ErrorCode))
	})
}

func TestMSKRecordingConfiguration(t *testing.T) {
	cfg := map[string]any{"recording-msk-iam": true}
	_, err := plugin.GetPlugin(plugin.PluginTypeInput, "chainsync", cfg)
	require.ErrorContains(t, err, "recording-id, recording-topic and recording-brokers")

	cfg["recording-id"] = "feed"
	cfg["recording-topic"] = "operations"
	cfg["recording-brokers"] = "127.0.0.1:9098"
	cfg["state-path"] = filepath.Join(t.TempDir(), "feed.sqlite")
	_, err = plugin.GetPlugin(plugin.PluginTypeInput, "chainsync", cfg)
	require.ErrorContains(t, err, "recording-tls must be enabled for MSK IAM")

	cfg["recording-tls"] = true
	_, err = plugin.GetPlugin(plugin.PluginTypeInput, "chainsync", cfg)
	require.NoError(t, err)
}

func TestKafkaRecordingConfiguration(t *testing.T) {
	config := map[string]any{
		"recording-id":      "feed",
		"recording-topic":   "operations",
		"recording-brokers": "127.0.0.1:9092",
		"recording-tls":     true,
		"state-path":        filepath.Join(t.TempDir(), "feed.sqlite"),
	}
	for _, bad := range []map[string]any{
		{"recording-id": ""},
		{"recording-topic": "bad/topic"},
		{"recording-brokers": "broker"},
		{"recording-batch-max-bytes": 511},
		{"recording-batch-max-bytes": 100<<20 + 1},
		{"intersect-tip": false},
		{"intersect-point": "1." + testHashA},
		{"state-path": ""},
		{"state-path": ":memory:"},
		{"state-path": "file:mem?mode=memory"},
	} {
		cfg := maps.Clone(config)
		maps.Copy(cfg, bad)
		_, err := plugin.GetPlugin(plugin.PluginTypeInput, "chainsync", cfg)
		require.Error(t, err, "%v", bad)
	}
	// An unusable state file must fail startup before dialing the node.
	badPath := maps.Clone(config)
	badPath["state-path"] = t.TempDir()
	badPath["socket-path"] = filepath.Join(t.TempDir(), "missing.sock")
	source := mustConfiguredPlugin(t, badPath).(*ChainSync)
	if err := source.StartContext(t.Context()); err == nil || !strings.Contains(err.Error(), "recording state-path") {
		t.Fatalf("startup must open recording state before dialing the node, got %v", err)
	}

	c := mustConfiguredPlugin(t, config).(*ChainSync)
	require.Nil(t, c.stateStore)
	require.NotNil(t, c.kafkaRecording)
	require.True(t, c.kafkaRecording.auth.TLS)
	require.False(t, c.kafkaRecording.auth.MSKIAM)
	require.Equal(t, int32(16<<20), c.kafkaRecording.batchBytes)
	for _, size := range []int{512, 100 << 20} {
		cfg := maps.Clone(config)
		cfg["recording-batch-max-bytes"] = size
		source := mustConfiguredPlugin(t, cfg).(*ChainSync)
		require.Equal(t, size, int(source.kafkaRecording.batchBytes))
	}
	brokers, topic := newRecordingTopic(t)
	config["recording-brokers"] = strings.Join(brokers, ",")
	config["recording-topic"] = topic
	config["recording-tls"] = false
	config["address"] = nodefixture.Node(t)
	config["network-magic"] = uint(42)
	config["ntc-tcp"] = true
	c = mustConfiguredPlugin(t, config).(*ChainSync)
	t.Cleanup(func() { require.NoError(t, c.Stop()) })
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	for range 2 {
		require.NoError(t, c.StartContext(ctx))
		if c.recorder == nil || c.kafkaRecording.client == nil {
			t.Fatal("configured ChainSync started without a recorder or Kafka producer")
		}
		require.Equal(t, kgo.AllISRAcks(), c.kafkaRecording.client.OptValue(kgo.RequiredAcks))
		require.NoError(t, c.Stop())
		if c.recorder != nil || c.kafkaRecording.client != nil {
			t.Fatal("stopped ChainSync retained its recorder or Kafka producer")
		}
	}

	// Neither run received a block. Exactly one start marker must be
	// durable across both starts and identify the configured recording.
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.ConsumePartitions(map[string]map[int32]kgo.Offset{
		topic: {0: kgo.NewOffset().AtStart()},
	}))
	require.NoError(t, err)
	defer client.Close()
	req := kmsg.NewPtrListOffsetsRequest()
	partition := kmsg.NewListOffsetsRequestTopicPartition()
	partition.Timestamp = -1
	req.Topics = []kmsg.ListOffsetsRequestTopic{{Topic: topic, Partitions: []kmsg.ListOffsetsRequestTopicPartition{partition}}}
	resp, err := req.RequestWith(ctx, client)
	require.NoError(t, err)
	require.Len(t, resp.Topics, 1)
	require.Len(t, resp.Topics[0].Partitions, 1)
	end := resp.Topics[0].Partitions[0]
	require.NoError(t, kerr.ErrorForCode(end.ErrorCode))
	if end.Offset != 1 {
		t.Fatalf("expected one Kafka start marker across two starts, got end offset %d", end.Offset)
	}
	fetches := client.PollRecords(ctx, 1)
	require.NoError(t, fetches.Err())
	records := fetches.Records()
	require.Len(t, records, 1)
	marker, err := DecodeRecord(records[0].Value)
	require.NoError(t, err)
	if marker.Kind != RecordStart || marker.RecordingID != "feed" {
		t.Fatalf("expected a start marker for feed, got %q for %q", marker.Kind, marker.RecordingID)
	}
}

type publishDeadline chan time.Time

func (d publishDeadline) OnProduceRecordBuffered(r *kgo.Record) {
	deadline, _ := r.Context.Deadline()
	d <- deadline
}

func TestRecordingProbePreservesPublishTimeout(t *testing.T) {
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, "feed"))
	require.NoError(t, err)
	t.Cleanup(cluster.Close)
	probe := make(chan time.Time, 1)
	cluster.ControlKey(int16(kmsg.Metadata), func(req kmsg.Request) (kmsg.Response, error, bool) {
		if topics := req.(*kmsg.MetadataRequest).Topics; topics != nil && len(topics) == 0 {
			probe <- time.Now()
			cluster.DropControl()
		}
		return nil, nil, false
	})
	deadlines := make(publishDeadline, 1)
	client, err := kgo.NewClient(kgo.SeedBrokers(cluster.ListenAddrs()...), kgo.WithHooks(deadlines))
	require.NoError(t, err)
	defer client.Close()
	cfg := kafkaRecording{topic: "feed"}
	cfg.auth.MSKIAM = true
	require.NoError(t, cfg.publisher(client)(t.Context(), []byte("pending")))
	// The write must have its full budget even if the probe was slow.
	require.Len(t, probe, 1)
	require.Len(t, deadlines, 1)
	require.GreaterOrEqual(t, (<-deadlines).Sub(<-probe), 10*time.Second, "the IAM probe shortened the first publish deadline")
}

func TestKafkaPublisherRejectsUnconfirmedAcks(t *testing.T) {
	client, err := kgo.NewClient(kgo.DisableIdempotentWrite(), kgo.RequiredAcks(kgo.NoAck()))
	require.NoError(t, err)
	defer client.Close()
	err = KafkaPublisher(client, "events")(t.Context(), []byte("data"))
	require.ErrorContains(t, err, "acks=all")
}

func TestKafkaPublisherFailureRetainsMarker(t *testing.T) {
	client, err := kgo.NewClient()
	require.NoError(t, err)
	client.Close()
	publish := KafkaPublisher(client, "chain")
	address := nodefixture.Node(t)
	store := newFakeStore()
	attempts := make([][]byte, 0, 2)
	for i, expected := range []int{1, 2, 2} {
		recorder, err := NewRecorder(store, "testing", func(ctx context.Context, data []byte) error {
			attempts = append(attempts, data)
			if i == 0 {
				return publish(ctx, data)
			}
			return nil
		})
		require.NoError(t, err)
		source := New(WithAddress(address), WithNetworkMagic(42), WithNtcTcp(true), WithRecorder(recorder))
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		err = source.StartContext(ctx)
		if len(attempts) != expected {
			t.Errorf("startup %d returned after %d marker attempts, want %d", i+1, len(attempts), expected)
		}
		require.NoError(t, source.Stop())
		cancel()
		if i == 0 {
			if !errors.Is(err, kgo.ErrClientClosed) {
				t.Fatalf("closed Kafka publisher must fail ChainSync startup, got %v", err)
			}
		} else {
			require.NoError(t, err)
		}
	}
	// The failed marker is retried once and the acknowledged one stays put.
	if len(attempts) != 2 {
		t.Fatalf("expected one marker and one retry after failed publication, got %d attempts", len(attempts))
	}
	require.Equal(t, attempts[0], attempts[1])
	marker, err := DecodeRecord(attempts[1])
	require.NoError(t, err)
	require.Equal(t, RecordStart, marker.Kind)
	require.Equal(t, uint32(42), marker.NetworkMagic)
	require.Zero(t, marker.Sequence)
}
