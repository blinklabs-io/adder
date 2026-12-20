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
	input, err := shelley.NewShelleyTransactionInput(parent, 1)
	require.NoError(t, err)
	tx := &shelley.ShelleyTransaction{}
	tx.Body.TxInputs = shelley.NewShelleyTransactionInputSet([]shelley.ShelleyTransactionInput{input})
	for _, status := range []int{http.StatusOK, http.StatusAccepted, http.StatusServiceUnavailable} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/health" {
					w.WriteHeader(status)
					return
				}
				if status == http.StatusServiceUnavailable || r.URL.RequestURI() != "/v1/matches/1@"+parent {
					t.Errorf("unexpected lookup %s", r.URL.RequestURI())
					http.NotFound(w, r)
					return
				}
				_, _ = fmt.Fprintf(w, `[{"transaction_id":"%s","output_index":1,"address":"%s","value":{"coins":9980200000,"assets":{}},"spent_at":{"slot_no":10}}]`, parent, testAddress)
			}))
			defer srv.Close()
			outs, err := resolveTransactionInputs(tx, New(WithKupoUrl(srv.URL)))
			if status == http.StatusServiceUnavailable {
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
	first, err := shelley.NewShelleyTransactionInput(parent, 0)
	require.NoError(t, err)
	second, err := shelley.NewShelleyTransactionInput(parent, 1)
	require.NoError(t, err)
	tx := &shelley.ShelleyTransaction{}
	tx.Body.TxInputs = shelley.NewShelleyTransactionInputSet([]shelley.ShelleyTransactionInput{first, second})
	row := func(hash string, index int) string {
		return fmt.Sprintf(`{"transaction_id":"%s","output_index":%d,"address":"%s","value":{"coins":2000000,"assets":{}}}`, hash, index, testAddress)
	}
	for name, response := range map[string]string{
		"missing":       "[]",
		"wrong index":   "[" + row(parent, 0) + "]",
		"wrong parent":  "[" + row(strings.Repeat("b", 64), 1) + "]",
		"duplicate":     "[" + row(parent, 1) + "," + row(parent, 1) + "]",
		"missing value": fmt.Sprintf(`[{"transaction_id":"%s","output_index":1,"address":"%s"}]`, parent, testAddress),
	} {
		t.Run(name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/health":
					w.WriteHeader(http.StatusAccepted)
				case "/v1/matches/0@" + parent:
					_, _ = fmt.Fprintf(w, "[%s]", row(parent, 0))
				case "/v1/matches/1@" + parent:
					_, _ = fmt.Fprint(w, response)
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			outs, err := resolveTransactionInputs(tx, New(WithKupoUrl(srv.URL)))
			require.ErrorContains(t, err, "Kupo output")
			require.Nil(t, outs)
		})
	}
}
