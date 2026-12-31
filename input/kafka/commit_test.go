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

func TestKafkaCommitUnavailableCoordinator(t *testing.T) {
	const topic = "adder-stalled-commit"
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, topic))
	require.NoError(t, err)
	t.Cleanup(cluster.Close)
	cfg := Config{Brokers: cluster.ListenAddrs(), Group: "consumer", Topic: topic}
	client, err := kgo.NewClient(kgo.SeedBrokers(cfg.Brokers...),
		kgo.MaxVersions(kversion.V3_7_0()), kgo.DefaultProduceTopic(topic))
	require.NoError(t, err)
	t.Cleanup(client.Close)
	publish(t, client, &kgo.Record{Value: []byte(shutdownEvent)})
	committing := make(chan struct{})
	cluster.ControlKey(int16(kmsg.OffsetCommit), func(kmsg.Request) (kmsg.Response, error, bool) {
		close(committing)
		return nil, nil, true // Withhold the reply without advancing the group offset.
	})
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
