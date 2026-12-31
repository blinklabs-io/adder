// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/input/chainsync"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/adder/state"
	"github.com/blinklabs-io/gouroboros/cbor"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
	"github.com/twmb/franz-go/pkg/kgo"
)

var (
	// ErrReplayGap indicates a missing or inconsistent portion of the recording.
	ErrReplayGap = errors.New("ChainSync recording gap")
	// ErrBeforeStart indicates a fork that cannot be resolved from this recording.
	ErrBeforeStart = errors.New("rollback predates the recorded starting point")
)

// ReplayConfig selects ChainSync recordings instead of published JSON events.
// Supply either a persistent SQLite StatePath or a caller-owned Store.
// Only one active worker may own a checkpoint.
type ReplayConfig struct {
	RecordingID string
	StatePath   string
	Store       state.Store
	// Apply computes the next application state from the previous state and
	// every operation, including start and rollback, before output selection.
	// Treat the record and events as read-only. Avoid external effects here.
	// On error the previous checkpoint remains authoritative.
	Apply func(context.Context, []byte, chainsync.Record, []event.Event) ([]byte, error)
}

func (r ReplayConfig) validate() error {
	if strings.TrimSpace(r.RecordingID) == "" || (r.StatePath == "") == (r.Store == nil) {
		return errors.New("replay requires a recording ID and either a state path or a store")
	}
	if p := r.StatePath; p != "" && (strings.TrimSpace(p) == "" || p == ":memory:" || strings.HasPrefix(p, "file:") || strings.Contains(p, "?")) {
		return errors.New("replay requires a persistent SQLite file")
	}
	return nil
}

// The record digest distinguishes an identical retry from a conflicting use
// of the same recording ID and sequence. A second Kafka offset is possible
// when an acknowledgement was lost after the broker accepted a write.
type checkpoint struct {
	cbor.StructAsArray
	Version      uint
	RecordingID  string
	NetworkMagic uint32
	Sequence     uint64
	Start        ocommon.Point
	StartOffset  int64
	Point        ocommon.Point
	Offset       int64
	Digest       [sha256.Size]byte
	State        []byte
}

type replayWorker struct {
	config ReplayConfig
	key    string
	store  state.Store
	saved  *checkpoint
	first  int64 // earliest retained offset at startup
}

func openReplay(cfg Config) (*replayWorker, error) {
	r := *cfg.Replay
	w := &replayWorker{config: r, store: r.Store, key: fmt.Sprintf("kafka-replay:%s:%q:%q", cfg.Topic, cfg.Group, r.RecordingID)}
	if w.store == nil {
		store, err := state.NewSqliteStore(r.StatePath)
		if err != nil {
			return nil, fmt.Errorf("open replay state: %w", err)
		}
		w.store = store
	}
	if err := w.restore(); err != nil {
		return nil, errors.Join(err, w.close())
	}
	return w, nil
}

func (w *replayWorker) close() error {
	if w.config.Store == nil {
		return w.store.Close()
	}
	return nil
}

func (w *replayWorker) restore() error {
	raw, ok, err := w.store.Get(w.key)
	if err != nil {
		return fmt.Errorf("read replay checkpoint: %w", err)
	}
	if !ok {
		return nil
	}
	var cp checkpoint
	if _, err := cbor.DecodeUntrustedExact(raw, &cp); err != nil {
		return fmt.Errorf("decode replay checkpoint: %w", err)
	}
	if cp.Version != chainsync.RecordVersion || cp.RecordingID != w.config.RecordingID ||
		cp.StartOffset < 0 || cp.Offset < cp.StartOffset || cp.Offset == math.MaxInt64 ||
		cp.Sequence > math.MaxInt64 || int64(cp.Sequence) > cp.Offset-cp.StartOffset ||
		!validPoint(cp.Start) || !validPoint(cp.Point) || before(cp.Point, cp.Start) ||
		(cp.Sequence == 0 && (cp.Point.Slot != cp.Start.Slot || !bytes.Equal(cp.Point.Hash, cp.Start.Hash))) {
		return errors.New("invalid Kafka replay checkpoint")
	}
	w.saved = &cp
	return nil
}

func validPoint(p ocommon.Point) bool {
	return len(p.Hash) == 32 || (p.Slot == 0 && p.Hash == nil)
}

