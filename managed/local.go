// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/blinklabs-io/adder/event"
)

const (
	localLimit      = 64 << 10
	maxLocalReports = 3
)

type localKey struct{ account, rule string }

type localMatch struct {
	Account    string          `json:"account"`
	Rule       string          `json:"rule"`
	Revision   uint64          `json:"revision"`
	Occurrence uint64          `json:"occurrence"`
	Event      json.RawMessage `json:"event"`
}

// Only the latest event per rule survives a flush interval. A slow API can
// delay previews but must never stall a customer lane or lease renewal.
type localMatches struct {
	tests       map[string]localBudget
	closed      bool
	explicitLog bool
	mu          sync.Mutex
	pending     map[localKey]localMatch
	sending     localKey
	budgeted    bool
	cancel      context.CancelFunc
}

type localBudget struct {
	retired  bool
	revision uint64
	left     map[string]uint8
}

// Older servers omit local_tests. Once a lease receives explicit limits,
// missing entries mean off. Only a new customer revision can refill a test.
func (m *localMatches) configure(r *Router, prepared map[string]*preparedCustomer, tests map[string]map[string]uint8) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	if m.tests == nil {
		if tests == nil {
			return
		}
		m.tests = make(map[string]localBudget)
	}
	for account, c := range prepared {
		m.configureAccount(r, account, c, tests[account])
	}
}

// Caller holds m.mu.
func (m *localMatches) configureAccount(r *Router, account string, c *preparedCustomer, limits map[string]uint8) {
	old, exists := m.tests[account]
	budget := localBudget{revision: c.config.Revision, left: make(map[string]uint8)}
	for _, rule := range c.rules {
		left := limits[rule.ID]
		if left > maxLocalReports {
			left = 0
		}
		if left > 0 && exists && old.revision == budget.revision {
			// A refresh can already reflect an in-flight POST. After retirement
			// no POST can count here, but another worker may have spent reports.
			if old.retired {
				left = min(left, old.left[rule.ID])
			} else {
				left = old.left[rule.ID]
			}
		}
		if left > 0 {
			budget.left[rule.ID] = left
		} else {
			m.discard(r, localKey{account, rule.ID})
		}
	}
	m.tests[account] = budget
}

// A new occurrence may already be queued while the final POST is in flight.
func (m *localMatches) received(r *Router, key localKey, revision uint64, exhausted bool) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.budgeted {
		return false
	}
	budget := m.tests[key.account]
	if m.sending != key || budget.revision != revision || budget.left[key.rule] == 0 {
		return true
	}
	budget.left[key.rule]--
	if exhausted || budget.left[key.rule] == 0 {
		delete(budget.left, key.rule)
		m.discard(r, key)
	}
	return true
}

// Caller holds m.mu. Forget a retired request even if the same revision
// returns to this worker before the HTTP transport notices cancellation.
func (m *localMatches) discard(r *Router, key localKey) {
	if m.sending == key {
		m.cancelRequest()
	}
	if pending, ok := m.pending[key]; ok {
		delete(m.pending, key)
		r.releaseMemory(int64(cap(pending.Event)))
	}
}

func (m *localMatches) cancelRequest() {
	if m.cancel != nil {
		m.cancel()
	}
	m.sending, m.cancel = localKey{}, nil
}

// Each lane processes occurrences in order. Fence retired configurations
// under the same lock as capture so they cannot refill a flushed key.
func (m *localMatches) capture(r *Router, account, rule string, revision uint64, i item) bool {
	key := localKey{account, rule}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || (i.config != nil && i.config.localRetired) {
		return false
	}
	if budget := m.tests[account]; m.tests != nil && (budget.left[rule] == 0 || budget.revision != revision) {
		return true
	}
	old, ok := m.pending[key]
	if (ok && old.Occurrence >= i.occurrence) || (!ok && len(m.pending) >= 256) {
		return false
	}
	delta := int64(cap(i.localJSON) - cap(old.Event))
	if delta > 0 && !r.reserve(delta) {
		return false
	}
	if delta < 0 {
		r.releaseMemory(-delta)
	}
	if m.pending == nil {
		m.pending = make(map[localKey]localMatch)
	}
	m.pending[key] = localMatch{account, rule, revision, i.occurrence, i.localJSON}
	return true
}

