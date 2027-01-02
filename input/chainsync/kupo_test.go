// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	"github.com/stretchr/testify/require"
)

func TestKupoResolvesExactSpentOutput(t *testing.T) {
	parent := strings.Repeat("a", 64)
	for _, tc := range []struct {
		status int
		index  int
	}{
		{http.StatusOK, 0},
		{http.StatusOK, 1},
		{http.StatusAccepted, 1},
		{http.StatusServiceUnavailable, 1},
	} {
		t.Run(fmt.Sprintf("%s/index_%d", http.StatusText(tc.status), tc.index), func(t *testing.T) {
			input, err := shelley.NewShelleyTransactionInput(parent, tc.index)
			require.NoError(t, err)
			tx := &shelley.ShelleyTransaction{}
			tx.Body.TxInputs = shelley.NewShelleyTransactionInputSet([]shelley.ShelleyTransactionInput{input})
			path := fmt.Sprintf("/v1/matches/%d@%s", tc.index, parent)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					w.WriteHeader(tc.status)
					return
				}
				if tc.status == http.StatusServiceUnavailable || r.URL.RequestURI() != path {
					t.Errorf("unexpected lookup %s", r.URL.RequestURI())
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprintf(w, `[{"transaction_id":"%s","output_index":%d,"address":"%s","value":{"coins":9980200000,"assets":{}},"spent_at":{"slot_no":10}}]`, parent, tc.index, testAddress)
			}))
			defer srv.Close()
			outs, err := resolveTransactionInputs(tx, New(WithKupoUrl(srv.URL)))
			if tc.status == http.StatusServiceUnavailable {
				require.ErrorContains(t, err, "503")
				require.Nil(t, outs)
				return
			}
			require.NoError(t, err)
			require.Len(t, outs, 1)
			require.Equal(t, testAddress, outs[0].Address().String())
			require.Equal(t, "9980200000", outs[0].Amount().String())
		})
	}
}

func TestKupoRejectsIncompleteSpendingInputs(t *testing.T) {
	parent := strings.Repeat("a", 64)
	first, err := shelley.NewShelleyTransactionInput(parent, 1)
	require.NoError(t, err)
	second, err := shelley.NewShelleyTransactionInput(parent, 0)
	require.NoError(t, err)
	tx := &shelley.ShelleyTransaction{}
	tx.Body.TxInputs = shelley.NewShelleyTransactionInputSet([]shelley.ShelleyTransactionInput{first, second})
	row := func(hash string, index int) string {
		return fmt.Sprintf(`{"transaction_id":"%s","output_index":%d,"address":"%s","value":{"coins":2000000,"assets":{}}}`, hash, index, testAddress)
	}
	valid := row(parent, 0)
	for name, response := range map[string]string{
		"missing":       "[]",
		"wrong index":   "[" + row(parent, 1) + "]",
		"wrong parent":  "[" + row(strings.Repeat("b", 64), 0) + "]",
		"duplicate":     "[" + valid + "," + valid + "]",
		"missing index": "[" + strings.Replace(valid, `"output_index":0,`, "", 1) + "]",
		"null index":    "[" + strings.Replace(valid, `"output_index":0`, `"output_index":null`, 1) + "]",
		"missing value": fmt.Sprintf(`[{"transaction_id":"%s","output_index":0,"address":"%s"}]`, parent, testAddress),
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					w.WriteHeader(http.StatusAccepted)
				case "/v1/matches/1@" + parent:
					_, _ = fmt.Fprintf(w, "[%s]", row(parent, 1))
				case "/v1/matches/0@" + parent:
					_, _ = fmt.Fprint(w, response)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			outs, err := resolveTransactionInputs(tx, New(WithKupoUrl(srv.URL)))
			require.ErrorContains(t, err, "Kupo output 0@"+parent)
			require.Nil(t, outs)
		})
	}
}

func TestKupoAndBlockfrostRedirects(t *testing.T) {
	parent := strings.Repeat("a", 64)
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	redirect := http.RedirectHandler("/result", http.StatusTemporaryRedirect)
	mux.Handle("/v1/matches/0@"+parent, redirect)
	mux.Handle("/api/v0/txs/"+parent+"/utxos", redirect)
	mux.HandleFunc("/result", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `[{"transaction_id":"%s","output_index":0,"address":"%s","value":{"coins":2000000,"assets":{}}}]`, parent, testAddress)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	_, err := blockfrostOutputs(t.Context(), srv.URL+"/api/v0", parent)
	require.ErrorContains(t, err, "HTTP 307")

	base, err := getKupoEndpoint(New(WithKupoUrl(srv.URL)))
	require.NoError(t, err)
	out, err := kupoOutput(t.Context(), base, parent, 0)
	require.NoError(t, err)
	require.Equal(t, "2000000", out.Amount().String())
}