// Origin sorts before every concrete block, including a block at slot zero.
// A different hash at the boundary is on another branch.
func before(p, start ocommon.Point) bool {
	if start.Hash == nil {
		return false
	}
	if p.Hash == nil {
		return true
	}
	return p.Slot < start.Slot || (p.Slot == start.Slot && !bytes.Equal(p.Hash, start.Hash))
}

func (w *replayWorker) process(ctx context.Context, msg *kgo.Record, handle plugin.DeliveryHandler) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	rec, err := chainsync.DecodeRecord(msg.Value)
	if err != nil {
		return fmt.Errorf("decode recording: %w", err)
	}
	if msg.Partition != 0 || rec.RecordingID != w.config.RecordingID {
		return fmt.Errorf("%w: unexpected partition or recording ID", ErrReplayGap)
	}
	next := checkpoint{
		Version: rec.Version, RecordingID: rec.RecordingID, NetworkMagic: rec.NetworkMagic, Sequence: rec.Sequence,
		Start: rec.Point, StartOffset: msg.Offset, Point: rec.Point, Offset: msg.Offset,
		Digest: sha256.Sum256(msg.Value),
	}
	if prev := w.saved; prev != nil {
		if rec.Sequence == prev.Sequence && next.Digest == prev.Digest {
			if msg.Offset == prev.Offset {
				return nil
			}
			if msg.Offset < prev.Offset {
				return fmt.Errorf("%w: offset moved backwards", ErrReplayGap)
			}
			retry := *prev
			retry.Offset = msg.Offset
			return w.save(ctx, &retry)
		}
		if msg.Offset <= prev.Offset || rec.NetworkMagic != prev.NetworkMagic || rec.Sequence != prev.Sequence+1 {
			return fmt.Errorf("%w: expected %s sequence %d after offset %d, got sequence %d", ErrReplayGap, prev.RecordingID, prev.Sequence+1, prev.Offset, rec.Sequence)
		}
		if rec.Kind == chainsync.RecordBlock && (rec.Point.Slot < prev.Point.Slot || before(rec.Point, prev.Start)) {
			return fmt.Errorf("%w: block precedes its checkpoint", ErrReplayGap)
		}
		next.Start = prev.Start
		next.StartOffset = prev.StartOffset
		next.State = prev.State
		if rec.Kind == chainsync.RecordRollback {
			if before(rec.Point, prev.Start) {
				return ErrBeforeStart
			}
			if before(prev.Point, rec.Point) {
				return fmt.Errorf("%w: invalid rollback target", ErrReplayGap)
			}
		}
	} else if rec.Kind != chainsync.RecordStart {
		return fmt.Errorf("%w: missing start marker before sequence %d", ErrReplayGap, rec.Sequence)
	}
	events, err := rec.Events()
	if err != nil {
		return err
	}
	if rec.Kind == chainsync.RecordBlock && w.saved != nil && len(w.saved.Point.Hash) > 0 {
		if len(events) == 0 {
			return fmt.Errorf("%w: no reconstructed block", ErrReplayGap)
		}
		block, ok := events[0].Payload.(event.BlockEvent)
		if !ok || block.Block == nil || !bytes.Equal(block.Block.PrevHash().Bytes(), w.saved.Point.Hash) {
			return fmt.Errorf("%w: block does not extend the checkpoint", ErrReplayGap)
		}
	}
	if apply := w.config.Apply; apply != nil {
		updated, err := apply(ctx, bytes.Clone(next.State), rec, events)
		if err != nil {
			return fmt.Errorf("apply recording sequence %d: %w", rec.Sequence, err)
		}
		next.State = bytes.Clone(updated)
	}
	for _, e := range events {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := handle(ctx, e); err != nil {
			return err
		}
	}
	return w.save(ctx, &next)
}

func (w *replayWorker) save(ctx context.Context, next *checkpoint) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	raw, err := cbor.Encode(next)
	if err != nil {
		return fmt.Errorf("encode replay checkpoint: %w", err)
	}
	if err := w.store.Set(w.key, raw); err != nil {
		return fmt.Errorf("save replay checkpoint: %w", err)
	}
	w.saved = next
	return nil
}
