// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	eventfilter "github.com/blinklabs-io/adder/filter/event"
	"github.com/blinklabs-io/adder/internal/kafkatest"
	"github.com/blinklabs-io/adder/output/embedded"
	"github.com/blinklabs-io/adder/pipeline"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"
)

func newTestTopic(t *testing.T) (Config, *kgo.Client) {
	t.Helper()
	topic := fmt.Sprintf("adder-%d", time.Now().UnixNano())
	brokers := plugin.SplitAndTrim(os.Getenv("ADDER_TEST_KAFKA_BROKERS"))
	if len(brokers) == 0 {
		cluster, err := kfake.NewCluster(kfake.NumBrokers(1))
		require.NoError(t, err)
		t.Cleanup(cluster.Close)
		brokers = cluster.ListenAddrs()
	}
	// Keep OffsetFetch in topic-name mode for the independent offset probe.
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.MaxVersions(kversion.V3_7_0()), kgo.DefaultProduceTopic(topic))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	create := kmsg.NewPtrCreateTopicsRequest()
	create.Topics = []kmsg.CreateTopicsRequestTopic{{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}}
	created, err := create.RequestWith(ctx, client)
	require.NoError(t, err)
	require.Len(t, created.Topics, 1)
	require.NoError(t, kerr.ErrorForCode(created.Topics[0].ErrorCode))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		del := kmsg.NewPtrDeleteTopicsRequest()
		del.TopicNames = []string{topic}
		del.Topics = []kmsg.DeleteTopicsRequestTopic{{Topic: &topic}}
		deleted, err := del.RequestWith(ctx, client)
		require.NoError(t, err)
		require.Len(t, deleted.Topics, 1)
		require.NoError(t, kerr.ErrorForCode(deleted.Topics[0].ErrorCode))
	})
	return Config{Topic: topic, Group: topic + "-consumer", Brokers: brokers}, client
}

func committed(ctx context.Context, c *kgo.Client, cfg Config) (int64, error) {
	return kafkatest.Committed(ctx, c, cfg.Topic, cfg.Group)
}

func waitForOffset(t *testing.T, c *kgo.Client, cfg Config, offset int64) {
	t.Helper()
	kafkatest.WaitForOffset(t, c, cfg.Topic, cfg.Group, offset)
}

func assertCommitted(t *testing.T, client *kgo.Client, cfg Config, want int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := committed(ctx, client, cfg)
	require.NoError(t, err)
	if got != want {
		t.Fatalf("consumer group committed offset %d, want %d", got, want)
	}
}

func publish(t *testing.T, c *kgo.Client, records ...*kgo.Record) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	require.NoError(t, c.ProduceSync(ctx, records...).FirstErr())
}

