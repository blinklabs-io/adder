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

const localLimit = 64 << 10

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
	closed      bool
	explicitLog bool
	mu          sync.Mutex
	pending     map[localKey]localMatch
	sending     string
	cancel      context.CancelFunc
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
	if m.sending == account && m.cancel != nil {
		m.cancel()
	}
	for key, match := range m.pending {
		if key.account == account {
			delete(m.pending, key)
			r.releaseMemory(int64(cap(match.Event)))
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
	m.sending, m.cancel = match.Account, cancel
	delete(m.pending, key)
	return match
}

// A customer lane may finish matching after the publisher is canceled.
func (m *localMatches) close(r *Router) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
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
				if err != nil && ctx.Err() == nil && !errors.Is(err, context.Canceled) {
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
	summary, err := json.Marshal(map[string]any{
		"timestamp": e.Timestamp, "type": e.Type, "truncated": true, "original_bytes": len(encoded),
	})
	if err != nil || len(summary) > localLimit {
		return nil
	}
	return summary
}
