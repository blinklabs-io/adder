// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"context"
	"log/slog"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"
)

const shutdownEvent = `{"type":"input.rollback","timestamp":"2026-01-01T00:00:00Z","payload":{"slotNumber":0,"blockHash":""}}`

func TestKafkaCommitAfterCancellation(t *testing.T) {
	cfg, client := newTestTopic(t)
	in, err := New(cfg)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	in.SetDeliveryHandler(func(context.Context, event.Event) error {
		// Cancel just before the final successful handler returns, so
		// the commit always starts with a canceled polling context.
		cancel()
		return nil
	})
	require.NoError(t, in.StartContext(ctx))
	publish(t, client, &kgo.Record{Value: []byte(shutdownEvent)})
	stopAtCommit(t, in, ctx.Done())
	assertCommitted(t, client, cfg, 1)
}

func newGroupBroker(t *testing.T) (Config, *kgo.Client, *kfake.Cluster) {
	t.Helper()
	const topic = "adder-group"
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
	require.NoError(t, err)
	t.Cleanup(cluster.Close)
	cfg := Config{Brokers: cluster.ListenAddrs(), Group: "consumer", Topic: topic}
	client, err := kgo.NewClient(kgo.SeedBrokers(cfg.Brokers...),
		kgo.MaxVersions(kversion.V3_7_0()), kgo.DefaultProduceTopic(topic))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	return cfg, client, cluster
}

func withholdFirstCommit(t *testing.T) (Config, *kgo.Client, <-chan struct{}) {
	t.Helper()
	cfg, client, cluster := newGroupBroker(t)
	publish(t, client, &kgo.Record{Value: []byte(shutdownEvent)})
	committing := make(chan struct{})
	cluster.ControlKey(int16(kmsg.OffsetCommit), func(kmsg.Request) (kmsg.Response, error, bool) {
		close(committing)
		return nil, nil, true // Withhold the reply without advancing the group offset.
	})
	return cfg, client, committing
}

func TestKafkaCommitCoordinatorRecovery(t *testing.T) {
	cfg, client, committing := withholdFirstCommit(t)
	in, err := New(cfg)
	require.NoError(t, err)
	var delivered []string
	in.SetDeliveryHandler(func(_ context.Context, e event.Event) error {
		delivered = append(delivered, e.Type)
		return nil
	})
	require.NoError(t, in.StartContext(t.Context()))
	t.Cleanup(func() { require.NoError(t, in.Stop()) })
	select {
	case <-committing:
	case <-time.After(10 * time.Second):
		t.Fatal("consumer did not attempt the first commit")
	}
	select {
	case diagnostic := <-in.ErrorChan():
		require.ErrorContains(t, diagnostic, "commit Kafka offsets")
		require.ErrorIs(t, diagnostic, context.DeadlineExceeded)
		require.NoError(t, in.Failure(), "a commit timeout must not terminate the consumer")
	case <-time.After(10 * time.Second):
		t.Fatal("missing commit timeout diagnostic")
	}
	// A later batch must not be needed to advance the first offset.
	waitForOffset(t, client, cfg, 1)
	const next = `{"type":"input.transaction","timestamp":"2026-01-01T00:00:01Z","payload":{"blockHash":"","inputs":[],"outputs":[],"fee":93}}`
	publish(t, client, &kgo.Record{Value: []byte(next)})
	waitForOffset(t, client, cfg, 2)
	require.NoError(t, in.Stop())
	require.NoError(t, in.Failure())
	require.Equal(t, []string{event.TypeRollback, event.TypeTransaction}, delivered)
}

func TestKafkaCommitRetryReleasesRebalance(t *testing.T) {
	for _, cause := range []*kerr.Error{kerr.CoordinatorLoadInProgress, kerr.NetworkException} {
		t.Run(cause.Message, func(t *testing.T) {
			checkCommitRebalance(t, cause)
		})
	}
}

func checkCommitRebalance(t *testing.T, cause *kerr.Error) {
	t.Helper()
	cfg, client, cluster := newGroupBroker(t)
	in, err := New(cfg)
	require.NoError(t, err)
	in.SetDeliveryHandler(func(context.Context, event.Event) error { return nil })
	require.NoError(t, in.StartContext(t.Context()))
	t.Cleanup(func() { require.NoError(t, in.Stop()) })

	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	_, err = cluster.WaitGroupStable(ctx, cfg.Group, 1)
	require.NoError(t, err)
	commits := cluster.Fault(kfake.Fault{
		Keys: []kmsg.Key{kmsg.OffsetCommit}, Err: cause, Count: -1,
	})
	publish(t, client, &kgo.Record{Value: []byte(shutdownEvent)})
	require.NoError(t, commits.Wait(ctx, 1))
	select {
	case diagnostic := <-in.ErrorChan():
		require.ErrorContains(t, diagnostic, "commit Kafka offsets")
		if cause == kerr.NetworkException {
			require.ErrorIs(t, diagnostic, cause)
		}
		require.NoError(t, in.Failure())
	case <-ctx.Done():
		t.Fatal("consumer did not reach the commit retry loop")
	}

	// Keep rejecting commits until the pending rebalance can proceed.
	rejoin := cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.JoinGroup}, Observe: true})
	cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Heartbeat}, Err: kerr.UnknownMemberID})
	require.NoError(t, rejoin.Wait(ctx, 1), "commit retries blocked the group rejoin")
	assertCommitted(t, client, cfg, -1)
	commits.Remove()
	waitForOffset(t, client, cfg, 1)
	require.NoError(t, in.Failure())
}

func TestKafkaCommitUnavailableCoordinator(t *testing.T) {
	cfg, client, committing := withholdFirstCommit(t)
	in, err := New(cfg)
	require.NoError(t, err)
	var warnings bytes.Buffer
	in.SetLogger(slog.New(slog.NewTextHandler(&warnings, &slog.HandlerOptions{Level: slog.LevelWarn})))
	in.SetDeliveryHandler(func(context.Context, event.Event) error { return nil })
	require.NoError(t, in.StartContext(t.Context()))
	diagnostics := in.ErrorChan()
	stopAtCommit(t, in, committing)
	diagnostic := <-diagnostics
	require.ErrorContains(t, diagnostic, "commit Kafka offsets")
	require.ErrorIs(t, diagnostic, context.DeadlineExceeded)
	require.Contains(t, warnings.String(), "commit Kafka offsets")
	assertCommitted(t, client, cfg, -1)
}

func stopAtCommit(t *testing.T, in *Input, ready <-chan struct{}) {
	t.Helper()
	select {
	case <-ready:
	case <-in.Failed():
		t.Errorf("consumer failed: %v", in.Failure())
	case <-time.After(10 * time.Second):
		t.Error("consumer did not reach the final commit")
	}
	stopped := make(chan error, 1)
	go func() { stopped <- in.Stop() }()
	select {
	case err := <-stopped:
		require.NoError(t, err)
		require.NoError(t, in.Failure())
	case <-time.After(5 * time.Second):
		t.Fatal("consumer did not stop during the final commit")
	}
}
