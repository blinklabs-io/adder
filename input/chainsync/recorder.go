// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/blinklabs-io/adder/state"
	"github.com/blinklabs-io/gouroboros/cbor"
	ochainsync "github.com/blinklabs-io/gouroboros/protocol/chainsync"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
)

// Recorder serializes one ChainSync feed. Only one running input may own a
// given store and recording ID. A failed write stops the run for recovery.
type Recorder struct {
	store   state.Store
	id      string
	publish func(context.Context, []byte) error
	cursor  recordingCursor
}

// A single Store.Set advances the source point together with the exact bytes
// to retry. At most one write awaits confirmation, so no queue scan or
// transaction across separate keys is necessary.
type recordingCursor struct {
	cbor.StructAsArray
	Version      uint
	RecordingID  string
	NetworkMagic uint32
	Sequence     uint64
	Point        ocommon.Point
	Pending      []byte
}

// NewRecorder uses a caller-owned store and stable ID. The publish function
// must honor cancellation, treat the bytes as immutable, and return nil only
// after durable acknowledgement. Retries can deliver the same record twice.
func NewRecorder(store state.Store, id string, publish func(context.Context, []byte) error) (*Recorder, error) {
	if store == nil || strings.TrimSpace(id) == "" || publish == nil {
		return nil, errors.New("recording requires a store, recording ID and publisher")
	}
	return &Recorder{store: store, id: id, publish: publish}, nil
}

// WithRecorder starts a new feed at the tip or resumes a prior recording.
// Do not combine it with WithStateStore or explicit intersection points.
func WithRecorder(recorder *Recorder) ChainSyncOptionFunc {
	return func(c *ChainSync) { c.recorder = recorder }
}

func (r *Recorder) key() string {
	return "chainsync-recording:" + r.id
}

func (r *Recorder) begin(ctx context.Context, magic uint32, tip func() (*ochainsync.Tip, error)) (ocommon.Point, error) {
	if err := ctx.Err(); err != nil {
		return ocommon.Point{}, err
	}
	if r == nil || r.store == nil || r.publish == nil {
		return ocommon.Point{}, errors.New("uninitialized ChainSync recorder")
	}
	raw, found, err := r.store.Get(r.key())
	if err != nil {
		return ocommon.Point{}, fmt.Errorf("read recording cursor: %w", err)
	}
	if !found {
		start, err := tip()
		if err != nil {
			return ocommon.Point{}, fmt.Errorf("read recording start point: %w", err)
		}
		r.cursor = recordingCursor{Version: RecordVersion, RecordingID: r.id, NetworkMagic: magic}
		err = r.append(ctx, Record{Kind: RecordStart, Point: start.Point, UnixNano: time.Now().UnixNano()})
		return start.Point, err
	}
	var saved recordingCursor
	if _, err := cbor.DecodeUntrustedExact(raw, &saved); err != nil {
		return ocommon.Point{}, fmt.Errorf("decode recording cursor: %w", err)
	}
	if saved.Version != RecordVersion || saved.RecordingID != r.id || saved.NetworkMagic != magic || !validPoint(saved.Point) {
		return ocommon.Point{}, errors.New("invalid recording cursor or network mismatch")
	}
	if len(saved.Pending) > 0 {
		record, err := DecodeRecord(saved.Pending)
		if err != nil {
			return ocommon.Point{}, err
		}
		if record.RecordingID != saved.RecordingID || record.NetworkMagic != magic ||
			record.Sequence != saved.Sequence || record.Point.Slot != saved.Point.Slot ||
			!bytes.Equal(record.Point.Hash, saved.Point.Hash) {
			return ocommon.Point{}, errors.New("recording cursor does not match pending record")
		}
	}
	r.cursor = saved
	return saved.Point, r.flush(ctx)
}

func (r *Recorder) append(ctx context.Context, record Record) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if len(r.cursor.Pending) > 0 {
		return errors.New("cannot advance a pending recording")
	}
	record.RecordingID = r.cursor.RecordingID
	record.Version = r.cursor.Version
	record.NetworkMagic = r.cursor.NetworkMagic
	if record.Kind != RecordStart {
		if r.cursor.Sequence == math.MaxUint64 {
			return errors.New("recording sequence exhausted")
		}
		record.Sequence = r.cursor.Sequence + 1
	}
	if err := record.validate(); err != nil {
		return err
	}
	raw, err := cbor.Encode(&record)
	if err != nil {
		return fmt.Errorf("encode recording: %w", err)
	}
	next := r.cursor
	next.Sequence, next.Point, next.Pending = record.Sequence, record.Point, raw
	if err := r.save(next); err != nil {
		return err
	}
	return r.flush(ctx)
}

func (r *Recorder) save(next recordingCursor) error {
	data, err := cbor.Encode(&next)
	if err != nil {
		return fmt.Errorf("encode recording cursor: %w", err)
	}
	if err := r.store.Set(r.key(), data); err != nil {
		return fmt.Errorf("save recording cursor: %w", err)
	}
	r.cursor = next
	return nil
}

func (r *Recorder) flush(ctx context.Context) error {
	if len(r.cursor.Pending) == 0 {
		return nil
	}
	if err := r.publish(ctx, r.cursor.Pending); err != nil {
		return fmt.Errorf("publish recording sequence %d: %w", r.cursor.Sequence, err)
	}
	confirmed := r.cursor
	confirmed.Pending = nil
	return r.save(confirmed)
}

func (c *ChainSync) record(record Record) error {
	err := c.recorder.append(c.Context(), record)
	if err != nil {
		c.Fail(err)
	}
	return err
}
