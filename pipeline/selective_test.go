// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package pipeline

import (
	"context"
	"fmt"
	"testing"
	"testing/synctest"

	"github.com/blinklabs-io/adder/event"
	eventfilter "github.com/blinklabs-io/adder/filter/event"
	"github.com/blinklabs-io/adder/subscription"
	"github.com/stretchr/testify/require"
)

type countingInput struct {
	fakeInput
	starts int
}

func (c *countingInput) StartContext(ctx context.Context) error {
	c.starts++
	return c.fakeInput.StartContext(ctx)
}

type selectedTx struct{ index int }

func (m selectedTx) Match(e event.Event) bool {
	return e.Type == event.TypeTransaction && e.Payload == m.index
}

func TestPerOutputSelection(t *testing.T) {
	p := New()
	input := &countingInput{}
	reports, alerts := newCollectOutput(4), newCollectOutput(4)
	rb, err := eventfilter.Compile([]string{event.TypeRollback})
	require.NoError(t, err)
	p.AddInput(input)
	p.AddOutput(reports)
	p.AddFilteredOutput(alerts, selectedTx{1}, selectedTx{1}, rb)
	for run := 1; run <= 2; run++ {
		require.NoError(t, p.Start())
		require.Equal(t, run, input.starts)
		a := event.Event{Type: event.TypeTransaction, Payload: 1}
		b := event.Event{Type: event.TypeTransaction, Payload: 2}
		rewind := event.Event{Type: event.TypeRollback, Payload: "P"}
		for _, e := range []event.Event{a, b, rewind, a} {
			input.emit(e)
		}
		for _, want := range []event.Event{a, b, rewind, a} {
			got := reports.next(t)
			require.Equal(t, want.Type, got.Type)
			require.Equal(t, want.Payload, got.Payload)
		}
		for _, want := range []event.Event{a, rewind, a} {
			got := alerts.next(t)
			require.Equal(t, want.Type, got.Type)
			require.Equal(t, want.Payload, got.Payload)
		}
		require.NoError(t, p.Stop())
	}
}

func TestSelectiveMiss(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := New()
		in := &fakeInput{}
		left, right := newCollectOutput(3), newCollectOutput(3)
		observed := make(chan event.Event, 3)
		p.AddInput(in)
		p.AddFilteredOutput(left, selectedTx{1})
		p.AddFilteredOutput(right, selectedTx{2})
		p.RegisterObserver(observed)
		require.NoError(t, p.Start())
		defer func() { require.NoError(t, p.Stop()) }()

		in.emit(event.Event{Type: event.TypeTransaction, Payload: 1})
		in.emit(event.Event{Type: event.TypeBlock, Payload: "neither"})
		in.emit(event.Event{Type: event.TypeTransaction, Payload: 2})
		synctest.Wait()

		require.Len(t, left.received, 1)
		require.Len(t, right.received, 1)
		require.Equal(t, 1, (<-left.received).Payload)
		require.Equal(t, 2, (<-right.received).Payload)
		require.Len(t, observed, 3)
		for _, want := range []any{1, "neither", 2} {
			require.Equal(t, want, (<-observed).Payload)
		}
	})
}

type selectEvery struct{ n int }

func (m selectEvery) Match(e event.Event) bool {
	return e.Type == event.TypeRollback || (m.n > 0 && e.Payload.(int)%m.n == 0)
}

func BenchmarkSelectiveDelivery(b *testing.B) {
	events := make([]event.Event, 100)
	for i := range events {
		events[i] = event.Event{Type: event.TypeTransaction, Payload: i}
	}
	benchmark := func(b *testing.B, n, every int, baseline bool) {
		p := New()
		in := &fakeInput{}
		p.AddInput(in)
		outputs := make([]*collectOutput, n)
		for i := range outputs {
			outputs[i] = newCollectOutput(1)
			if baseline {
				p.AddOutput(outputs[i])
			} else {
				p.AddFilteredOutput(outputs[i], selectEvery{every})
			}
		}
		// One submission at a time means the observer has room even on a miss.
		observed := make(chan event.Event, 1)
		p.RegisterObserver(observed)
		if err := p.Start(); err != nil {
			b.Fatal(err)
		}
		defer func() {
			if err := p.Stop(); err != nil {
				b.Error(err)
			}
		}()
		completed := 0
		b.ReportAllocs()
		b.ResetTimer()
		for i := range b.N {
			evt := events[i%len(events)]
			in.emit(evt)
			if (<-observed).Payload != evt.Payload {
				b.Fatal("wrong occurrence")
			}
			if every == 0 || i%every != 0 {
				continue
			}
			for _, out := range outputs {
				if (<-out.received).Payload != evt.Payload {
					b.Fatal("wrong delivery")
				}
				completed++
			}
		}
		b.StopTimer()
		// A final matching barrier exposes unexpected deliveries even in zero-match runs.
		in.emit(event.Event{Type: event.TypeRollback})
		for _, out := range outputs {
			if (<-out.received).Type != event.TypeRollback {
				b.Fatal("unexpected delivery")
			}
		}
		expected := 0
		if every > 0 {
			expected = n * ((b.N + every - 1) / every)
		}
		if completed != expected {
			b.Fatalf("got %d deliveries, want %d", completed, expected)
		}
		b.ReportMetric(float64(completed)/b.Elapsed().Seconds(), "deliveries/s")
	}
	b.Run("baseline", func(b *testing.B) { benchmark(b, 1, 1, true) })
	for _, n := range []int{1, 10, 100} {
		for _, tc := range []struct {
			name  string
			every int
		}{{"zero", 0}, {"sparse", 10}, {"full", 1}} {
			b.Run(fmt.Sprintf("%d/%s", n, tc.name), func(b *testing.B) { benchmark(b, n, tc.every, false) })
		}
	}
}

func TestInvalidOutputRuleBeforeStart(t *testing.T) {
	var uncompiled *eventfilter.Matcher
	for _, rule := range []subscription.Matcher{nil, uncompiled} {
		in := &countingInput{}
		p := New()
		p.AddInput(in)
		p.AddFilteredOutput(newCollectOutput(1), rule)
		err := p.Start()
		if err == nil {
			require.NoError(t, p.Stop())
		}
		require.ErrorContains(t, err, "matcher")
		require.Zero(t, in.starts)
	}
}
