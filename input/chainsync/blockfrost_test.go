// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	"github.com/stretchr/testify/require"
)

const testAddress = "addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3jcu5d8ps7zex2k2xt3uqxgjqnnj83ws8lhrn648jjxtwq2ytjqp"

func TestBlockfrostBeforeSpenderIsIndexed(t *testing.T) {
	parent := strings.Repeat("a", 64)
	input, err := shelley.NewShelleyTransactionInput(parent, 1)
	require.NoError(t, err)
	tx := &shelley.ShelleyTransaction{}
	tx.Body.TxInputs = shelley.NewShelleyTransactionInputSet([]shelley.ShelleyTransactionInput{input})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v0/txs/"+parent+"/utxos" {
			http.NotFound(w, r)
			return
		}
		_, _ = fmt.Fprintf(w, `{"hash":"%s","outputs":[
			{"output_index":0,"address":"%s","amount":[{"unit":"lovelace","quantity":"2000000"}]},
			{"output_index":1,"address":"%s","amount":[{"unit":"lovelace","quantity":"9980200000"}],"consumed_by_tx":null}
		]}`, parent, testAddress, testAddress)
	}))
	defer srv.Close()

	outputs, err := resolveTransactionInputs(tx, New(WithBlockfrostURL(srv.URL+"/api/v0")))
	require.NoError(t, err)
	require.Len(t, outputs, 1)
	require.Equal(t, testAddress, outputs[0].Address().String())
	require.Equal(t, "9980200000", outputs[0].Amount().String())
}

func TestBlockfrostGroupsParentsAndPreservesInputOrder(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	first, err := shelley.NewShelleyTransactionInput(a, 1)
	require.NoError(t, err)
	second, err := shelley.NewShelleyTransactionInput(b, 0)
	require.NoError(t, err)
	third, err := shelley.NewShelleyTransactionInput(a, 0)
	require.NoError(t, err)
	var requests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v0/txs/{hash}/utxos", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		hash := r.PathValue("hash")
		rows := []spentOutput{{Index: new(uint32(0)), Address: testAddress, Amount: []inputValue{{"lovelace", "2000000"}}}}
		if hash == a {
			rows[0].Amount[0].Quantity = "3000000"
			rows = append(rows, spentOutput{
				Index: new(uint32(1)), Address: testAddress,
				Amount: []inputValue{{"lovelace", "1000000"}, {strings.Repeat("a", 56) + "01", "123"}},
			})
		}
		if err := json.NewEncoder(w).Encode(map[string]any{"hash": hash, "outputs": rows}); err != nil {
			t.Error(err)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	inputs := []ledger.TransactionInput{first, second, third}
	outputs, err := resolveBlockfrost(t.Context(), srv.URL+"/api/v0", inputs)
	require.NoError(t, err)
	require.EqualValues(t, 2, requests.Load())
	require.Len(t, outputs, 3)
	for i, amount := range []string{"1000000", "2000000", "3000000"} {
		require.Equal(t, amount, outputs[i].Amount().String())
	}
	assets := outputs[0].Assets()
	require.NotNil(t, assets)
	require.Equal(t, "123", assets.Asset(assets.Policies()[0], []byte{1}).String())
}

func TestBlockfrostRejectsIncompleteInputs(t *testing.T) {
	hash := strings.Repeat("b", 64)
	first, err := shelley.NewShelleyTransactionInput(hash, 0)
	require.NoError(t, err)
	second, err := shelley.NewShelleyTransactionInput(hash, 2)
	require.NoError(t, err)
	row := spentOutput{Index: new(uint32(0)), Address: testAddress, Amount: []inputValue{{"lovelace", "2000000"}}}
	missingIndex := row
	missingIndex.Index = nil
	invalid := row
	invalid.Index = new(uint32(2))
	invalid.Amount = nil
	for _, tc := range []struct {
		name, hash string
		rows       []spentOutput
		want       string
	}{
		{"wrong transaction", strings.Repeat("a", 64), []spentOutput{row}, "transaction mismatch"},
		{"missing output", hash, []spentOutput{row}, "missing spending input"},
		{"duplicate index", hash, []spentOutput{row, row}, "duplicate output index"},
		{"null index", hash, []spentOutput{missingIndex}, "missing output index"},
		{"invalid amount", hash, []spentOutput{row, invalid}, "no ADA amount"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if err := json.NewEncoder(w).Encode(map[string]any{"hash": tc.hash, "outputs": tc.rows}); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			outputs, err := resolveBlockfrost(t.Context(), srv.URL+"/api/v0", []ledger.TransactionInput{first, second})
			require.ErrorContains(t, err, tc.want)
			require.Nil(t, outputs)
		})
	}
}

func TestBlockfrostCanceledLookup(t *testing.T) {
	input, err := shelley.NewShelleyTransactionInput(strings.Repeat("a", 64), 0)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	outputs, err := resolveBlockfrost(ctx, "http://127.0.0.1/api/v0", []ledger.TransactionInput{input})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, outputs)
}

func TestBlockfrostResolverOptions(t *testing.T) {
	for _, tc := range []struct{ base, kupo, reason string }{
		{"http://example.com/api/v0", "", "HTTPS"},
		{"https://example.com", "", "/api/v0"},
		{"https://example.com/api/v0", "http://localhost:1442", "kupo-url"},
		{"http://127.0.0.1:9999/api/v0/", "", ""},
		{"https://example.com/prefix/api/v0", "", ""},
	} {
		_, err := plugin.GetPlugin(plugin.PluginTypeInput, "chainsync", map[string]any{"blockfrost-url": tc.base, "kupo-url": tc.kupo})
		if tc.reason == "" {
			require.NoError(t, err)
			continue
		}
		require.ErrorContains(t, err, tc.reason)
		c := New(WithBlockfrostURL(tc.base), WithKupoUrl(tc.kupo))
		require.ErrorContains(t, c.StartContext(t.Context()), tc.reason)
	}
}

func TestBlockfrostLookupErrors(t *testing.T) {
	hash := strings.Repeat("a", 64)
	input, err := shelley.NewShelleyTransactionInput(hash, 1)
	require.NoError(t, err)
	lookup := func(endpoint string) error {
		_, err := resolveBlockfrost(t.Context(), endpoint+"/api/v0", []ledger.TransactionInput{input})
		return err
	}
	for _, reason := range []string{"read", "decode"} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if reason == "read" {
				w.Header().Set("Content-Length", "10")
			}
			_, _ = w.Write([]byte("{"))
		}))
		err := lookup(srv.URL)
		srv.Close()
		require.ErrorContains(t, err, reason)
		err = lookup(srv.URL + "/private")
		require.ErrorContains(t, err, "transaction input lookup failed")
		require.ErrorAs(t, err, new(*net.OpError))
		require.NotContains(t, err.Error(), "private")
	}
}

func TestBlockfrostMissingParentCancelsOtherLookups(t *testing.T) {
	a, b := strings.Repeat("a", 64), strings.Repeat("b", 64)
	first, err := shelley.NewShelleyTransactionInput(a, 0)
	require.NoError(t, err)
	second, err := shelley.NewShelleyTransactionInput(b, 0)
	require.NoError(t, err)

	started := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v0/txs/{hash}/utxos", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("hash") == a {
			close(started)
			<-r.Context().Done()
			return
		}
		select {
		case <-started:
			http.NotFound(w, r)
		case <-r.Context().Done():
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	outputs, err := resolveBlockfrost(t.Context(), srv.URL+"/api/v0", []ledger.TransactionInput{first, second})
	require.ErrorContains(t, err, "HTTP 404")
	require.Nil(t, outputs)
}
