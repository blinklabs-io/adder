// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"syscall"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func TestKafkaSessionErrors(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cause  error
		rejoin bool
	}{
		{"generation", kerr.IllegalGeneration, true},
		{"rebalance", kerr.RebalanceInProgress, true},
		{"member", kerr.UnknownMemberID, true},
		{"new member", kerr.MemberIDRequired, true},
		{"fenced epoch", kerr.FencedMemberEpoch, true},
		{"stale epoch", kerr.StaleMemberEpoch, true},
		{"coordinator", kerr.NotCoordinator, true},
		{"loading", kerr.CoordinatorLoadInProgress, true},
		{"timeout", context.DeadlineExceeded, true},
		{"connection closed", io.ErrUnexpectedEOF, true},
		{"broker restarting", &net.OpError{Op: "dial", Err: syscall.ECONNREFUSED}, true},
		{"authorization", kerr.GroupAuthorizationFailed, false},
		{"invalid session", kerr.InvalidSessionTimeout, false},
		{"static identity", kerr.FencedInstanceID, false},
		{"unknown", errors.New("bad assignment"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &kgo.ErrGroupSession{Err: fmt.Errorf("join: %w", tc.cause)}
			require.Equal(t, tc.rejoin, recoverableSession(err))
		})
	}
}

func TestKafkaMixedPoll(t *testing.T) {
	var in Input
	require.NoError(t, in.StartRun(t.Context(), plugin.BaseConfig{}, func(context.Context) error {
		return nil
	}, plugin.ShutdownHooks{}))
	defer func() { require.NoError(t, in.Stop()) }()
	session := &kgo.ErrGroupSession{Err: kerr.UnknownMemberID}
	record := &kgo.Record{Offset: 42}
	poll := kgo.NewErrFetch(session)
	poll = append(poll, kgo.Fetch{Topics: []kgo.FetchTopic{{
		Partitions: []kgo.FetchPartition{{Records: []*kgo.Record{record}}},
	}}})
	records, err := in.polledRecords(poll)
	require.NoError(t, err)
	require.Equal(t, []*kgo.Record{record}, records)
	select {
	case diagnostic := <-in.ErrorChan():
		require.ErrorIs(t, diagnostic, kerr.UnknownMemberID)
	default:
		t.Fatal("missing session diagnostic")
	}

	// A session notification must not mask a fatal error in the same poll.
	poll = append(poll, kgo.NewErrFetch(kerr.OffsetOutOfRange)...)
	records, err = in.polledRecords(poll)
	require.ErrorIs(t, err, kerr.OffsetOutOfRange)
	require.Empty(t, records)
}

func TestKafkaSessionRecovery(t *testing.T) {
	for _, tc := range []struct {
		name   string
		key    kmsg.Key
		cause  *kerr.Error
		rejoin bool
	}{
		{"heartbeat", kmsg.Heartbeat, kerr.UnknownMemberID, true},
		{"commit unknown member", kmsg.OffsetCommit, kerr.UnknownMemberID, true},
		{"commit stale generation", kmsg.OffsetCommit, kerr.IllegalGeneration, true},
		{"commit during rebalance", kmsg.OffsetCommit, kerr.RebalanceInProgress, true},
		{"commit unauthorized", kmsg.OffsetCommit, kerr.GroupAuthorizationFailed, false},
		{"commit fenced", kmsg.OffsetCommit, kerr.FencedInstanceID, false},
		{"commit recreated topic", kmsg.OffsetCommit, kerr.UnknownTopicID, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkKafkaSession(t, tc.key, tc.cause, tc.rejoin)
		})
	}
}

func checkKafkaSession(t *testing.T, key kmsg.Key, cause *kerr.Error, recoverable bool) {
	t.Helper()
	cfg, client, cluster := newGroupBroker(t)
	in, err := New(cfg)
	require.NoError(t, err)
	delivered := make(chan event.Event, 1)
	in.SetDeliveryHandler(func(ctx context.Context, e event.Event) error {
		if e.Type == event.TypeRollback {
			// The broker may redeliver the record whose commit it rejected.
			return nil
		}
		select {
		case delivered <- e:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	require.NoError(t, in.StartContext(t.Context()))
	t.Cleanup(func() { require.NoError(t, in.Stop()) })

	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	_, err = cluster.WaitGroupStable(ctx, cfg.Group, 1)
	require.NoError(t, err)
	// Only observe joins after the initial assignment has completed.
	rejoin := cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.JoinGroup}, Observe: true})
	cluster.Fault(kfake.Fault{Keys: []kmsg.Key{key}, Err: cause})
	next := int64(1)
	if key == kmsg.OffsetCommit {
		publish(t, client, &kgo.Record{Value: []byte(shutdownEvent)})
		next++
	}
	if !recoverable {
		select {
		case <-in.Failed():
			require.ErrorIs(t, in.Failure(), cause)
			assertCommitted(t, client, cfg, -1)
		case <-ctx.Done():
			t.Fatal("commit failure did not stop consumption")
		}
		return
	}
	select {
	case err := <-in.ErrorChan():
		require.ErrorIs(t, err, cause)
		require.NoError(t, in.Failure(), "lost membership must not terminate the consumer")
	case <-ctx.Done():
		t.Fatal("no group session diagnostic")
	}
	if cause == kerr.RebalanceInProgress {
		// The coordinator also reports an ongoing rebalance on the next heartbeat.
		cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.Heartbeat}, Err: cause})
	}
	require.NoError(t, rejoin.Wait(ctx, 1))
	const body = `{"type":"input.transaction","timestamp":"2026-01-01T00:00:00Z","payload":{"blockHash":"","inputs":[],"outputs":[],"fee":93}}`
	publish(t, client, &kgo.Record{Value: []byte(body)})
	select {
	case e := <-delivered:
		require.Equal(t, uint64(93), e.Payload.(event.TransactionEvent).Fee)
	case <-in.Failed():
		t.Fatalf("consumer failed after rejoining: %v", in.Failure())
	case <-ctx.Done():
		t.Fatal("no delivery after rejoining")
	}
	waitForOffset(t, client, cfg, next)
	require.NoError(t, in.Failure())
}
