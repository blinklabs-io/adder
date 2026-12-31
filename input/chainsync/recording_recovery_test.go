// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/plugintest"
	"github.com/blinklabs-io/adder/state"
	ouroboros "github.com/blinklabs-io/gouroboros"
	ochainsync "github.com/blinklabs-io/gouroboros/protocol/chainsync"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
	mock "github.com/blinklabs-io/ouroboros-mock"
	"github.com/stretchr/testify/require"
)

// exerciseRecorder loses the reply to an accepted block. The second peer
// accepts only that block's point, so querying the current tip again or
// falling back to any other intersection fails the handshake script.
// The first block's timestamp must come from its published bytes because
// the lost acknowledgement prevents the initial live delivery.
func exerciseRecorder(t *testing.T, publisher func() (func(context.Context, []byte) error, func())) ([]event.Event, time.Time) {
	t.Helper()
	var firstBlockTime time.Time
	var live []event.Event
	path := filepath.Join(t.TempDir(), "record.sqlite")
	blockType, block := recordingBlock(t)
	start := ochainsync.Tip{Point: ocommon.NewPoint(block.SlotNumber()-1, block.PrevHash().Bytes())}
	next := ochainsync.Tip{Point: ocommon.NewPoint(block.SlotNumber(), block.Hash().Bytes()), BlockNumber: block.BlockNumber()}
	forward, err := mock.ChainSyncRollForwardNtC(blockType, block.Cbor(), next)
	require.NoError(t, err)
	ackLost := errors.New("acknowledgement lost")
	for attempt := range 2 {
		func() {
			store, err := state.NewSqliteStore(path)
			require.NoError(t, err)
			defer func() { require.NoError(t, store.Close()) }()
			publish, closeProducer := publisher()
			defer closeProducer()
			rec, err := NewRecorder(store, "feed", func(ctx context.Context, raw []byte) error {
				if err := publish(ctx, raw); err != nil {
					return err
				}
				record, err := DecodeRecord(raw)
				if err != nil {
					return err
				}
				if attempt == 0 && record.Sequence == 1 {
					firstBlockTime = time.Unix(0, record.UnixNano).UTC()
					return ackLost
				}
				return nil
			})
			require.NoError(t, err)
			delivered := make(chan struct{})
			c := New(WithRecorder(rec), WithNetworkMagic(mock.MockNetworkMagic), WithIntersectTip(true),
				WithStatusUpdateFunc(func(status ChainSyncStatus) {
					if status.BlockNumber == next.BlockNumber {
						close(delivered)
					}
				}))
			plugintest.StartBase(t, &c.Base, chainSyncBaseConfig())
			defer func() { require.NoError(t, c.Stop()) }()
			steps := []mock.ConversationEntry{mock.ConversationEntryHandshakeRequestGeneric, mock.ConversationEntryHandshakeNtCResponse}
			if attempt == 0 {
				steps = append(steps,
					mock.ChainSyncFindIntersect(true, nil), mock.ChainSyncIntersectNotFound(true, start),
					mock.ChainSyncFindIntersect(true, []ocommon.Point{start.Point}), mock.ChainSyncIntersectFound(true, start.Point, start))
			} else {
				steps = append(steps,
					mock.ChainSyncFindIntersect(true, []ocommon.Point{next.Point}), mock.ChainSyncIntersectFound(true, next.Point, next),
					mock.ChainSyncRequestNext(true), mock.ChainSyncRollBackward(true, start.Point, next))
			}
			steps = append(steps, mock.ChainSyncRequestNext(true), forward)
			peer := mock.NewConnection(mock.ProtocolRoleClient, steps)
			require.NoError(t, peer.SetDeadline(time.Now().Add(15*time.Second)))
			cfg, err := ochainsync.NewConfig(
				ochainsync.WithRollForwardFunc(c.handleRollForward),
				ochainsync.WithRollBackwardFunc(c.handleRollBackward),
				ochainsync.WithPipelineLimit(1),
			)
			require.NoError(t, err)
			conn, err := ouroboros.New(ouroboros.WithNetworkMagic(mock.MockNetworkMagic), ouroboros.WithConnection(peer), ouroboros.WithChainSyncConfig(cfg))
			require.NoError(t, err)
			c.setConn(conn)
			client := conn.ChainSync().Client
			client.Start()
			require.NoError(t, c.syncFromCursor(c.Context(), client))
			timeout := time.After(15 * time.Second)
			if attempt == 0 {
				select {
				case <-c.Failed():
					require.ErrorIs(t, c.Failure(), ackLost)
					require.Empty(t, c.OutputChan())
				case <-timeout:
					t.Fatal("publication error did not stop the input")
				}
				return
			}
			select {
			case <-delivered:
				// Status advances only after the entire event batch is emitted.
				out := c.OutputChan()
				for range len(out) {
					live = append(live, <-out)
				}
			case <-c.Failed():
				t.Fatalf("recording failed after restart: %v", c.Failure())
			case <-timeout:
				t.Fatal("missing block after restart")
			}
		}()
	}
	require.NotEmpty(t, live)
	require.Equal(t, event.TypeRollback, live[0].Type)
	require.Equal(t, event.RollbackEvent{SlotNumber: start.Point.Slot, BlockHash: block.PrevHash().String()}, live[0].Payload)
	checkFixtureEvents(t, live[1:], block, mock.MockNetworkMagic, false)
	return live, firstBlockTime
}

