// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	"github.com/stretchr/testify/require"
)

func TestResolveBlockfrostSpendingInputs(t *testing.T) {
	hash := strings.Repeat("a", 64)
	prev := strings.Repeat("b", 64)
	input, err := shelley.NewShelleyTransactionInput(prev, 1)
	require.NoError(t, err)
	const address = "addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3jcu5d8ps7zex2k2xt3uqxgjqnnj83ws8lhrn648jjxtwq2ytjqp"
	ref := spentOutput{Hash: prev, Index: 1, Address: address, Amount: []inputValue{{"lovelace", "2000000"}, {strings.Repeat("a", 56) + "01", "123"}}}
	extra := ref
	extra.Index++
	collateral := ref
	collateral.Collateral = true
	reference := ref
	reference.Reference = true
	for _, tc := range []struct {
		name, hash string
		rows       []spentOutput
		ok         bool
	}{
		{"complete", hash, []spentOutput{collateral, reference, ref}, true},
		{"wrong transaction", prev, []spentOutput{ref}, false},
		{"missing", hash, []spentOutput{reference, collateral}, false},
		{"extra", hash, []spentOutput{ref, extra}, false},
		{"duplicate", hash, []spentOutput{ref, ref}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/api/v0/txs/"+hash+"/utxos" {
					t.Error("unexpected lookup path")
				}
				if err := json.NewEncoder(w).Encode(map[string]any{"hash": tc.hash, "inputs": tc.rows}); err != nil {
					t.Error(err)
				}
			}))
			defer srv.Close()
			outputs, err := resolveBlockfrost(t.Context(), srv.URL+"/api/v0", hash, []ledger.TransactionInput{input})
			if !tc.ok {
				require.Error(t, err)
				require.Empty(t, outputs)
				return
			}
			require.NoError(t, err)
			require.Len(t, outputs, 1)
			require.Equal(t, address, outputs[0].Address().String())
			require.Equal(t, "2000000", outputs[0].Amount().String())
			assets := outputs[0].Assets()
			require.Equal(t, "123", assets.Asset(assets.Policies()[0], []byte{1}).String())
		})
	}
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
		_, err := resolveBlockfrost(t.Context(), endpoint+"/api/v0", hash, []ledger.TransactionInput{input})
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
