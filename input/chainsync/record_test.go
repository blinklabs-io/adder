// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/plugintest"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/protocol/blockfetch"
	ochainsync "github.com/blinklabs-io/gouroboros/protocol/chainsync"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
	mock "github.com/blinklabs-io/ouroboros-mock"
	"github.com/stretchr/testify/require"
)

const recordingMagic = 764824073

func recordingBlock(t *testing.T) (uint, ledger.Block) {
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
	return wrapped.Type, block
}

func TestRecordingCapturesBeforeDelivery(t *testing.T) {
	blockType, block := recordingBlock(t)
	p := ocommon.NewPoint(block.SlotNumber()-1, block.PrevHash().Bytes())
	tip := ochainsync.Tip{Point: p}
	for _, mode := range []string{"ntc", "include-cbor", "delayed"} {
		t.Run(mode, func(t *testing.T) {
			store := newFakeStore()
			var records []Record
			var c *ChainSync
			rec, err := NewRecorder(store, "feed", func(_ context.Context, data []byte) error {
				record, err := DecodeRecord(data)
				require.NoError(t, err)
				// Observe the live input at publication, before it emits or
				// modifies the confirmation buffer for this operation.
				require.Empty(t, c.OutputChan())
				if mode == "delayed" && record.Kind == RecordRollback {
					require.Len(t, c.delayBuffer, 1)
				} else {
					require.Empty(t, c.delayBuffer)
				}
				raw, ok, err := store.Get("chainsync-recording:feed")
				require.NoError(t, err)
				require.True(t, ok)
				var cursor recordingCursor
				_, err = cbor.DecodeExact(raw, &cursor)
				require.NoError(t, err)
				require.Equal(t, data, cursor.Pending)
				require.Equal(t, record.Point, cursor.Point)
				require.Equal(t, record.Sequence, cursor.Sequence)
				records = append(records, record)
				return nil
			})
			require.NoError(t, err)
			c = New(WithRecorder(rec), WithNetworkMagic(recordingMagic), WithIncludeCbor(mode == "include-cbor"))
			if mode == "delayed" {
				c.delayConfirmations = 1
			}
			plugintest.StartBase(t, &c.Base, chainSyncBaseConfig())
			t.Cleanup(func() { require.NoError(t, c.Stop()) })
			start, err := rec.begin(t.Context(), recordingMagic, func() (*ochainsync.Tip, error) { return &tip, nil })
			require.NoError(t, err)
			require.Equal(t, p, start)
			require.Len(t, records, 1)
			require.Equal(t, RecordStart, records[0].Kind)
			require.Equal(t, p, records[0].Point)
			evts, err := records[0].Events()
			require.NoError(t, err)
			require.Empty(t, evts)
			require.NoError(t, c.handleRollForward(ochainsync.CallbackContext{}, blockType, block, tip))
			require.Len(t, records, 2)
			require.Equal(t, RecordBlock, records[1].Kind)
			require.Equal(t, block.Cbor(), records[1].BlockCBOR)
			require.Equal(t, blockType, records[1].BlockType)
			require.Equal(t, block.SlotNumber(), records[1].Point.Slot)
			require.Equal(t, block.Hash().Bytes(), records[1].Point.Hash)
			replay, err := records[1].Events()
			require.NoError(t, err)
			checkFixtureEvents(t, replay, block, recordingMagic, mode == "include-cbor")
			if mode == "delayed" {
				require.Empty(t, c.OutputChan())
				require.Len(t, c.delayBuffer, 1)
			} else {
				require.Len(t, c.OutputChan(), len(replay))
				for _, evt := range replay {
					want, err := json.Marshal(<-c.OutputChan())
					require.NoError(t, err)
					got, err := json.Marshal(evt)
					require.NoError(t, err)
					require.Equal(t, string(want), string(got))
				}
			}
			require.NoError(t, c.handleRollBackward(ochainsync.CallbackContext{}, p, tip))
			require.Len(t, records, 3)
			require.Equal(t, RecordRollback, records[2].Kind)
			require.Equal(t, p, records[2].Point)
			require.Empty(t, c.delayBuffer)
			rollback, err := records[2].Events()
			require.NoError(t, err)
			require.Len(t, rollback, 1)
			target := event.RollbackEvent{SlotNumber: p.Slot, BlockHash: hex.EncodeToString(p.Hash)}
			if rollback[0].Payload != target {
				t.Fatalf("rollback must restore the recorded point %v, got %v", target, rollback[0].Payload)
			}
			require.Len(t, c.OutputChan(), 1)
			require.Equal(t, <-c.OutputChan(), rollback[0])
			for i, record := range records {
				require.Equal(t, uint64(i), record.Sequence)
				require.Equal(t, "feed", record.RecordingID)
				require.Equal(t, uint32(recordingMagic), record.NetworkMagic)
			}
		})
	}
}

