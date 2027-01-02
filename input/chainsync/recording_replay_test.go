// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/input/chainsync"
	"github.com/blinklabs-io/adder/input/kafka"
	"github.com/blinklabs-io/adder/internal/kafkatest"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kversion"
)

func TestKafkaRecordingReplay(t *testing.T) {
	brokers := plugin.SplitAndTrim(os.Getenv("ADDER_TEST_KAFKA_BROKERS"))
	if len(brokers) == 0 {
		t.Skip("set ADDER_TEST_KAFKA_BROKERS to run the Kafka recording and replay test")
	}
	topic := fmt.Sprintf("adder-replay-%d", time.Now().UnixNano())
	chainsync.CreateRecordingTopic(t, brokers, topic)
	live, firstBlockTime := chainsync.ExerciseRecorder(t, func() (func(context.Context, []byte) error, func()) {
		client, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.AllowIdempotentProduceCancellation())
		require.NoError(t, err)
		return chainsync.KafkaPublisher(client, topic), client.Close
	})

	// Both peers and producers have stopped. The lost acknowledgement
	// suppressed live delivery of the first block, but Kafka accepted it.
	cfg := kafka.Config{
		Brokers: brokers, Topic: topic, Group: topic + "-worker",
		Replay: &kafka.ReplayConfig{RecordingID: "feed", StatePath: filepath.Join(t.TempDir(), "worker.sqlite")},
	}
	probe, err := kgo.NewClient(kgo.SeedBrokers(brokers...), kgo.MaxVersions(kversion.V3_7_0()))
	require.NoError(t, err)
	t.Cleanup(probe.Close)
	interrupted := errors.New("worker interrupted at rollback")
	for attempt := range 2 {
		in, err := kafka.New(cfg)
		require.NoError(t, err)
		want := live
		if attempt == 0 {
			want = live[1:] // The same block is reapplied after the rollback.
		}
		got := make([]event.Event, 0, len(want))
		in.SetDeliveryHandler(func(_ context.Context, evt event.Event) error {
			if attempt == 0 && evt.Type == event.TypeRollback {
				return interrupted
			}
			got = append(got, evt)
			return nil
		})
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		require.NoError(t, in.StartContext(ctx))
		t.Cleanup(func() {
			cancel()
			require.NoError(t, in.Stop())
		})
		if attempt == 0 {
			select {
			case <-in.Failed():
			case <-ctx.Done():
				t.Fatal("worker did not stop at the rollback")
			}
		} else {
			// The final callback precedes the checkpoint and commit. Wait
			// for the marker, block, duplicate, rollback and reapplied block.
			kafkatest.WaitForOffset(t, probe, topic, cfg.Group, 5)
		}
		err = in.Stop()
		cancel()
		require.NoError(t, err)
		if attempt == 0 {
			require.ErrorIs(t, in.Failure(), interrupted)
			next, err := kafkatest.Committed(t.Context(), probe, topic, cfg.Group)
			require.NoError(t, err)
			require.Equal(t, int64(3), next)
		} else {
			require.NoError(t, in.Failure())
		}
		require.Len(t, got, len(want))
		for i, evt := range want {
			if attempt == 0 {
				evt.Timestamp = firstBlockTime
			}
			requireReplayEvent(t, evt, got[i])
		}
	}
}

func requireReplayEvent(t *testing.T, want, got event.Event) {
	t.Helper()
	if !want.Timestamp.Equal(got.Timestamp) {
		t.Fatalf("replay changed %s timestamp from %s to %s", want.Type, want.Timestamp, got.Timestamp)
	}
	require.Equal(t, want.Context, got.Context)
	require.IsType(t, want.Payload, got.Payload)
	// These ledger values are intentionally omitted from the event JSON.
	switch v := want.Payload.(type) {
	case event.BlockEvent:
		block := got.Payload.(event.BlockEvent).Block
		require.NotNil(t, block)
		require.Equal(t, v.Block.Cbor(), block.Cbor())
	case event.TransactionEvent:
		tx := got.Payload.(event.TransactionEvent).Transaction
		require.NotNil(t, tx)
		require.Equal(t, v.Transaction.Cbor(), tx.Cbor())
	}
	expected, err := json.Marshal(want)
	require.NoError(t, err)
	actual, err := json.Marshal(got)
	require.NoError(t, err)
	require.Equal(t, string(expected), string(actual))
}
