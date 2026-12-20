// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package txfmt

import (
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

func TestAddressDirection(t *testing.T) {
	other, err := common.NewAddressFromParts(6, 0, make([]byte, 28), nil)
	require.NoError(t, err)
	const mine = "addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3jcu5d8ps7zex2k2xt3uqxgjqnnj83ws8lhrn648jjxtwq2ytjqp"
	output := func(addr string, amount uint64) ledger.TransactionOutput {
		t.Helper()
		out, e := mockledger.NewTransactionOutputBuilder().WithAddress(addr).WithLovelace(amount).Build()
		require.NoError(t, e)
		return out
	}
	input, err := shelley.NewShelleyTransactionInput(strings.Repeat("a", 64), 1)
	require.NoError(t, err)
	tx := event.TransactionEvent{Inputs: []ledger.TransactionInput{input}, Fee: 200000, Outputs: []ledger.TransactionOutput{output(mine, 2000000), output(mine, 7800000)}}
	require.Contains(t, direction(tx, mine, "tADA").label, "Direction unknown")
	tx.ResolvedInputs = []ledger.TransactionOutput{output(mine, 10000000)}
	require.Equal(t, "Self-transfer · net −0.2 tADA", direction(tx, mine, "tADA").label)
	self := movement(tx, []string{mine}, "tADA")
	require.Contains(t, self, "Output 0 · *2 tADA*")
	require.Equal(t, 2, strings.Count(self, "Returned to self"))
	require.Contains(t, self, "Change cannot be identified")
	require.NotContains(t, self, "possible change")
	tx.Outputs[0] = output(other.String(), 2000000)
	require.Equal(t, "Sent 2 tADA · net −2.2 tADA", direction(tx, mine, "tADA").label)
	require.Equal(t, "Received 2 tADA", direction(tx, other.String(), "tADA").label)
	received := movement(tx, []string{other.String()}, "tADA")
	require.Equal(t, 1, strings.Count(received, "Received at watched address"))
	require.NotContains(t, received, "possible change")
	for range 2 {
		message := movement(tx, []string{mine}, "tADA")
		require.Regexp(t, "[*]2 tADA.*Sent to another address", message)
		require.Regexp(t, "7.8 tADA.*possible change", message)
		tx.Outputs[0], tx.Outputs[1] = tx.Outputs[1], tx.Outputs[0]
	}
	sender, err := common.NewAddress(mine)
	require.NoError(t, err)
	stake := sender.StakeAddress()
	require.NotNil(t, stake)
	for _, watched := range [][]string{{stake.String(), other.String()}, {other.String(), stake.String()}} {
		require.Contains(t, watchedTransfer(tx, watched, "tADA"), "2 tADA")
	}
	both := []string{mine, other.String()}
	require.Contains(t, watchedTransfer(tx, both, "tADA"), "2 tADA")
	require.Empty(t, watchedTransfer(tx, []string{mine, mine}, "tADA"))
	require.Empty(t, watchedTransfer(tx, []string{other.String()}, "tADA"))
	tx.Fee++
	require.Empty(t, watchedTransfer(tx, both, "tADA"))
	tx.Fee--
	require.NotContains(t, movement(tx, both, "tADA"), "possible change")
	tx.Outputs = []ledger.TransactionOutput{output(other.String(), 9800000)}
	require.Equal(t, "Sent 9.8 tADA · net −10 tADA", direction(tx, mine, "tADA").label)
	require.NotContains(t, watchedTransfer(tx, both, "tADA"), "went back")
	tx.Inputs = append(tx.Inputs, input)
	require.Empty(t, watchedTransfer(tx, both, "tADA"))
	require.Contains(t, direction(tx, other.String(), "tADA").label, "Direction unknown")
}

func TestTransferEstimate(t *testing.T) {
	quote := &event.ADAUSDQuote{Micros: 421025, ObservedAt: time.Unix(0, 0)}
	require.Equal(t, "200 ADA ≈ $84.21 USD (Shai · 00:00:00 UTC)", transferAmount(200_000_000, "ADA", quote))
	require.Equal(t, "200 tADA", transferAmount(200_000_000, "tADA", quote))
	require.Equal(t, "200 ADA", transferAmount(200_000_000, "ADA", nil))
	require.Contains(t, transferAmount(1, "ADA", quote), "under $0.01 USD")
	require.Contains(t, transferAmount(45_000_000_000_000_000, "ADA", quote), "$18946125000.00 USD")
}
