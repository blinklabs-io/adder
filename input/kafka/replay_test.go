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
	"slices"
	"strings"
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
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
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
	// The mainnet fixture has one vote delegation in transaction 22.
	want := []string{event.TypeBlock}
	for i := range 25 {
		want = append(want, event.TypeTransaction)
		if i == 22 {
			want = append(want, event.TypeGovernance)
		}
	}
	if !slices.Equal(want, seen) {
		t.Fatalf("replay must deliver 25 transactions and governance after transaction 22, got %d events", len(seen))
	}
	// Restart before the offset commit, then retry the same producer write.
	worker = load()
	require.NoError(t, run(1, block))
	require.NoError(t, run(2, block))
	require.Len(t, seen, len(want))
	retry := load().saved
	require.NotNil(t, retry)
	if retry.Offset != 2 || retry.Sequence != 1 {
		t.Fatalf("retry should advance only the offset to 2, got offset %d sequence %d", retry.Offset, retry.Sequence)
	}
	disconnected := block
	disconnected.Sequence = 2
	if err := run(3, disconnected); !errors.Is(err, ErrReplayGap) {
		t.Fatalf("expected replay gap for block with wrong predecessor, got %v", err)
	}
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
	var firstBlockEvents int
	cfg.Replay = &ReplayConfig{RecordingID: "feed", StatePath: filepath.Join(t.TempDir(), "worker.db"), Apply: func(_ context.Context, prev []byte, record chainsync.Record, events []event.Event) ([]byte, error) {
		steps = append(steps, record.Sequence)
		switch record.Kind {
		case chainsync.RecordBlock:
			if record.Sequence == 1 {
				firstBlockEvents = len(events)
			}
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
	var firstTimestamp int64
	transactions, err := eventfilter.Compile([]string{event.TypeTransaction})
	require.NoError(t, err)
	newConsumer := func() *Input {
		in, err := New(cfg)
		require.NoError(t, err)
		// A filtered-out rollback must still run Apply and advance state.
		callback := subscription.Filter(transactions, func(_ context.Context, evt event.Event) error {
			if deliveries == 0 {
				firstTimestamp = evt.Timestamp.UnixNano()
			}
			deliveries++
			return nil
		})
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
	if firstBlockEvents != 27 {
		t.Fatalf("Apply expected a block, 25 transactions and one governance event, got %d events", firstBlockEvents)
	}
	require.Equal(t, 25, deliveries)
	if firstTimestamp != block.UnixNano {
		t.Fatalf("replay timestamp %d does not match recorded timestamp %d", firstTimestamp, block.UnixNano)
	}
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
	require.Equal(t, 50, deliveries)
	require.Equal(t, []uint64{0, 1, 2, 3}, steps)

	restored, err := openReplay(cfg)
	require.NoError(t, err)
	defer func() { require.NoError(t, restored.close()) }()
	require.NotNil(t, restored.saved)
	require.Equal(t, int64(4), restored.saved.Offset)
	require.Equal(t, uint64(3), restored.saved.Sequence)
	require.Equal(t, block.Point, restored.saved.Point)
	require.Equal(t, block.Point.Hash, restored.saved.State)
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
	start, block, _ := recording(t)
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

	// The start expired. Save its successor, lose the commit, then restart
	// with the group's unchanged offset pointing at the expired marker.
	msg := operation(t, 8, block)
	deliveries := 0
	handle := func(context.Context, event.Event) error { deliveries++; return nil }
	require.NoError(t, in.worker.process(t.Context(), msg, handle))
	require.Equal(t, 27, deliveries)
	in.worker, err = openReplay(cfg)
	require.NoError(t, err)
	in.worker.first = 8
	got, err = assign(7)
	require.NoError(t, err)
	require.Equal(t, int64(8), got)
	require.NoError(t, in.worker.process(t.Context(), msg, handle))
	require.Equal(t, 27, deliveries, "redelivered checkpoint ran the handlers again")

	// Once that block also expires, only its successor is required.
	in.worker.first = 9
	got, err = assign(7)
	require.NoError(t, err)
	require.Equal(t, int64(9), got)
	for _, at := range []int64{6, 10} {
		_, err = assign(at)
		require.ErrorIs(t, err, ErrReplayGap)
	}
	in.worker.first = 10
	_, err = assign(7)
	require.ErrorIs(t, err, ErrReplayGap)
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

func TestKafkaReplayChecksChainAndGroupBeforeDelivery(t *testing.T) {
	cfg, client := newTestTopic(t)
	marker, block, _ := recording(t)
	marker.Point.Hash = bytes.Repeat([]byte{0x42}, 32)
	publish(t, client, operation(t, 0, marker), operation(t, 1, block))
	// The first run commits the marker and rejects a disconnected block.
	// A fresh checkpoint must then reject the existing group position.
	for _, reason := range []string{"block does not extend the checkpoint", "group offset 1 does not match worker checkpoint"} {
		p, err := plugin.GetPlugin(plugin.PluginTypeInput, "kafka", map[string]any{
			"brokers": strings.Join(cfg.Brokers, ","),
			"topic":   cfg.Topic, "group": cfg.Group, "recording-id": marker.RecordingID,
			"state-path": filepath.Join(t.TempDir(), "worker.db"),
		})
		require.NoError(t, err)
		in := p.(*Input)
		in.SetDeliveryHandler(func(context.Context, event.Event) error {
			return errors.New("delivered a disconnected block")
		})
		failure := replayFailure(t, in)
		if !errors.Is(failure, ErrReplayGap) || !strings.Contains(failure.Error(), reason) {
			t.Fatalf("expected replay gap %q, got %v", reason, failure)
		}
		requireMarkerOnly(t, client, cfg)
	}
}

func TestKafkaReplayStoreFailureStopsCommit(t *testing.T) {
	cfg, client := newTestTopic(t)
	marker, block, rollback := recording(t)
	publish(t, client, operation(t, 0, marker), operation(t, 1, block), operation(t, 2, rollback))
	store, err := state.NewSqliteStore(":memory:")
	require.NoError(t, err)
	defer func() { require.NoError(t, store.Close()) }()
	storage := &failingStore{Store: store}
	cfg.Replay = &ReplayConfig{RecordingID: marker.RecordingID, Store: storage}
	in, err := New(cfg)
	require.NoError(t, err)
	full := errors.New("disk full while checkpointing block")
	in.SetDeliveryHandler(func(_ context.Context, e event.Event) error {
		switch e.Type {
		case event.TypeBlock:
			storage.err = full
		case event.TypeRollback:
			return errors.New("advanced to rollback after a failed checkpoint")
		}
		return nil
	})
	if failure := replayFailure(t, in); !errors.Is(failure, full) {
		t.Fatalf("expected block storage error, got %v", failure)
	}
	requireMarkerOnly(t, client, cfg)
	worker, err := openReplay(cfg)
	require.NoError(t, err)
	require.NotNil(t, worker.saved)
	require.Equal(t, marker.Point, worker.saved.Point)
	require.Zero(t, worker.saved.Sequence)
}

func replayFailure(t *testing.T, in *Input) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	// A fast assignment failure can also be reported during startup.
	if err := in.StartContext(ctx); err != nil {
		return err
	}
	defer func() { require.NoError(t, in.Stop()) }()
	select {
	case <-in.Failed():
		return in.Failure()
	case <-ctx.Done():
		t.Fatal("worker did not report the replay failure")
		return ctx.Err()
	}
}

func requireMarkerOnly(t *testing.T, client *kgo.Client, cfg Config) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	offset, err := committed(ctx, client, cfg)
	require.NoError(t, err)
	if offset != 1 {
		t.Fatalf("expected only the marker committed after replay failed, next offset %d", offset)
	}
	req := kmsg.NewPtrDescribeGroupsRequest()
	req.Groups = []string{cfg.Group}
	resp, err := req.RequestWith(ctx, client)
	require.NoError(t, err)
	require.Len(t, resp.Groups, 1)
	require.NoError(t, kerr.ErrorForCode(resp.Groups[0].ErrorCode))
	require.Empty(t, resp.Groups[0].Members, "failed replay left a member in the group")
}
