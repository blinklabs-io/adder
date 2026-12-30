// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	eventfilter "github.com/blinklabs-io/adder/filter/event"
	"github.com/blinklabs-io/adder/input/chainsync"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/adder/state"
	"github.com/blinklabs-io/adder/subscription"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/protocol/blockfetch"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
)

func recording(t *testing.T) (chainsync.Record, chainsync.Record, chainsync.Record) {
	t.Helper()
	data, err := os.ReadFile("../utxorpc/testdata/mainnet_nativebytes.hex")
	require.NoError(t, err)
	raw, err := hex.DecodeString(string(bytes.TrimSpace(data)))
	require.NoError(t, err)
	var wrapped blockfetch.WrappedBlock
	_, err = cbor.DecodeExact(raw, &wrapped)
	require.NoError(t, err)
	block, err := ledger.NewBlockFromCbor(wrapped.Type, wrapped.RawBlock)
	require.NoError(t, err)
	start := chainsync.Record{Version: chainsync.RecordVersion, RecordingID: "feed", NetworkMagic: 764824073, Kind: chainsync.RecordStart, Point: ocommon.NewPoint(block.SlotNumber()-1, block.PrevHash().Bytes()), UnixNano: 123}
	forward := start
	forward.Sequence, forward.Kind, forward.Point = 1, chainsync.RecordBlock, ocommon.NewPoint(block.SlotNumber(), block.Hash().Bytes())
	forward.BlockType, forward.BlockCBOR = wrapped.Type, wrapped.RawBlock
	rollback := start
	rollback.Sequence, rollback.Kind = 2, chainsync.RecordRollback
	return start, forward, rollback
}

func operation(t *testing.T, offset int64, r chainsync.Record) *kgo.Record {
	t.Helper()
	raw, err := cbor.Encode(&r)
	require.NoError(t, err)
	return &kgo.Record{Offset: offset, Value: raw}
}

type failingStore struct {
	state.Store
	err error
}

func (s *failingStore) Set(key string, raw []byte) error {
	if s.err != nil {
		return s.err
	}
	return s.Store.Set(key, raw)
}

func TestReplayCheckpoint(t *testing.T) {
	start, block, rollback := recording(t)
	store, err := state.NewSqliteStore(":memory:")
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	storage := &failingStore{Store: store}
	cfg := Config{Group: "g", Topic: "topic", Replay: &ReplayConfig{RecordingID: "feed", Store: storage}}
	load := func() *replayWorker {
		worker, err := openReplay(cfg)
		require.NoError(t, err)
		return worker
	}
	worker := load()
	var seen []string
	handle := func(_ context.Context, e event.Event) error { seen = append(seen, e.Type); return nil }
	run := func(offset int64, r chainsync.Record) error {
		return worker.process(t.Context(), operation(t, offset, r), handle)
	}
	require.ErrorIs(t, run(0, block), ErrReplayGap)
	require.NoError(t, run(0, start))
	storage.err = errors.New("disk is full")
	require.ErrorIs(t, run(1, block), storage.err)
	require.Equal(t, uint64(0), load().saved.Sequence)
	storage.err = nil
	seen = make([]string, 0)
	require.NoError(t, run(1, block))
	want, err := block.Events()
	require.NoError(t, err)
	require.Len(t, seen, len(want))
	for n, e := range want {
		require.Equal(t, e.Type, seen[n])
	}
	// Restart before the offset commit, then retry the same producer write.
	worker = load()
	require.NoError(t, run(1, block))
	require.NoError(t, run(2, block))
	require.Len(t, seen, len(want))
	for name, change := range map[string]func(*chainsync.Record){
		"gap":        func(r *chainsync.Record) { r.Sequence++ },
		"foreign ID": func(r *chainsync.Record) { r.RecordingID = "other" },
		"network":    func(r *chainsync.Record) { r.NetworkMagic++ },
		"conflict":   func(r *chainsync.Record) { r.Sequence = 1 },
		"future":     func(r *chainsync.Record) { r.Point.Slot += 2 },
	} {
		t.Run(name, func(t *testing.T) {
			bad := rollback
			change(&bad)
			require.ErrorIs(t, run(3, bad), ErrReplayGap)
		})
	}
	deep := rollback
	deep.Point.Slot--
	require.ErrorIs(t, run(3, deep), ErrBeforeStart)
	require.Equal(t, block.Point, load().saved.Point)
	require.Len(t, seen, len(want))
	require.NoError(t, run(3, rollback))
	require.Equal(t, start.Point, load().saved.Point)
	require.Equal(t, event.TypeRollback, seen[len(seen)-1])
	block.Sequence = 3
	require.NoError(t, run(4, block))
	require.Len(t, seen, len(want)*2+1)
}

func TestReplayConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "replay.db")
	for _, opts := range []map[string]any{
		{"recording-id": "feed"},
		{"state-path": path},
		{"recording-id": "feed", "state-path": ":memory:"},
		{"recording-id": "feed", "state-path": "file:test?mode=memory"},
	} {
		opts["group"] = "audit"
		_, err := plugin.GetPlugin(plugin.PluginTypeInput, "kafka", opts)
		require.Error(t, err)
	}
	_, err := plugin.GetPlugin(plugin.PluginTypeInput, "kafka", map[string]any{"group": "audit", "recording-id": "feed", "state-path": path})
	require.NoError(t, err)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestKafkaReplayAndFollow(t *testing.T) {
	cfg, client := newTestTopic(t)
	marker, block, rollback := recording(t)
	var steps []uint64
	cfg.Replay = &ReplayConfig{RecordingID: "feed", StatePath: filepath.Join(t.TempDir(), "worker.db"), Apply: func(_ context.Context, prev []byte, record chainsync.Record, _ []event.Event) ([]byte, error) {
		steps = append(steps, record.Sequence)
		switch record.Kind {
		case chainsync.RecordBlock:
			if len(prev) != 0 {
				return nil, errors.New("block already applied")
			}
			return record.Point.Hash, nil
		case chainsync.RecordRollback:
			if !bytes.Equal(prev, block.Point.Hash) {
				return nil, errors.New("block missing on rollback")
			}
			return nil, nil
		}
		return prev, nil
	}}
	var deliveries int
	transactions, err := eventfilter.Compile([]string{event.TypeTransaction})
	require.NoError(t, err)
	newConsumer := func() *Input {
		in, err := New(cfg)
		require.NoError(t, err)
		// A filtered-out rollback must still run Apply and advance state.
		callback := subscription.Filter(transactions, func(_ context.Context, _ event.Event) error { deliveries++; return nil })
		in.SetDeliveryHandler(plugin.DeliveryHandler(callback))
		t.Cleanup(func() { require.NoError(t, in.Stop()) })
		return in
	}
	empty := newConsumer()
	require.ErrorIs(t, empty.StartContext(t.Context()), ErrReplayGap)
	publish(t, client, operation(t, 0, marker), operation(t, 1, block))
	first := newConsumer()
	require.NoError(t, first.StartContext(t.Context()))
	waitForOffset(t, client, cfg, 2)
	require.NoError(t, first.Stop())
	once := deliveries
	require.Positive(t, once)
	publish(t, client, operation(t, 2, block), operation(t, 3, rollback))
	second := newConsumer()
	require.NoError(t, second.StartContext(t.Context()))
	waitForOffset(t, client, cfg, 4)
	reapply := block
	reapply.Sequence = 3
	publish(t, client, operation(t, 4, reapply))
	waitForOffset(t, client, cfg, 5)
	gap := rollback
	gap.Sequence = 5
	publish(t, client, operation(t, 5, gap))
	select {
	case <-second.Failed():
		require.ErrorIs(t, second.Failure(), ErrReplayGap)
	case <-time.After(10 * time.Second):
		t.Fatal("no recording gap reported")
	}
	require.NoError(t, second.Stop())
	waitForOffset(t, client, cfg, 5)
	require.Equal(t, once*2, deliveries)
	require.Equal(t, []uint64{0, 1, 2, 3}, steps)
}

func TestReplayFailuresLeaveTheCheckpointUntouched(t *testing.T) {
	marker, block, _ := recording(t)
	store, err := state.NewSqliteStore(":memory:")
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	sentinel := errors.New("not confirmed")
	cfg := Config{Group: "reports", Topic: "chain", Replay: &ReplayConfig{RecordingID: "feed", Store: store}}
	load := func() *replayWorker {
		worker, err := openReplay(cfg)
		require.NoError(t, err)
		return worker
	}
	worker := load()
	worker.config.Apply = func(context.Context, []byte, chainsync.Record, []event.Event) ([]byte, error) {
		return []byte("baseline"), nil
	}
	require.NoError(t, worker.process(t.Context(), operation(t, 0, marker), nil))
	unchanged := func() {
		got := load().saved
		require.NotNil(t, got)
		require.Equal(t, marker.Point, got.Point)
		require.Equal(t, uint64(0), got.Sequence)
		require.Equal(t, []byte("baseline"), got.State)
		require.Equal(t, got, worker.saved)
	}
	msg := operation(t, 1, block)
	worker.config.Apply = func(_ context.Context, data []byte, _ chainsync.Record, _ []event.Event) ([]byte, error) {
		data[0] = 'X'
		return nil, sentinel
	}
	require.ErrorIs(t, worker.process(t.Context(), msg, nil), sentinel)
	unchanged()
	worker.config.Apply = nil
	require.ErrorIs(t, worker.process(t.Context(), msg, func(context.Context, event.Event) error { return sentinel }), sentinel)
	unchanged()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	require.ErrorIs(t, worker.process(ctx, msg, func(context.Context, event.Event) error { cancel(); return nil }), context.Canceled)
	unchanged()
	msg.Partition = 1
	require.ErrorIs(t, worker.process(t.Context(), msg, nil), ErrReplayGap)
	unchanged()
	require.Error(t, worker.process(t.Context(), &kgo.Record{Value: []byte("bad record")}, nil))
	unchanged()
	require.NoError(t, store.Set(worker.key, []byte("bad checkpoint")))
	_, err = openReplay(cfg)
	require.ErrorContains(t, err, "decode replay checkpoint")
}

