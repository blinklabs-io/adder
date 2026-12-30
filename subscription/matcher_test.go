// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package subscription_test

import (
	"context"
	"errors"
	"testing"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/filter/cardano"
	eventfilter "github.com/blinklabs-io/adder/filter/event"
	"github.com/blinklabs-io/adder/subscription"
	"github.com/stretchr/testify/require"
)

func TestFilter(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tx, err := eventfilter.Compile([]string{event.TypeTransaction})
	require.NoError(t, err)
	typed, err := cardano.Compile(event.TypeTransaction, cardano.Criteria{})
	require.NoError(t, err)
	failure := errors.New("rejected")
	e := event.Event{Type: event.TypeTransaction, Payload: event.TransactionEvent{}, Context: new(int)}
	calls := 0
	handler := subscription.Filter(tx, subscription.Filter(typed, func(got context.Context, gotEvent event.Event) error {
		calls++
		require.Same(t, ctx, got)
		require.Same(t, e.Context, gotEvent.Context)
		require.Equal(t, e, gotEvent)
		return failure
	}))
	require.NoError(t, handler(ctx, event.Event{Type: event.TypeRollback}))
	require.NoError(t, handler(ctx, event.Event{Type: event.TypeTransaction, Payload: "invalid"}))
	require.Zero(t, calls)
	require.ErrorIs(t, handler(ctx, e), failure)
	require.Equal(t, 1, calls)
}
