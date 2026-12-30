// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

// Package subscription routes immutable Adder events to Go callbacks without
// requiring an input plugin, pipeline or configuration service.
package subscription

import (
	"context"
	"errors"
	"reflect"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/output/embedded"
)

// Matcher is implemented by compiled event and Cardano filters.
type Matcher interface {
	Match(event.Event) bool
}

// Filter wraps a callback with a predicate. Nest wrappers to require all
// predicates. A miss is successful and never invokes the callback.
func Filter(m Matcher, next embedded.ContextCallbackFunc) embedded.ContextCallbackFunc {
	invalid := nilMatcher(m) || next == nil
	return func(ctx context.Context, e event.Event) error {
		if invalid {
			return errors.New("filter requires a matcher and a callback")
		}
		if !m.Match(e) {
			return nil
		}
		return next(ctx, e)
	}
}

// Rules selects events matching at least one predicate. Empty rules match all.
type Rules []Matcher

// Validate rejects a missing predicate, including an uninitialized typed
// matcher. A configuration error must never count as a verified miss.
func (r Rules) Validate() error {
	for _, m := range r {
		if nilMatcher(m) {
			return errors.New("nil matcher")
		}
	}
	return nil
}

func nilMatcher(m Matcher) bool {
	v := reflect.ValueOf(m)
	//nolint:exhaustive // IsNil is only defined for nil-capable kinds.
	switch v.Kind() {
	case reflect.Invalid:
		return true
	case reflect.Pointer, reflect.Func, reflect.Chan, reflect.Interface, reflect.Map, reflect.Slice:
		return v.IsNil()
	default:
		return false
	}
}

// Match evaluates rules in order and stops at the first match.
func (r Rules) Match(e event.Event) bool {
	for _, m := range r {
		if m != nil && m.Match(e) {
			return true
		}
	}
	return len(r) == 0
}