func TestReplayAssignment(t *testing.T) {
	store, err := state.NewSqliteStore(":memory:")
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	cfg := Config{Brokers: []string{"127.0.0.1:9092"}, Group: "alerts", Topic: "chain", Replay: &ReplayConfig{RecordingID: "feed", Store: store}}
	in, err := New(cfg)
	require.NoError(t, err)
	in.worker, err = openReplay(cfg)
	require.NoError(t, err)
	assign := func(offset int64) (int64, error) {
		out, err := in.replayOffset(t.Context(), map[string]map[int32]kgo.Offset{cfg.Topic: {0: kgo.NewOffset().At(offset)}})
		if err != nil {
			return 0, err
		}
		return out[cfg.Topic][0].EpochOffset().Offset, nil
	}
	_, err = assign(5)
	require.ErrorIs(t, err, ErrReplayGap)
	start, _, _ := recording(t)
	require.NoError(t, in.worker.process(t.Context(), operation(t, 7, start), nil))
	for _, tc := range []struct{ at, want int64 }{{-2, 8}, {7, 7}, {8, 8}} {
		got, err := assign(tc.at)
		require.NoError(t, err)
		require.Equal(t, tc.want, got)
	}
	in.worker.first = 8
	got, err := assign(7)
	require.NoError(t, err)
	require.Equal(t, int64(8), got)
	for _, at := range []int64{6, 9} {
		_, err = assign(at)
		require.ErrorIs(t, err, ErrReplayGap)
	}
}

func TestReplayRejectsBackwardBlock(t *testing.T) {
	start, block, _ := recording(t)
	start.Point.Slot = block.Point.Slot + 1
	cfg := Config{Group: "reports", Topic: "chain", Replay: &ReplayConfig{RecordingID: "feed", StatePath: filepath.Join(t.TempDir(), "db")}}
	w, err := openReplay(cfg)
	require.NoError(t, err)
	require.NoError(t, w.process(t.Context(), operation(t, 0, start), nil))
	called := false
	w.config.Apply = func(context.Context, []byte, chainsync.Record, []event.Event) ([]byte, error) {
		called = true
		return nil, nil
	}
	err = w.process(t.Context(), operation(t, 1, block), func(context.Context, event.Event) error { called = true; return nil })
	require.NoError(t, w.close())
	require.ErrorIs(t, err, ErrReplayGap)
	require.False(t, called)
	reopened, err := openReplay(cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, reopened.close()) }()
	require.NotNil(t, reopened.saved)
	require.Equal(t, start.Point, reopened.saved.Point)
	require.Zero(t, reopened.saved.Sequence)
}

func TestReplayFromOrigin(t *testing.T) {
	var origin ocommon.Point
	zero := ocommon.NewPoint(0, bytes.Repeat([]byte{1}, 32))
	require.True(t, before(origin, zero))
	require.False(t, before(zero, origin))
	require.False(t, before(origin, origin))
	cfg := Config{Group: "reports", Topic: "chain", Replay: &ReplayConfig{RecordingID: "feed", StatePath: filepath.Join(t.TempDir(), "db")}}
	w, err := openReplay(cfg)
	require.NoError(t, err)
	cp := checkpoint{Version: chainsync.RecordVersion, RecordingID: "feed", Sequence: 1, Offset: 1, Start: origin, Point: zero}
	require.NoError(t, w.save(t.Context(), &cp))
	require.NoError(t, w.close())
	w, err = openReplay(cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, w.close()) }()
	rollback := chainsync.Record{Version: chainsync.RecordVersion, RecordingID: "feed", Kind: chainsync.RecordRollback, Sequence: 2, Point: origin}
	require.NoError(t, w.process(t.Context(), operation(t, 2, rollback), func(context.Context, event.Event) error { return nil }))
	require.Equal(t, origin, w.saved.Point)
	cp.Sequence = 0
	raw, err := cbor.Encode(&cp)
	require.NoError(t, err)
	require.NoError(t, w.store.Set(w.key, raw))
	require.ErrorContains(t, w.restore(), "invalid Kafka replay checkpoint")
}