// Live and replay use the same event builder. The fixture independently
// establishes 25 transactions and a vote delegation in transaction 22.
func checkFixtureEvents(t *testing.T, events []event.Event, block ledger.Block, magic uint32, includeCBOR bool) {
	t.Helper()
	if len(events) != 27 || events[24].Type != event.TypeGovernance {
		t.Fatalf("expected a block, 25 transactions and governance after transaction 22, got %d events", len(events))
	}
	require.Equal(t, event.TypeBlock, events[0].Type)
	payload := events[0].Payload.(event.BlockEvent)
	if (includeCBOR && !bytes.Equal(payload.BlockCbor, block.Cbor())) || (!includeCBOR && len(payload.BlockCbor) != 0) {
		t.Fatalf("unexpected block CBOR for include-cbor=%t", includeCBOR)
	}
	txs := block.Transactions()
	require.Len(t, txs, 25)
	for i, tx := range txs {
		pos := i + 1
		if i > 22 {
			pos++
		}
		require.Equal(t, event.TypeTransaction, events[pos].Type)
		ctx := events[pos].Context.(event.TransactionContext)
		if int(ctx.TransactionIdx) != i || ctx.TransactionHash != tx.Hash().String() {
			t.Fatalf("transaction %d has index %d and hash %s", i, ctx.TransactionIdx, ctx.TransactionHash)
		}
		require.Equal(t, magic, ctx.NetworkMagic)
	}
	gov := events[24].Context.(event.GovernanceContext)
	require.Equal(t, uint32(22), gov.TransactionIdx)
	require.Equal(t, txs[22].Hash().String(), gov.TransactionHash)
}

func TestRecordedInputs(t *testing.T) {
	blockType, block := recordingBlock(t)
	tx := block.Transactions()[0]
	require.NotEmpty(t, tx.Inputs())
	address, err := common.NewAddress("addr_test1wq5yehcpw4e3r32rltrww40e6ezdckr9v9l0ehptsxeynlg630pts")
	require.NoError(t, err)
	assets := common.NewMultiAsset(map[common.Blake2b224]map[cbor.ByteString]common.MultiAssetTypeOutput{
		common.NewBlake2b224([]byte("policy")): {cbor.NewByteString([]byte{0xff}): big.NewInt(42)},
	})
	resolved := make([]*ResolvedTransactionOutput, len(tx.Inputs()))
	for i := range resolved {
		resolved[i] = &ResolvedTransactionOutput{AddressField: address, AmountField: 100 + uint64(i), AssetsField: &assets}
	}
	record := Record{
		Version: RecordVersion, RecordingID: "feed", Sequence: 1, NetworkMagic: recordingMagic,
		Kind: RecordBlock, Point: ocommon.NewPoint(block.SlotNumber(), block.Hash().Bytes()), UnixNano: time.Now().UnixNano(),
		BlockType: blockType, BlockCBOR: block.Cbor(), ResolvedInputs: map[uint32][]*ResolvedTransactionOutput{0: resolved},
	}
	data, err := cbor.Encode(&record)
	require.NoError(t, err)
	decoded, err := DecodeRecord(data)
	require.NoError(t, err)
	events, err := decoded.Events()
	require.NoError(t, err)
	require.Greater(t, len(events), 1)
	inputs := events[1].Payload.(event.TransactionEvent).ResolvedInputs
	require.Len(t, inputs, len(resolved))
	for i, output := range inputs {
		require.Equal(t, address.String(), output.Address().String())
		require.Equal(t, resolved[i].Amount(), output.Amount())
		require.Equal(t, resolved[i].Assets(), output.Assets())
	}
	decoded.ResolvedInputs[0] = resolved[:len(resolved)-1]
	_, err = decoded.Events()
	require.ErrorContains(t, err, "input count")
	decoded.ResolvedInputs = nil
	decoded.Point.Slot++
	_, err = decoded.Events()
	require.ErrorContains(t, err, "chain point")
	_, err = DecodeRecord(append(data, 0))
	require.Error(t, err)
}