// Reload never waits on network I/O. A request already received by the API
// may still complete. The receiver must check the reported revision.
func (m *localMatches) retire(r *Router, account string, old *appliedCustomer) {
	m.mu.Lock()
	defer m.mu.Unlock()
	old.localRetired = true
	if budget, ok := m.tests[account]; ok {
		budget.retired = true
		m.tests[account] = budget
	}
	if m.sending.account == account {
		m.cancelRequest()
	}
	for key := range m.pending {
		if key.account == account {
			m.discard(r, key)
		}
	}
}

// Snapshot keys only. A slow request must not pin a second copy of the batch
// or force a newer match to wait behind an obsolete one.
func (m *localMatches) keys() []localKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Keys(m.pending))
}

func (m *localMatches) pop(key localKey, cancel context.CancelFunc) localMatch {
	m.mu.Lock()
	defer m.mu.Unlock()
	match := m.pending[key]
	m.sending, m.cancel = key, cancel
	// Limits can first arrive while a legacy POST is in flight at the same revision.
	m.budgeted = m.tests != nil
	delete(m.pending, key)
	return match
}

// A customer lane may finish matching after the publisher is canceled.
func (m *localMatches) close(r *Router) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
	m.tests = nil
	m.cancel = nil
	for _, match := range m.pending {
		r.releaseMemory(int64(cap(match.Event)))
	}
	m.pending = nil
}

func (m *localMatches) publish(ctx context.Context, r *Router, client cloudClient, path, token string) {
	const interval = 2 * time.Second
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	defer m.close(r)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			flush, cancel := context.WithTimeout(ctx, interval)
			for _, key := range m.keys() {
				if flush.Err() != nil || !r.cloud.canDeliver() {
					break
				}
				attempt, stop := context.WithCancel(flush)
				match := m.pop(key, stop)
				if match.Account == "" {
					// A reload removed this key after keys() took its snapshot.
					stop()
					continue
				}
				err := client.request(attempt, http.MethodPost, path, token, match, nil)
				stop()
				r.releaseMemory(int64(cap(match.Event)))
				exhausted := errors.Is(err, cloudStatusError(http.StatusGone))
				if err == nil || exhausted {
					limited := m.received(r, key, match.Revision, exhausted)
					if err == nil || limited {
						continue
					}
				}
				if ctx.Err() == nil && !errors.Is(err, context.Canceled) {
					reason := "transport error"
					var status cloudStatusError
					switch {
					case errors.As(err, &status):
						reason = status.Error()
					case errors.Is(err, context.DeadlineExceeded):
						reason = "timeout"
					}
					r.diagnostic(slog.LevelWarn, "Local match update failed", slog.String("action", "local_match_failed"), slog.String("customer_id", match.Account), slog.String("rule_id", match.Rule), slog.String("error", reason))
				}
			}
			cancel()
		}
	}
}

// Oversized events must still be valid JSON, including for multibyte values.
func localPayload(e event.Event, encoded []byte) json.RawMessage {
	if len(encoded) <= localLimit {
		return encoded
	}
	fields := map[string]any{
		"timestamp": e.Timestamp, "type": e.Type, "truncated": true, "original_bytes": len(encoded),
	}
	if e.Type == event.TypeTransaction {
		ctx, hasContext := e.Context.(event.TransactionContext)
		tx, hasPayload := e.Payload.(event.TransactionEvent)
		if hasContext && hasPayload {
			fields["context"] = ctx
			fields["payload"] = compactTransaction(ctx.NetworkMagic, tx)
		}
	}
	summary, err := json.Marshal(fields)
	if err != nil || len(summary) > localLimit {
		return nil
	}
	return summary
}
