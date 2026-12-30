// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package subscription_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/subscription"
	"github.com/stretchr/testify/require"
)

type matches func(event.Event) bool

func (m matches) Match(e event.Event) bool { return m(e) }

func collect(dst *[]any) func(context.Context, event.Event) error {
	return func(_ context.Context, e event.Event) error { *dst = append(*dst, e.Payload); return nil }
}

func TestHostDispatch(t *testing.T) {
	var reports, alerts []any
	a := matches(func(e event.Event) bool { return e.Payload == "A" })
	rules := subscription.Rules{a, a}
	d, err := subscription.New(
		subscription.Subscription{Name: "reports", Handler: collect(&reports)},
		subscription.Subscription{Name: "alerts", Rules: rules, Handler: collect(&alerts)},
	)
	require.NoError(t, err)
	rules[0] = matches(func(event.Event) bool { return true })
	source := make(chan event.Event, 1)
	for _, name := range []string{"A", "B", "A"} {
		source <- event.Event{Type: event.TypeTransaction, Payload: name}
		_, err = d.Dispatch(t.Context(), <-source)
		require.NoError(t, err)
	}
	require.NoError(t, d.Shutdown(t.Context()))
	source <- event.Event{}
	require.Equal(t, []any{"A", "B", "A"}, reports)
	require.Equal(t, []any{"A", "A"}, alerts)
	require.ErrorIs(t, d.Handle(t.Context(), event.Event{}), subscription.ErrClosed)
}

func TestDispatcherConfiguration(t *testing.T) {
	good := subscription.Subscription{Name: "one", Handler: collect(new([]any))}
	for _, bad := range []subscription.Subscription{
		good,
		{Name: "two"},
		{Handler: good.Handler},
		{Name: "two", Handler: good.Handler, Capacity: -1},
		{Name: "two", Handler: good.Handler, DropNewest: true},
		{Name: "two", Handler: good.Handler, Rules: subscription.Rules{nil}},
	} {
		_, err := subscription.New(good, bad)
		require.Error(t, err)
	}
}

func TestDropOnFullOptionalQueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var reports, accepted []any
		d, err := subscription.New(
			subscription.Subscription{
				Name: "alerts", Capacity: 1, Optional: true, DropNewest: true,
				Rules: subscription.Rules{matches(func(e event.Event) bool { return e.Payload != 0 })},
				Handler: func(_ context.Context, e event.Event) error {
					<-release
					accepted = append(accepted, e.Payload)
					return nil
				},
			},
			subscription.Subscription{Name: "reports", Handler: collect(&reports)},
		)
		require.NoError(t, err)
		for _, v := range []int{1, 0, 2, 3, 4} {
			r, err := d.Dispatch(t.Context(), event.Event{Payload: v})
			require.NoError(t, err)
			require.NoError(t, r.Wait(t.Context()))
			synctest.Wait()
			if v == 0 {
				require.Len(t, r, 1)
			}
			if v > 2 {
				require.ErrorIs(t, r[0].Wait(t.Context()), subscription.ErrDropped)
			}
		}
		require.Equal(t, []any{1, 0, 2, 3, 4}, reports)
		require.Equal(t, uint64(2), d.Dropped()["alerts"])
		close(release)
		require.NoError(t, d.Shutdown(t.Context()))
		require.Equal(t, []any{1, 2}, accepted)
	})
}

