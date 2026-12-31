// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/input/chainsync"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func TestReplayMembershipCommitRecovery(t *testing.T) {
	t.Run("restart", func(t *testing.T) { checkReplayMembership(t, kerr.UnknownMemberID, true) })
	t.Run("rejoin", func(t *testing.T) { checkReplayMembership(t, kerr.IllegalGeneration, false) })
}

func checkReplayMembership(t *testing.T, cause *kerr.Error, restart bool) {
	t.Helper()
	cfg, client, cluster := newGroupBroker(t)
	marker, block, rollback := recording(t)
	cfg.Replay = &ReplayConfig{
		RecordingID: marker.RecordingID, StatePath: filepath.Join(t.TempDir(), "worker.db"),
	}
	var applied []uint64
	cfg.Replay.Apply = func(_ context.Context, prev []byte, op chainsync.Record, _ []event.Event) ([]byte, error) {
		applied = append(applied, op.Sequence)
		return append(prev, byte(op.Sequence)), nil
	}
	start := func() *Input {
		in, err := New(cfg)
		require.NoError(t, err)
		in.SetDeliveryHandler(func(context.Context, event.Event) error { return nil })
		require.NoError(t, in.StartContext(t.Context()))
		t.Cleanup(func() { require.NoError(t, in.Stop()) })
		return in
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	publish(t, client, operation(t, 0, marker))
	in := start()
	waitForOffset(t, client, cfg, 1)
	// Queue both operations before the first rejected commit. The rollback
	// must not replace the durable block while its commit is outstanding.
	rejoin := cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.JoinGroup}, Observe: true})
	fault := cluster.Fault(kfake.Fault{Keys: []kmsg.Key{kmsg.OffsetCommit}, Err: cause, Count: -1})
	publish(t, client, operation(t, 1, block), operation(t, 2, rollback))
	require.NoError(t, fault.Wait(ctx, 2))
	if restart {
		require.NoError(t, in.Stop())
		require.NoError(t, in.Failure())
		require.Equal(t, []uint64{0, 1}, applied)
	} else {
		require.NoError(t, rejoin.Wait(ctx, 1))
	}
	assertCommitted(t, client, cfg, 1)
	fault.Remove()
	if restart {
		in = start()
	}
	waitForOffset(t, client, cfg, 3)
	require.NoError(t, in.Stop())
	require.NoError(t, in.Failure())
	require.Equal(t, []uint64{0, 1, 2}, applied)
	w, err := openReplay(cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, w.close()) }()
	require.NotNil(t, w.saved)
	require.Equal(t, []byte{0, 1, 2}, w.saved.State)
	require.Equal(t, rollback.Point, w.saved.Point)
	require.Equal(t, rollback.Sequence, w.saved.Sequence)
}
