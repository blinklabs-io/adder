// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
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
	explicitLog bool
	mu          sync.Mutex
	pending     map[localKey]localMatch
}

func (m *localMatches) capture(account, rule string, revision uint64, i item) {
	key := localKey{account, rule}
	m.mu.Lock()
	defer m.mu.Unlock()
	if old, ok := m.pending[key]; ok {
		if old.Occurrence >= i.occurrence {
			return
		}
	} else if len(m.pending) >= 256 {
		return
	}
	if m.pending == nil {
		m.pending = make(map[localKey]localMatch)
	}
	m.pending[key] = localMatch{account, rule, revision, i.occurrence, i.localJSON}
}

func (m *localMatches) take() map[localKey]localMatch {
	m.mu.Lock()
	defer m.mu.Unlock()
	pending := m.pending
	m.pending = nil
	return pending
}

func (m *localMatches) publish(ctx context.Context, r *Router, client cloudClient, path, token string) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			for _, match := range m.take() {
				if !r.cloud.canDeliver() {
					return
				}
				if err := client.request(ctx, http.MethodPost, path, token, match, nil); err != nil && ctx.Err() == nil {
					r.diagnostic(slog.LevelWarn, "Local match update failed", slog.String("action", "local_match_failed"))
				}
			}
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