func TestDrainDeadlineReleasesSenders(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		calls := 0
		d, err := subscription.New(subscription.Subscription{Name: "stalled", Handler: func(context.Context, event.Event) error {
			calls++
			<-release
			return nil
		}})
		require.NoError(t, err)
		first, err := d.Dispatch(t.Context(), event.Event{})
		require.NoError(t, err)
		synctest.Wait()
		second, err := d.Dispatch(t.Context(), event.Event{})
		require.NoError(t, err)
		submit := func(ctx context.Context) <-chan error {
			result := make(chan error, 1)
			go func() { _, err := d.Dispatch(ctx, event.Event{}); result <- err }()
			return result
		}
		ctx, cancel := context.WithCancel(t.Context())
		waiting := submit(ctx)
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-waiting, context.Canceled)
		blocked := submit(t.Context())
		queued := submit(t.Context())
		synctest.Wait()
		deadline, stop := context.WithTimeout(t.Context(), time.Second)
		defer stop()
		err = d.Shutdown(deadline)
		var drain *subscription.DrainError
		require.ErrorAs(t, err, &drain)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, map[string]int{"stalled": 2}, drain.Unfinished)
		require.ErrorIs(t, <-blocked, subscription.ErrClosed)
		require.ErrorIs(t, <-queued, subscription.ErrClosed)
		require.ErrorIs(t, first.Wait(t.Context()), subscription.ErrUnknown)
		close(release)
		require.NoError(t, d.Shutdown(t.Context()))
		require.Equal(t, 1, calls)
		require.ErrorIs(t, second.Wait(t.Context()), context.Canceled)
	})
}

func TestRequiredCompletion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("sink failed")
		release := make(chan struct{})
		d, err := subscription.New(subscription.Subscription{
			Name:    "sink",
			Rules:   subscription.Rules{matches(func(e event.Event) bool { return e.Type == "match" })},
			Handler: func(context.Context, event.Event) error { <-release; return failure },
		})
		require.NoError(t, err)
		r, err := d.Dispatch(t.Context(), event.Event{Type: "match"})
		require.NoError(t, err)
		synctest.Wait()
		timeout, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		err = r.Wait(timeout)
		require.ErrorIs(t, err, subscription.ErrUnknown)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, d.Handle(t.Context(), event.Event{Type: "miss"}))
		close(release)
		require.ErrorIs(t, r.Wait(t.Context()), failure)
		require.ErrorIs(t, r.Wait(t.Context()), failure)
		require.NoError(t, d.Shutdown(t.Context()))
	})
}

func TestConcurrentOccurrenceOrder(t *testing.T) {
	var left, right []any
	d, err := subscription.New(subscription.Subscription{Name: "one", Handler: collect(&left)}, subscription.Subscription{Name: "two", Handler: collect(&right)})
	require.NoError(t, err)
	var senders sync.WaitGroup
	for i := range 100 {
		senders.Go(func() {
			if err := d.Handle(t.Context(), event.Event{Payload: i}); err != nil {
				t.Error(err)
			}
		})
	}
	senders.Wait()
	require.NoError(t, d.Shutdown(t.Context()))
	require.Len(t, left, 100)
	require.Equal(t, left, right)
}

func TestRejectTypedNilRule(t *testing.T) {
	var nilPredicate matches
	_, err := subscription.New(subscription.Subscription{Name: "nil", Rules: subscription.Rules{nilPredicate}, Handler: collect(new([]any))})
	require.Error(t, err)
	require.Error(t, subscription.Filter(nilPredicate, collect(new([]any)))(t.Context(), event.Event{}))
}

func TestPartialAdmissionOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		unblock := make(chan struct{})
		sink := func(context.Context, event.Event) error { <-unblock; return nil }
		d, err := subscription.New(
			subscription.Subscription{Name: "first", Rules: subscription.Rules{matches(func(e event.Event) bool { return e.Type == "both" })}, Handler: sink},
			subscription.Subscription{Name: "last", Handler: sink},
		)
		require.NoError(t, err)
		for range 2 {
			_, err := d.Dispatch(t.Context(), event.Event{})
			require.NoError(t, err)
			synctest.Wait()
		}
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() { result <- d.Handle(ctx, event.Event{Type: "both"}) }()
		synctest.Wait()
		cancel()
		err = <-result
		close(unblock)
		require.NoError(t, d.Shutdown(t.Context()))
		require.ErrorIs(t, err, context.Canceled)
		require.ErrorIs(t, err, subscription.ErrUnknown)
	})
}
