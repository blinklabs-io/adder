// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/json"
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
}

func (m *localMatches) capture(r *Router, account, rule string, revision uint64, i item) {
	key := localKey{account, rule}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return
	}
	old, ok := m.pending[key]
	if (ok && old.Occurrence >= i.occurrence) || (!ok && len(m.pending) >= 256) {
		return
	}
	delta := int64(cap(i.localJSON) - cap(old.Event))
	if delta > 0 && !r.reserve(delta) {
		return
	}
	if delta < 0 {
		r.releaseMemory(-delta)
	}
	if m.pending == nil {
		m.pending = make(map[localKey]localMatch)
	}
	m.pending[key] = localMatch{account, rule, revision, i.occurrence, i.localJSON}
}

// Snapshot keys only. A slow request must not pin a second copy of the batch
// or force a newer match to wait behind an obsolete one.
func (m *localMatches) keys() []localKey {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Collect(maps.Keys(m.pending))
}

func (m *localMatches) pop(key localKey) localMatch {
	m.mu.Lock()
	defer m.mu.Unlock()
	match := m.pending[key]
	delete(m.pending, key)
	return match
}

// A customer lane may finish matching after the publisher is canceled.
func (m *localMatches) close(r *Router) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.closed = true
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
				match := m.pop(key)
				err := client.request(flush, http.MethodPost, path, token, match, nil)
				r.releaseMemory(int64(cap(match.Event)))
				if err != nil && ctx.Err() == nil {
					r.diagnostic(slog.LevelWarn, "Local match update failed", slog.String("action", "local_match_failed"))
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