func checkRecording(t *testing.T, raw [][]byte) {
	t.Helper()
	require.Len(t, raw, 5)
	require.Equal(t, raw[1], raw[2], "pending bytes changed across restart")
	for i, kind := range []string{RecordStart, RecordBlock, RecordBlock, RecordRollback, RecordBlock} {
		record, err := DecodeRecord(raw[i])
		require.NoError(t, err)
		require.Equal(t, "feed", record.RecordingID)
		require.Equal(t, kind, record.Kind)
		require.Equal(t, []uint64{0, 1, 1, 2, 3}[i], record.Sequence)
	}
}

func TestRecordingRestartAfterLostAcknowledgement(t *testing.T) {
	var records [][]byte
	exerciseRecorder(t, func() (func(context.Context, []byte) error, func()) {
		return func(_ context.Context, data []byte) error {
			records = append(records, data)
			return nil
		}, func() {}
	})
	checkRecording(t, records)
}

func TestRecordingStopsOnStateErrors(t *testing.T) {
	store := newFakeStore()
	failure := errors.New("storage failed")
	var published [][]byte
	publish := func(_ context.Context, raw []byte) error {
		published = append(published, raw)
		store.setErr = failure
		return nil
	}
	r, err := NewRecorder(store, "feed", publish)
	require.NoError(t, err)
	tip := func() (*ochainsync.Tip, error) { return &ochainsync.Tip{Point: mustPoint(t, 11, testHashA)}, nil }
	store.setErr = failure
	_, err = r.begin(t.Context(), recordingMagic, tip)
	require.ErrorIs(t, err, failure)
	require.Empty(t, published)
	store.setErr = nil
	_, err = r.begin(t.Context(), recordingMagic, tip)
	require.ErrorIs(t, err, failure)
	require.Len(t, published, 1)
	require.ErrorContains(t, r.append(t.Context(), Record{Kind: RecordRollback}), "pending")
	_, err = r.begin(t.Context(), 1, tip)
	require.ErrorContains(t, err, "network mismatch")
	require.Len(t, published, 1)
	store.setErr = nil
	rec, err := NewRecorder(store, "feed", func(_ context.Context, data []byte) error {
		published = append(published, data)
		return nil
	})
	require.NoError(t, err)
	point, err := rec.begin(t.Context(), recordingMagic, nil)
	require.NoError(t, err)
	require.Equal(t, mustPoint(t, 11, testHashA), point)
	require.Len(t, published, 2)
	require.Equal(t, published[0], published[1])
	_, err = rec.begin(t.Context(), recordingMagic, nil)
	require.NoError(t, err)
	require.Len(t, published, 2)
}