func TestKafkaPendingOffsetAndReassignment(t *testing.T) {
	cfg, client := newTestTopic(t)
	miss, err := json.Marshal(event.Event{Type: event.TypeRollback, Payload: event.RollbackEvent{}})
	require.NoError(t, err)
	hit, err := json.Marshal(event.Event{Type: event.TypeTransaction, Payload: event.TransactionEvent{Fee: 80}})
	require.NoError(t, err)
	prefix := make([]*kgo.Record, 80)
	for i := range prefix {
		prefix[i] = &kgo.Record{Value: miss}
	}
	publish(t, client, prefix...)
	type delivery struct {
		owner *pipeline.Pipeline
		fee   uint64
	}
	accepted := make(chan delivery, 2)
	release := make(chan struct{})
	start := func() *pipeline.Pipeline {
		p := pipeline.New()
		in, err := New(cfg)
		require.NoError(t, err)
		p.AddInput(in)
		tx, err := eventfilter.Compile([]string{event.TypeTransaction})
		require.NoError(t, err)
		p.AddFilteredOutput(embedded.New(embedded.WithContextCallbackFunc(func(ctx context.Context, e event.Event) error {
			select {
			case accepted <- delivery{p, e.Payload.(event.TransactionEvent).Fee}:
			case <-ctx.Done():
				return ctx.Err()
			}
			select {
			case <-release:
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})), tx)
		require.NoError(t, p.Start())
		t.Cleanup(func() { require.NoError(t, p.Stop()) })
		return p
	}
	pending := func(p *pipeline.Pipeline) {
		select {
		case <-p.Failed():
			t.Fatalf("consumer failed: %v", p.Failure())
		case got := <-accepted:
			require.Same(t, p, got.owner, "wrong consumer received offset 80")
			require.Equal(t, uint64(80), got.fee)
		case <-time.After(15 * time.Second):
			t.Fatal("consumer did not receive offset 80")
		}
		assertCommitted(t, client, cfg, 80)
	}
	first := start()
	waitForOffset(t, client, cfg, 80)
	publish(t, client, &kgo.Record{Value: hit}, &kgo.Record{Value: miss})
	pending(first)
	require.NoError(t, first.Stop())
	restarted := start()
	pending(restarted)

	// Wait for the broker to see both members while offset 80 is held.
	// Starting another client alone does not establish that it has joined.
	second := start()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	require.EventuallyWithT(t, func(cT *assert.CollectT) {
		req := kmsg.NewPtrDescribeGroupsRequest()
		req.Groups = []string{cfg.Group}
		resp, err := req.RequestWith(ctx, client)
		require.NoError(cT, err)
		require.Len(cT, resp.Groups, 1)
		require.NoError(cT, kerr.ErrorForCode(resp.Groups[0].ErrorCode))
		require.Len(cT, resp.Groups[0].Members, 2)
	}, 15*time.Second, 50*time.Millisecond)
	assertCommitted(t, client, cfg, 80)
	require.Empty(t, accepted)
	require.NoError(t, restarted.Stop())
	pending(second)
	close(release)
	waitForOffset(t, client, cfg, 82)
	publish(t, client, &kgo.Record{Value: []byte("bad JSON")})
	select {
	case <-second.Failed():
		require.ErrorContains(t, second.Failure(), "offset 82")
	case <-time.After(10 * time.Second):
		t.Fatal("malformed record did not fail the consumer")
	}
	require.NoError(t, second.Stop())
	assertCommitted(t, client, cfg, 82)
}

func TestKafkaHandlerFailureStopsPartition(t *testing.T) {
	cfg, client := newTestTopic(t)
	tx := func(fee int) *kgo.Record {
		return &kgo.Record{Value: []byte(fmt.Sprintf(`{"type":"input.transaction","timestamp":"2026-01-01T00:00:00Z","payload":{"blockHash":"","inputs":[],"outputs":[],"fee":%d}}`, fee))}
	}
	// The malformed tail makes a swallowed handler error observable as a
	// failure at offset 2, even if no further valid records arrive.
	publish(t, client, tx(11), tx(29), &kgo.Record{Value: []byte("bad JSON")})
	source, err := New(cfg)
	require.NoError(t, err)
	failure := errors.New("required sink failed")
	var fees []uint64
	source.SetDeliveryHandler(func(_ context.Context, e event.Event) error {
		fee := e.Payload.(event.TransactionEvent).Fee
		fees = append(fees, fee)
		if fee == 29 {
			return failure
		}
		return nil
	})
	require.NoError(t, source.StartContext(t.Context()))
	t.Cleanup(func() { require.NoError(t, source.Stop()) })
	select {
	case <-source.Failed():
	case <-time.After(15 * time.Second):
		t.Fatal("consumer did not report a failure")
	}
	require.NoError(t, source.Stop())
	if len(fees) != 2 || fees[0] != 11 || fees[1] != 29 {
		t.Fatalf("partition delivered fees %v, want [11 29] in offset order", fees)
	}
	if !errors.Is(source.Failure(), failure) {
		t.Fatalf("expected handler failure at offset 1, got %v", source.Failure())
	}
	require.ErrorContains(t, source.Failure(), "partition 0 offset 1")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	got, err := committed(ctx, client, cfg)
	require.NoError(t, err)
	// A completed first record may be in its own batch.
	if got != -1 && got != 1 {
		t.Fatalf("committed offset %d after handler failed at offset 1", got)
	}
}

func TestKafkaStopUnavailableCoordinator(t *testing.T) {
	for _, stage := range []string{"joining", "assigned"} {
		t.Run(stage, func(t *testing.T) {
			const topic = "adder-shutdown"
			cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
			require.NoError(t, err)
			t.Cleanup(cluster.Close)
			cfg := Config{Brokers: cluster.ListenAddrs(), Group: "consumer", Topic: topic}
			ready := make(chan struct{})
			if stage == "joining" {
				cluster.ControlKey(int16(kmsg.JoinGroup), func(kmsg.Request) (kmsg.Response, error, bool) {
					close(ready)
					return nil, nil, true // Hold the join open without sending a response.
				})
			} else {
				producer, err := kgo.NewClient(kgo.SeedBrokers(cfg.Brokers...), kgo.DefaultProduceTopic(topic))
				require.NoError(t, err)
				t.Cleanup(producer.Close)
				body, err := json.Marshal(event.Event{Type: event.TypeRollback, Payload: event.RollbackEvent{}})
				require.NoError(t, err)
				publish(t, producer, &kgo.Record{Value: body})
			}
			in, err := New(cfg)
			require.NoError(t, err)
			in.SetDeliveryHandler(func(ctx context.Context, _ event.Event) error {
				close(ready)
				<-ctx.Done()
				return ctx.Err()
			})
			require.NoError(t, in.StartContext(t.Context()))
			// Bound the wait itself so a stuck LeaveGroup or JoinGroup
			// cannot block the test and its broker cleanup indefinitely.
			defer func() {
				stopped := make(chan error, 1)
				go func() { stopped <- in.Stop() }()
				select {
				case err := <-stopped:
					require.NoError(t, err)
					require.NoError(t, in.Failure())
				case <-time.After(4 * time.Second):
					t.Fatalf("consumer did not stop while %s", stage)
				}
			}()
			select {
			case <-ready:
			case <-in.Failed():
				t.Fatalf("consumer failed: %v", in.Failure())
			case <-time.After(10 * time.Second):
				t.Fatal("consumer did not reach the requested stage")
			}
			if stage == "assigned" {
				cluster.Close()
			}
		})
	}
}

func TestKafkaInputOptions(t *testing.T) {
	for _, opts := range []map[string]any{
		{},
		{"group": " "},
		{"group": "g", "brokers": ""},
		{"group": "g", "topic": "."},
		{"group": "g", "username": "u"},
		{"group": "g", "username": "u", "password": "p"},
	} {
		_, err := plugin.GetPlugin(plugin.PluginTypeInput, "kafka", opts)
		require.Error(t, err)
	}
	in, err := plugin.GetPlugin(plugin.PluginTypeInput, "kafka", map[string]any{"group": "g"})
	require.NoError(t, err)
	require.ErrorContains(t, in.StartContext(t.Context()), "delivery handler")
	require.NoError(t, in.Stop())
}

func TestKafkaInputMSKIAMFlags(t *testing.T) {
	flags := pflag.NewFlagSet("adder", pflag.ContinueOnError)
	require.NoError(t, plugin.PopulateCmdlineOptions(flags))
	require.NoError(t, flags.Parse([]string{
		"--input-kafka-group=reports", "--input-kafka-msk-iam",
		"--input-kafka-recording-id=feed", "--input-kafka-state-path=reports.sqlite",
	}))
	newInput := func() (plugin.ManagedPlugin, error) {
		cfg, err := plugin.ResolveConfig(nil, flags, func(string) (string, bool) { return "", false })
		require.NoError(t, err)
		return cfg.New(plugin.PluginTypeInput, "kafka")
	}
	_, err := newInput()
	require.ErrorContains(t, err, "tls must be enabled for MSK IAM")
	require.NoError(t, flags.Set("input-kafka-tls", "true"))
	_, err = newInput()
	require.NoError(t, err)
	require.NoError(t, flags.Set("input-kafka-password", "secret"))
	_, err = newInput()
	require.ErrorContains(t, err, "msk-iam cannot be combined")
}
