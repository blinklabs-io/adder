// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/plugin"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func TestKafkaRecordingRecovery(t *testing.T) {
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
	c := mustConfiguredPlugin(t, config).(*ChainSync)
	require.Nil(t, c.stateStore)
	require.NotNil(t, c.kafkaRecording)
	for range 2 {
		var err error
		c.recorder, err = c.kafkaRecording.open(t.Context())
		require.NoError(t, err)
		require.NotNil(t, c.kafkaRecording.client)
		require.Equal(t, kgo.AllISRAcks(), c.kafkaRecording.client.OptValue(kgo.RequiredAcks))
		require.NoError(t, c.closeRecording())
		require.Nil(t, c.recorder)
		require.Nil(t, c.kafkaRecording.client)
	}
}

func TestKafkaPublisherRejectsUnconfirmedAcks(t *testing.T) {
	client, err := kgo.NewClient(kgo.DisableIdempotentWrite(), kgo.RequiredAcks(kgo.NoAck()))
	require.NoError(t, err)
	defer client.Close()
	err = KafkaPublisher(client, "events")(t.Context(), []byte("data"))
	require.ErrorContains(t, err, "acks=all")
}
