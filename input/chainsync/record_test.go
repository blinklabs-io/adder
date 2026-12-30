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
			rec, err := NewRecorder(store, "feed", func(_ context.Context, data []byte) error {
				record, err := DecodeRecord(data)
				require.NoError(t, err)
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
			c := New(WithRecorder(rec), WithNetworkMagic(recordingMagic), WithIncludeCbor(mode == "include-cbor"))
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
			require.GreaterOrEqual(t, len(replay), 1+len(block.Transactions()))
			require.Equal(t, event.TypeBlock, replay[0].Type)
			require.Equal(t, event.TypeTransaction, replay[1].Type)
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
	for _, input := range tx.Inputs() {
		id := input.Id().String()
		parents[id] = append(parents[id], spentOutput{
			Index: new(input.Index()), Address: testAddress,
			Amount: []inputValue{{"lovelace", "2300000"}},
		})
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
	recorder, err := NewRecorder(newFakeStore(), "main", func(context.Context, []byte) error { return nil })
	require.NoError(t, err)
	source := New(WithBlockfrostURL(srv.URL+"/api/v0"), WithRecorder(recorder))
	recorded := Record{
		Version: RecordVersion, RecordingID: "main", Kind: RecordBlock, Sequence: 1,
		Point: ocommon.NewPoint(block.SlotNumber(), block.Hash().Bytes()), BlockType: typ, BlockCBOR: block.Cbor(),
	}
	inputs, err := recorded.liveInputs(0, tx, source)
	require.NoError(t, err)
	require.Len(t, inputs, len(tx.Inputs()))
	srv.Close()
	events, err := recorded.Events()
	require.NoError(t, err)
	require.Greater(t, len(events), 1)
	require.Equal(t, inputs, events[1].Payload.(event.TransactionEvent).ResolvedInputs)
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
