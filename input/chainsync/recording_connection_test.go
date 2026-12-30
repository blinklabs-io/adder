// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"net"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/blinklabs-io/adder/plugintest"
	ouroboros "github.com/blinklabs-io/gouroboros"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/protocol/blockfetch"
	ochainsync "github.com/blinklabs-io/gouroboros/protocol/chainsync"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
	mock "github.com/blinklabs-io/ouroboros-mock"
	"github.com/stretchr/testify/require"
)

func TestRecordingDisconnectDuringPublish(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newFakeStore()
		start := ochainsync.Tip{Point: mustPoint(t, 11, testHashA)}
		rollback := mustPoint(t, 10, testHashB)
		entered := make(chan struct{})
		cancelled := make(chan struct{})
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		var published [][]byte
		rec, err := NewRecorder(store, "feed", func(ctx context.Context, data []byte) error {
			published = append(published, data)
			if len(published) == 2 {
				close(entered)
				<-ctx.Done()
				close(cancelled)
				<-release
				return ctx.Err()
			}
			return nil
		})
		require.NoError(t, err)
		c := New(WithRecorder(rec), WithNetworkMagic(mock.MockNetworkMagic), WithAutoReconnect(true))
		plugintest.StartBase(t, &c.Base, chainSyncBaseConfig())
		defer func() { _ = c.Stop() }()
		defer unblock()
		peer := recordingPeer(t, c, false, start, c.handleRollForward,
			mock.ChainSyncRequestNext(true), mock.ChainSyncRollBackward(true, rollback, start))
		// The library may suppress an idle peer's disconnect until its
		// callbacks return. Deliver the loss to the supervisor immediately.
		disconnected := make(chan error)
		c.Go(func() { c.superviseConnection(c.Context(), disconnected) })
		<-entered
		require.NoError(t, peer.Close())
		close(disconnected)
		synctest.Wait()
		time.Sleep(connCloseTimeout + time.Millisecond)
		synctest.Wait()
		require.ErrorIs(t, c.Failure(), context.DeadlineExceeded)
		<-cancelled
		stopped := make(chan error, 1)
		go func() { stopped <- c.Stop() }()
		synctest.Wait()
		require.Empty(t, stopped, "shutdown released a recorder with a live callback")
		require.Len(t, published, 2)
		require.Equal(t, 3, store.setCalls)
		unblock()
		require.NoError(t, <-stopped)

		restarted, err := NewRecorder(store, "feed", rec.publish)
		require.NoError(t, err)
		point, err := restarted.begin(t.Context(), mock.MockNetworkMagic, nil)
		require.NoError(t, err)
		require.Equal(t, rollback, point)
		require.Len(t, published, 3)
		require.Equal(t, published[1], published[2])
	})
}

func recordingPeer(
	t *testing.T,
	c *ChainSync,
	ntn bool,
	start ochainsync.Tip,
	forward ochainsync.RollForwardFunc,
	replies ...mock.ConversationEntry,
) net.Conn {
	t.Helper()
	handshake := mock.ConversationEntryHandshakeNtCResponse
	if ntn {
		handshake = mock.ConversationEntryHandshakeNtNResponse
	}
	steps := []mock.ConversationEntry{
		mock.ConversationEntryHandshakeRequestGeneric, handshake,
		mock.ChainSyncFindIntersect(!ntn, nil), mock.ChainSyncIntersectNotFound(!ntn, start),
		mock.ChainSyncFindIntersect(!ntn, []ocommon.Point{start.Point}), mock.ChainSyncIntersectFound(!ntn, start.Point, start),
	}
	peer := mock.NewConnection(mock.ProtocolRoleClient, append(steps, replies...))
	require.NoError(t, peer.SetDeadline(time.Now().Add(30*time.Second)))
	cfg, err := ochainsync.NewConfig(
		ochainsync.WithRollBackwardFunc(c.handleRollBackward),
		ochainsync.WithRollForwardFunc(forward),
		ochainsync.WithPipelineLimit(2),
	)
	require.NoError(t, err)
	fetch, err := blockfetch.NewConfig(
		blockfetch.WithBlockFunc(c.handleBlockFetchBlock),
		blockfetch.WithBatchDoneFunc(c.handleBlockFetchBatchDone),
	)
	require.NoError(t, err)
	conn, err := ouroboros.New(
		ouroboros.WithNetworkMagic(mock.MockNetworkMagic),
		ouroboros.WithNodeToNode(ntn),
		ouroboros.WithConnection(peer),
		ouroboros.WithChainSyncConfig(cfg),
		ouroboros.WithBlockFetchConfig(fetch),
	)
	require.NoError(t, err)
	c.setConn(conn)
	client := conn.ChainSync().Client
	client.Start()
	if ntn {
		conn.BlockFetch().Client.Start()
	}
	require.NoError(t, c.syncFromCursor(c.Context(), client))
	return peer
}

