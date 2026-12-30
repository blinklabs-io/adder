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

func TestCompositeRules(t *testing.T) {
	var all subscription.Rules
	var uninitialized *subscription.Rules
	var typedNil matches
	invalid := subscription.Rules{typedNil}
	cycle := make(subscription.Rules, 1)
	cycle[0] = cycle
	shared := subscription.Rules{all}
	for _, tc := range []struct {
		name  string
		rule  subscription.Matcher
		valid bool
	}{
		{"zero value", all, true},
		{"empty list", subscription.Rules{}, true},
		{"nested zero", subscription.Rules{all}, true},
		{"shared subtree", subscription.Rules{shared, shared}, true},
		{"cycle", cycle, false},
		{"pointer", &all, true},
		{"nil pointer", uninitialized, false},
		{"nil member", subscription.Rules{nil}, false},
		{"nested nil", subscription.Rules{subscription.Rules{nil}}, false},
		{"nested typed nil", &invalid, false},
		{"invalid after match", subscription.Rules{all, invalid}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []any
			handler := collect(&got)
			e := event.Event{Payload: "value"}
			err := subscription.Filter(tc.rule, handler)(t.Context(), e)
			if tc.valid {
				require.NoError(t, err)
				require.Equal(t, []any{"value"}, got)
			} else {
				require.Error(t, err)
				require.Empty(t, got)
			}
			d, err := subscription.New(subscription.Subscription{Name: "test", Handler: handler, Rules: subscription.Rules{tc.rule}})
			if d != nil {
				defer func() { require.NoError(t, d.Shutdown(t.Context())) }()
			}
			if !tc.valid {
				require.Error(t, err)
				require.Nil(t, d)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, d)
			require.NoError(t, d.Handle(t.Context(), e))
			require.Equal(t, []any{"value", "value"}, got)
		})
	}
}
