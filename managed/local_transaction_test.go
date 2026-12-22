// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	mockledger "github.com/blinklabs-io/ouroboros-mock/ledger"
	"github.com/stretchr/testify/require"
)

func TestLocalTransactionSummary(t *testing.T) {
	address := func(i int) string {
		hash := make([]byte, 28)
		hash[0], hash[1] = byte(i), byte(i>>8)
		a, err := common.NewAddressFromParts(6, 0, hash, nil)
		require.NoError(t, err)
		return a.String()
	}
	sender, recipient := address(1), address(2)
	output := func(addr string, amount uint64) ledger.TransactionOutput {
		o, err := mockledger.NewTransactionOutputBuilder().WithAddress(addr).WithLovelace(amount).Build()
		require.NoError(t, err)
		return o
	}
	in, err := shelley.NewShelleyTransactionInput(strings.Repeat("a", 64), 1)
	require.NoError(t, err)
	ctx := event.TransactionContext{TransactionHash: strings.Repeat("b", 64), BlockNumber: 912, SlotNumber: 5162, NetworkMagic: 2}
	tx := event.TransactionEvent{
		Inputs: []ledger.TransactionInput{in}, ResolvedInputs: []ledger.TransactionOutput{output(sender, 10_000_000)},
		Outputs: []ledger.TransactionOutput{output(sender, 7_800_000), output(recipient, 2_000_000)},
		Fee:     200_000, TransactionCbor: bytes.Repeat([]byte{0xfe}, localLimit),
	}
	summary := func(t *testing.T, tx event.TransactionEvent) []byte {
		t.Helper()
		e := event.Event{Type: event.TypeTransaction, Context: ctx, Payload: tx}
		raw, err := json.Marshal(e)
		require.NoError(t, err)
		require.Greater(t, len(raw), localLimit)
		got := localPayload(e, raw)
		require.LessOrEqual(t, len(got), localLimit)
		var receipt struct {
			Context   event.TransactionContext
			Payload   struct{ Fee uint64 }
			Truncated bool
			Size      int `json:"original_bytes"`
		}
		require.NoError(t, json.Unmarshal(got, &receipt))
		require.True(t, receipt.Truncated)
		require.Equal(t, len(raw), receipt.Size)
		require.Equal(t, ctx, receipt.Context)
		require.Equal(t, tx.Fee, receipt.Payload.Fee)
		require.NotContains(t, string(got), "transactionCbor")
		return got
	}
	t.Run("change before payment", func(t *testing.T) {
		var got struct {
			Payload struct {
				Sender, Sent, PossibleChange string
				Recipients                   []struct{ Address, Received string }
			}
		}
		require.NoError(t, json.Unmarshal(summary(t, tx), &got))
		require.Equal(t, sender, got.Payload.Sender)
		require.Equal(t, "2 tADA", got.Payload.Sent)
		require.Equal(t, "7.8 tADA", got.Payload.PossibleChange)
		require.Len(t, got.Payload.Recipients, 1)
		require.Equal(t, recipient, got.Payload.Recipients[0].Address)
		require.Equal(t, "2 tADA", got.Payload.Recipients[0].Received)
	})
	t.Run("unresolved inputs", func(t *testing.T) {
		unresolved := tx
		unresolved.ResolvedInputs = nil
		raw := string(summary(t, unresolved))
		require.NotContains(t, raw, "possibleChange")
		require.NotContains(t, raw, `"sent"`)
		require.NotContains(t, raw, `"received"`)
		require.Contains(t, raw, "2 tADA")
	})
	t.Run("self transfer", func(t *testing.T) {
		self := tx
		self.Outputs = []ledger.TransactionOutput{output(sender, 9_800_000)}
		raw := string(summary(t, self))
		require.Contains(t, raw, `"returnedToSelf":"9.8 tADA"`)
		require.NotContains(t, raw, "possibleChange")
		require.NotContains(t, raw, `"sent"`)
	})
	t.Run("many outputs to one recipient", func(t *testing.T) {
		many := tx
		many.Outputs = nil
		for range 2000 {
			many.Outputs = append(many.Outputs, output(recipient, 1000))
		}
		many.Outputs = append(many.Outputs, tx.Outputs[0])
		raw := string(summary(t, many))
		require.Contains(t, raw, `"sent":"2 tADA"`)
		require.Contains(t, raw, `"possibleChange":"7.8 tADA"`)
		require.Contains(t, raw, `"received":"2 tADA"`)
	})

	t.Run("multiple funding addresses", func(t *testing.T) {
		mixed := tx
		other, err := shelley.NewShelleyTransactionInput(strings.Repeat("c", 64), 0)
		require.NoError(t, err)
		mixed.Inputs = []ledger.TransactionInput{in, other}
		mixed.ResolvedInputs = []ledger.TransactionOutput{output(sender, 7_000_000), output(address(3), 3_000_000)}
		raw := string(summary(t, mixed))
		require.NotContains(t, raw, "possibleChange")
		require.NotContains(t, raw, `"sent"`)
		require.Contains(t, raw, "7.8 tADA")
	})
	t.Run("bounded details include late change in totals", func(t *testing.T) {
		many := tx
		many.Outputs = nil
		for i := range 1000 {
			many.Outputs = append(many.Outputs, output(address(i+2), 2000))
		}
		many.Outputs = append(many.Outputs, tx.Outputs[0])
		raw := string(summary(t, many))
		require.Contains(t, raw, `"sent":"2 tADA"`)
		require.Contains(t, raw, `"possibleChange":"7.8 tADA"`)
		var got struct {
			Payload struct {
				Recipients       []struct{ Address string }
				OmittedAddresses int
			}
		}
		require.NoError(t, json.Unmarshal([]byte(raw), &got))
		require.Greater(t, got.Payload.OmittedAddresses, 0)
		require.Equal(t, 1000, len(got.Payload.Recipients)+got.Payload.OmittedAddresses)
		require.Equal(t, recipient, got.Payload.Recipients[0].Address)
	})
	t.Run("managed receipt", func(t *testing.T) {
		c := localCustomer("alice")
		c.Filters = []Rule{{ID: "tx", EventType: event.TypeTransaction, Destination: "all"}}
		raw, err := json.Marshal(c)
		require.NoError(t, err)
		m := &localMatches{}
		worker := &cloudWorker{ctx: t.Context(), until: time.Now().Add(time.Minute), local: m}
		worker.bundle.Store(&cloudConfiguration{
			Manifest:   Manifest{Generation: 1, Customers: []CustomerRef{{ID: c.ID, Revision: c.Revision, File: "alice.json"}}},
			Customers:  map[string]json.RawMessage{"alice.json": raw},
			LocalTests: map[string]map[string]uint8{c.ID: {"tx": 1}},
		})
		r := newAcceptanceBundle(t).start(t, func(r *Router) { r.cloud = worker })
		mainnet := ctx
		mainnet.NetworkMagic = 764824073
		r.dispatch(event.Event{Type: event.TypeTransaction, Context: mainnet, Payload: tx})
		key := localKey{c.ID, "tx"}
		require.Eventually(t, func() bool { return len(m.keys()) == 1 }, time.Second, time.Millisecond)
		m.mu.Lock()
		receipt := m.pending[key]
		m.mu.Unlock()
		require.Equal(t, c.Revision, receipt.Revision)
		require.Contains(t, string(receipt.Event), ctx.TransactionHash)
		require.Contains(t, string(receipt.Event), `"sent":"2 ADA"`)
		require.Contains(t, string(receipt.Event), `"fee":200000`)
	})
}
