// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package slackfmt

import (
	"strings"
	"testing"

	"github.com/blinklabs-io/adder/event"
	"github.com/stretchr/testify/require"
)

func TestManagedTransactionText(t *testing.T) {
	hash := strings.Repeat("b", 64)
	for _, test := range []struct {
		magic                   uint32
		fee                     uint64
		network, prefix, amount string
	}{
		{2, 200000, "Preview", "preview.", "0.2 tADA"},
		{1, 1, "Preprod", "preprod.", "0.000001 tADA"},
		{764824073, 12000000, "Mainnet", "", "12 ADA"},
	} {
		ctx := event.TransactionContext{TransactionHash: hash, NetworkMagic: test.magic}
		text, err := transactionText(ctx, event.TransactionEvent{Fee: test.fee}, "A & B \x60<!channel>", nil)
		require.NoError(t, err)
		require.Contains(t, text, "· "+test.network)
		require.Contains(t, text, test.amount)
		require.Contains(t, text, "A &amp; B ′&lt;!channel&gt;")
		require.Contains(t, text, "<https://"+test.prefix+"cardanoscan.io/transaction/"+hash+"|View in Explorer>")
		require.Equal(t, 2, strings.Count(text, hash))
	}
	_, err := transactionText(event.TransactionContext{NetworkMagic: 2, TransactionHash: "not a hash"}, event.TransactionEvent{}, "filter", nil)
	require.Error(t, err)
	_, err = transactionText(event.TransactionContext{NetworkMagic: 999, TransactionHash: hash}, event.TransactionEvent{}, "filter", nil)
	require.Error(t, err)
}

func TestCustomNetworkFallsBackToGenericText(t *testing.T) {
	ctx := event.TransactionContext{TransactionHash: strings.Repeat("a", 64), NetworkMagic: 999}
	e := event.Event{Type: event.TypeTransaction, Context: ctx, Payload: event.TransactionEvent{Fee: 200000}}
	text, err := Text(e.WithMatchedFilters("wallet", nil))
	require.NoError(t, err)
	require.Contains(t, text, ctx.TransactionHash)
	require.Contains(t, text, "200000 lovelace")
	require.NotContains(t, text, "cardanoscan.io")
}
