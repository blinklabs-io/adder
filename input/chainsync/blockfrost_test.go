// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
