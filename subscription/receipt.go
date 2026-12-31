// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package subscription

import (
	"context"
	"errors"
	"fmt"

	"github.com/blinklabs-io/adder/event"
)

// ErrDropped identifies an optional arrival rejected by a full queue.
var ErrDropped = errors.New("subscription dropped event")

// ErrUnknown means that work may have taken effect without a confirmed result.
var ErrUnknown = errors.New("delivery outcome unknown")

type result struct {
	done    chan struct{}
	aborted <-chan struct{}
	err     error
}

func (r *result) finish(err error) {
	r.err = err
	close(r.done)
}

// Delivery represents one matched occurrence. Wait may be called repeatedly.
type Delivery struct {
	Name     string
	Optional bool
	result   *result
}

// Wait returns the handler's own result, ErrDropped, or ErrUnknown when
// observation is interrupted. Canceling a wait does not retract a delivery.
func (d Delivery) Wait(ctx context.Context) error {
	r := d.result
	if r == nil {
		return ErrUnknown
	}
	select {
	case <-r.done:
		return r.err
	case <-ctx.Done():
	case <-r.aborted:
	}
	select {
	case <-r.done:
		return r.err
	default:
		return errors.Join(ErrUnknown, ctx.Err())
	}
}

// Receipt contains only matching subscriptions, in configuration order.
type Receipt []Delivery

// Wait waits for every required callback and joins errors by destination.
// A verified non-match needs no delivery. Optional results remain available
// through the individual Delivery values.
func (r Receipt) Wait(ctx context.Context) error {
	var failures []error
	for _, delivery := range r {
		if delivery.Optional {
			continue
		}
		if err := delivery.Wait(ctx); err != nil {
			failures = append(failures, fmt.Errorf("%s: %w", delivery.Name, err))
		}
	}
	return errors.Join(failures...)
}

// Handle submits an event and waits for all its required handlers.
func (d *Dispatcher) Handle(ctx context.Context, e event.Event) error {
	r, err := d.Dispatch(ctx, e)
	if err != nil {
		// Admission can fail after earlier callbacks have already started.
		// Preserve their known errors without blocking on uncertain side effects.
		for _, delivery := range r {
			if delivery.Optional {
				continue
			}
			select {
			case <-delivery.result.done:
				if cause := delivery.result.err; cause != nil {
					err = errors.Join(err, fmt.Errorf("%s: %w", delivery.Name, cause))
				}
			default:
				err = errors.Join(err, fmt.Errorf("%s: %w", delivery.Name, ErrUnknown))
			}
		}
		return err
	}
	return r.Wait(ctx)
}
