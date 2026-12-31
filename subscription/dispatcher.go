// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package subscription

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/output/embedded"
)

// Subscription describes one ordered callback. Capacity counts queued
// occurrences in addition to one in flight. Zero selects one queue slot.
// Only optional subscriptions may drop the newest arrival on overflow.
type Subscription struct {
	Name       string
	Rules      Rules
	Handler    embedded.ContextCallbackFunc
	Capacity   int
	Optional   bool
	DropNewest bool
}

// Dispatcher owns its queues and workers. The caller owns the event source.
type Dispatcher struct {
	lanes    []*lane
	turn     chan struct{}
	mu       sync.Mutex
	stopping chan struct{}
	drained  chan struct{}
	ctx      context.Context
	abort    context.CancelFunc
}

type lane struct {
	Subscription
	jobs    chan job
	space   chan struct{}
	pending int // guarded by Dispatcher.mu
	dropped atomic.Uint64
}

type job struct {
	ctx    context.Context
	event  event.Event
	result *result
}

// ErrClosed means the dispatcher is no longer accepting work.
var ErrClosed = errors.New("dispatcher is shutting down")

// New starts one worker per subscription after validating all configuration.
// Call Shutdown to release the workers.
func New(subs ...Subscription) (*Dispatcher, error) {
	names := make(map[string]bool, len(subs))
	lanes := make([]*lane, 0, len(subs))
	for _, sub := range subs {
		if strings.TrimSpace(sub.Name) == "" || names[sub.Name] {
			return nil, fmt.Errorf("empty or duplicate subscription name %q", sub.Name)
		}
		names[sub.Name] = true
		if sub.Handler == nil || sub.Capacity < 0 ||
			sub.DropNewest && !sub.Optional {
			return nil, fmt.Errorf("invalid subscription %q", sub.Name)
		}
		if err := sub.Rules.Validate(); err != nil {
			return nil, fmt.Errorf("subscription %q: %w", sub.Name, err)
		}
		sub.Rules = slices.Clone(sub.Rules)
		lanes = append(lanes, &lane{
			Subscription: sub,
			jobs:         make(chan job, max(1, sub.Capacity)),
			space:        make(chan struct{}, 1),
		})
	}
	ctx, abort := context.WithCancel(context.Background())
	d := &Dispatcher{
		lanes:    lanes,
		turn:     make(chan struct{}, 1),
		stopping: make(chan struct{}),
		drained:  make(chan struct{}),
		ctx:      ctx,
		abort:    abort,
	}
	var workers sync.WaitGroup
	for _, l := range lanes {
		workers.Go(func() { d.run(l) })
	}
	go func() {
		workers.Wait()
		close(d.drained)
	}()
	return d, nil
}

// Dropped reports optional queue overflows by subscription name.
func (d *Dispatcher) Dropped() map[string]uint64 {
	counts := make(map[string]uint64, len(d.lanes))
	for _, l := range d.lanes {
		counts[l.Name] = l.dropped.Load()
	}
	return counts
}

// Dispatch enqueues each matching subscription once. Concurrent submissions
// are serialized so all subscribers agree on occurrence order. On cancellation
// or shutdown the receipt still identifies any previously accepted deliveries.
// Keep ctx live until completion if handlers should finish processing.
func (d *Dispatcher) Dispatch(ctx context.Context, e event.Event) (Receipt, error) {
	select {
	case <-d.stopping:
		return nil, ErrClosed
	case <-ctx.Done():
		return nil, ctx.Err()
	case d.turn <- struct{}{}:
	}
	defer func() { <-d.turn }()
	select {
	case <-d.stopping:
		return nil, ErrClosed
	default:
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var receipt Receipt
	for _, l := range d.lanes {
		if !l.Rules.Match(e) {
			continue
		}
		r := &result{done: make(chan struct{}), aborted: d.ctx.Done()}
		if err := d.enqueue(ctx, l, job{ctx, e, r}); err != nil {
			return receipt, err
		}
		receipt = append(receipt, Delivery{Name: l.Name, Optional: l.Optional, result: r})
	}
	return receipt, nil
}

func (d *Dispatcher) enqueue(ctx context.Context, l *lane, j job) error {
	for {
		// Only the non-blocking send races with shutdown. Serialize it with
		// closing the queues and taking the unfinished-work snapshot.
		d.mu.Lock()
		if err := ctx.Err(); err != nil {
			d.mu.Unlock()
			return err
		}
		select {
		case <-d.stopping:
			d.mu.Unlock()
			return ErrClosed
		default:
		}
		select {
		case l.jobs <- j:
			l.pending++
			d.mu.Unlock()
			return nil
		default:
		}
		d.mu.Unlock()
		if l.DropNewest {
			l.dropped.Add(1)
			j.result.finish(ErrDropped)
			return nil
		}
		select {
		case <-l.space:
		case <-d.stopping:
			return ErrClosed
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (d *Dispatcher) run(l *lane) {
	for j := range l.jobs {
		// At most one sender can wait for space. A stale notification only
		// prompts a retry and cannot permit a send into a full queue.
		select {
		case l.space <- struct{}{}:
		default:
		}
		err := d.invoke(l.Handler, j)
		d.mu.Lock()
		l.pending--
		j.result.finish(err)
		d.mu.Unlock()
	}
}

func (d *Dispatcher) invoke(handler embedded.ContextCallbackFunc, j job) error {
	if err := d.ctx.Err(); err != nil {
		return err
	}
	if err := j.ctx.Err(); err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(j.ctx)
	stop := context.AfterFunc(d.ctx, cancel)
	defer stop()
	defer cancel()
	return handler(ctx, j.event)
}

// DrainError reports queued and running callbacks at the shutdown deadline.
type DrainError struct {
	Unfinished map[string]int
	Err        error
}

func (e *DrainError) Error() string {
	return fmt.Sprintf("unfinished subscriptions %v: %v", e.Unfinished, e.Err)
}
func (e *DrainError) Unwrap() error { return e.Err }

// Shutdown immediately stops admission, releases blocked senders, and waits
// for accepted jobs. At the deadline it requests cancellation and returns
// without waiting for callbacks that ignore cancellation. It is safe to repeat.
func (d *Dispatcher) Shutdown(ctx context.Context) error {
	d.mu.Lock()
	select {
	case <-d.stopping:
	default:
		close(d.stopping)
		for _, l := range d.lanes {
			close(l.jobs)
		}
	}
	d.mu.Unlock()
	select {
	case <-d.drained:
		d.abort()
		return nil
	case <-ctx.Done():
		d.mu.Lock()
		unfinished := make(map[string]int)
		for _, l := range d.lanes {
			if l.pending > 0 {
				unfinished[l.Name] = l.pending
			}
		}
		d.mu.Unlock()
		d.abort()
		if len(unfinished) == 0 {
			return nil
		}
		return &DrainError{Unfinished: unfinished, Err: ctx.Err()}
	}
}
