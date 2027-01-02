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
	err := (Rules{m}).Validate()
	return func(ctx context.Context, e event.Event) error {
		if err != nil {
			return err
		}
		if next == nil {
			return errors.New("filter requires a callback")
		}
		if !m.Match(e) {
			return nil
		}
		return next(ctx, e)
	}
}

// Rules selects events matching at least one predicate. Empty rules match all.
type Rules []Matcher

// Validate checks every rule, including nested alternatives. Empty Rules
// match all. A missing predicate must never count as a verified miss.
func (r Rules) Validate() error {
	return r.validate(make(map[*Matcher]bool))
}

// Slices can contain themselves. Remember each composite entry while walking
// it, then mark it complete so shared subtrees only need validation once.
func (r Rules) validate(visited map[*Matcher]bool) error {
	for i, m := range r {
		var children Rules
		switch v := m.(type) {
		case Rules:
			children = v
		case *Rules:
			if v == nil {
				return errors.New("nil matcher")
			}
			children = *v
		default:
			if nilMatcher(m) {
				return errors.New("nil matcher")
			}
			continue
		}
		if done, seen := visited[&r[i]]; seen {
			if !done {
				return errors.New("cyclic subscription rules")
			}
			continue
		}
		visited[&r[i]] = false
		if err := children.validate(visited); err != nil {
			return err
		}
		visited[&r[i]] = true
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
