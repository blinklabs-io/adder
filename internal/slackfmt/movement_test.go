// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package slackfmt

import (
	"strings"
	"testing"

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
	require.Contains(t, direction(tx, mine, "tADA"), "Direction unknown")
	tx.ResolvedInputs = []ledger.TransactionOutput{output(mine, 10000000)}
	require.Equal(t, "Self-transfer · net −0.2 tADA", direction(tx, mine, "tADA"))
	require.Contains(t, movement(tx, []string{mine}, "tADA"), "Output 0 · *2 tADA*")
	tx.Outputs[0] = output(other.String(), 2000000)
	require.Equal(t, "Sent 2 tADA · net −2.2 tADA", direction(tx, mine, "tADA"))
	require.Equal(t, "Received 2 tADA", direction(tx, other.String(), "tADA"))
	tx.Outputs = []ledger.TransactionOutput{output(other.String(), 9800000)}
	require.Equal(t, "Sent 9.8 tADA · net −10 tADA", direction(tx, mine, "tADA"))
	tx.Inputs = append(tx.Inputs, input)
	require.Contains(t, direction(tx, other.String(), "tADA"), "Direction unknown")
}
