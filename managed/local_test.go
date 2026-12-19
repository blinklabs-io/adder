// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/blinklabs-io/adder/event"
)

func TestLocalLatestPerAccountAndRule(t *testing.T) {
	var m localMatches
	i := item{occurrence: 2, localJSON: json.RawMessage(`{"type":"input.block"}`)}
	m.capture("alice", "one", 1, i)
	m.capture("alice", "two", 1, i)
	m.capture("bob", "one", 1, i)
	i.occurrence = 4
	m.capture("alice", "one", 2, i)
	i.occurrence = 3
	m.capture("alice", "one", 1, i)
	batch := m.take()
	if len(batch) != 3 || len(m.take()) != 0 {
		t.Fatal("incorrect pending matches")
	}
	latest := batch[localKey{"alice", "one"}]
	if latest.Occurrence != 4 || latest.Revision != 2 || batch[localKey{"alice", "two"}].Occurrence != 2 || batch[localKey{"bob", "one"}].Occurrence != 2 {
		t.Fatal("stale or cross-account match")
	}
}

func TestLocalPayloadLimit(t *testing.T) {
	e := event.Event{Type: "input.block"}
	encoded := bytes.Repeat([]byte("x"), localLimit)
	if !bytes.Equal(localPayload(e, encoded), encoded) {
		t.Fatal("changed event at limit")
	}
	var summary struct {
		Truncated bool
		Type      string
		Size      int `json:"original_bytes"`
	}
	if json.Unmarshal(localPayload(e, append(encoded, 'x')), &summary) != nil || !summary.Truncated || summary.Size != localLimit+1 || summary.Type != e.Type {
		t.Fatal("missing oversize summary")
	}
}