func TestRecordingFailedBatchBeforePipelinedRollback(t *testing.T) {
	blockType, block := recordingBlock(t)
	start := ochainsync.Tip{Point: ocommon.NewPoint(block.SlotNumber()-1, block.PrevHash().Bytes())}
	first := ocommon.NewPoint(block.SlotNumber(), block.Hash().Bytes())
	next, err := ledger.NewConwayBlockHeaderFromCbor(block.Header().Cbor())
	require.NoError(t, err)
	next.Body.BlockNumber++
	next.Body.Slot++
	next.Body.PrevHash = block.Hash()
	raw, err := cbor.Encode(next)
	require.NoError(t, err)
	next.SetCbor(raw)
	second := ocommon.NewPoint(next.SlotNumber(), next.Hash().Bytes())
	tip := ochainsync.Tip{Point: mustPoint(t, second.Slot+1, testHashB), BlockNumber: block.BlockNumber() + 2}
	header, err := mock.ChainSyncRollForwardNtN(ledger.BlockHeaderTypeConway, 0, block.Cbor(), tip)
	require.NoError(t, err)
	full, err := mock.BlockFetchBlockResponse(blockType, block.Cbor())
	require.NoError(t, err)
	partial, err := cbor.Encode([]cbor.RawMessage{raw})
	require.NoError(t, err)
	missing, err := mock.ChainSyncRollForwardNtN(ledger.BlockHeaderTypeConway, 0, partial, tip)
	require.NoError(t, err)
	store := newFakeStore()
	var published []Record
	rec, err := NewRecorder(store, "feed", func(_ context.Context, data []byte) error {
		record, err := DecodeRecord(data)
		if err == nil {
			published = append(published, record)
		}
		return err
	})
	require.NoError(t, err)
	c := New(WithRecorder(rec), WithNetworkMagic(mock.MockNetworkMagic))
	plugintest.StartBase(t, &c.Base, chainSyncBaseConfig())
	defer func() { require.NoError(t, c.Stop()) }()
	results := make(chan error, 2)
	forward := func(ctx ochainsync.CallbackContext, typ uint, data any, tip ochainsync.Tip) error {
		err := c.handleRollForward(ctx, typ, data, tip)
		results <- err
		return err
	}
	// After the first successful fetch the client is two blocks behind.
	// Send both replies before ending the second batch without its block.
	recordingPeer(t, c, true, start, forward,
		mock.ChainSyncRequestNext(false), header,
		mock.BlockFetchRequestRange(first, first), mock.BlockFetchStartBatch(), full, mock.BlockFetchBatchDone(),
		mock.ChainSyncRequestNext(false), mock.ChainSyncRequestNext(false),
		missing, mock.ChainSyncRollBackward(false, start.Point, tip),
		mock.BlockFetchRequestRange(second, second), mock.BlockFetchStartBatch(), mock.BlockFetchBatchDone(),
	)
	timeout := time.After(10 * time.Second)
	for i := range 2 {
		select {
		case err := <-results:
			if i == 0 {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "batch completed before requested range end")
			}
		case <-timeout:
			t.Fatalf("missing header fetch result %d", i)
		}
	}
	require.NoError(t, c.Stop())
	require.Len(t, published, 2)
	require.Equal(t, RecordStart, published[0].Kind)
	require.Equal(t, RecordBlock, published[1].Kind)
	require.Equal(t, block.Cbor(), published[1].BlockCBOR)
	restarted, err := NewRecorder(store, "feed", rec.publish)
	require.NoError(t, err)
	point, err := restarted.begin(t.Context(), mock.MockNetworkMagic, nil)
	require.NoError(t, err)
	require.Equal(t, first, point)
	require.Equal(t, uint64(1), restarted.cursor.Sequence)
}