func TestBlockfrostInputsCapturedBeforeReplay(t *testing.T) {
	typ, block := recordingBlock(t)
	tx := block.Transactions()[0]
	require.True(t, tx.IsValid())
	require.NotEmpty(t, tx.Inputs())
	parents := make(map[string][]spentOutput)
	for _, transaction := range block.Transactions() {
		for _, input := range transaction.Inputs() {
			id := input.Id().String()
			parents[id] = append(parents[id], spentOutput{
				Index: new(input.Index()), Address: testAddress,
				Amount: []inputValue{{"lovelace", "2300000"}},
			})
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v0/txs/{hash}/utxos", func(w http.ResponseWriter, r *http.Request) {
		hash := r.PathValue("hash")
		if err := json.NewEncoder(w).Encode(map[string]any{"hash": hash, "outputs": parents[hash]}); err != nil {
			t.Error(err)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	records := make([][]byte, 0, 2)
	recorder, err := NewRecorder(newFakeStore(), "main", func(_ context.Context, raw []byte) error {
		records = append(records, raw)
		return nil
	})
	require.NoError(t, err)
	source := New(WithNetworkMagic(mock.MockNetworkMagic), WithBlockfrostURL(srv.URL+"/api/v0"), WithRecorder(recorder))
	plugintest.StartBase(t, &source.Base, chainSyncBaseConfig())
	defer func() { require.NoError(t, source.Stop()) }()
	start := ochainsync.Tip{Point: ocommon.NewPoint(block.SlotNumber()-1, block.PrevHash().Bytes())}
	tip := ochainsync.Tip{Point: ocommon.NewPoint(block.SlotNumber(), block.Hash().Bytes()), BlockNumber: block.BlockNumber()}
	forward, err := mock.ChainSyncRollForwardNtC(typ, block.Cbor(), tip)
	require.NoError(t, err)
	recordingPeer(t, source, false, start, source.handleRollForward, mock.ChainSyncRequestNext(true), forward)
	timeout := time.After(10 * time.Second)
	var live event.TransactionEvent
	for _, typ := range []string{event.TypeBlock, event.TypeTransaction} {
		select {
		case evt := <-source.OutputChan():
			require.Equal(t, typ, evt.Type)
			if typ == event.TypeTransaction {
				live = evt.Payload.(event.TransactionEvent)
			}
		case <-source.Failed():
			t.Fatal(source.Failure())
		case <-timeout:
			t.Fatalf("missing %s from the scripted peer", typ)
		}
	}
	if len(live.ResolvedInputs) != len(tx.Inputs()) {
		t.Fatalf("live ChainSync lost resolved inputs: got %d, want %d", len(live.ResolvedInputs), len(tx.Inputs()))
	}
	require.Equal(t, big.NewInt(2300000), live.ResolvedInputs[0].Amount())
	srv.Close()
	require.Len(t, records, 2)
	recorded, err := DecodeRecord(records[1])
	require.NoError(t, err)
	events, err := recorded.Events()
	require.NoError(t, err)
	require.Greater(t, len(events), 1)
	replayed := events[1].Payload.(event.TransactionEvent).ResolvedInputs
	if len(replayed) != len(live.ResolvedInputs) {
		t.Fatalf("recording lost resolved inputs: replayed %d, live %d", len(replayed), len(live.ResolvedInputs))
	}
	require.Equal(t, live.ResolvedInputs, replayed)
}

func TestRecorderRejectsInvalidSources(t *testing.T) {
	publish := func(context.Context, []byte) error { return nil }
	store := newFakeStore()
	rec, err := NewRecorder(store, "feed", publish)
	require.NoError(t, err)
	for _, opt := range []ChainSyncOptionFunc{WithStateStore(store), WithIntersectPoints([]ocommon.Point{{}})} {
		c := New(WithRecorder(rec), opt)
		require.ErrorContains(t, c.Start(), "recording cannot")
	}
	_, err = NewRecorder(store, "", publish)
	require.Error(t, err)
	_, err = NewRecorder(store, "feed", nil)
	require.Error(t, err)
	_, err = NewRecorder(nil, "feed", publish)
	require.Error(t, err)
	_, err = rec.begin(t.Context(), recordingMagic, func() (*ochainsync.Tip, error) { return nil, errors.New("no tip") })
	require.ErrorContains(t, err, "no tip")
	require.Zero(t, store.setCalls)
	for _, r := range []Record{
		{Version: 2, RecordingID: "id", Kind: RecordStart},
		{Version: 1, RecordingID: "id", Kind: RecordStart, Sequence: 1},
		{Version: 1, RecordingID: "id", Kind: RecordRollback},
		{Version: 1, RecordingID: "id", Kind: "other", Sequence: 1},
		{Version: 1, RecordingID: "id", Kind: RecordBlock, Sequence: 1},
		{Version: 1, RecordingID: "id", Kind: RecordStart, BlockCBOR: []byte{1}},
	} {
		data, err := cbor.Encode(&r)
		require.NoError(t, err)
		_, err = DecodeRecord(data)
		require.Error(t, err)
	}
}
