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
	r := &Router{options: Options{MaxRetainedSize: 1024}}
	i := item{occurrence: 2, localJSON: json.RawMessage(`{"type":"input.block"}`)}
	m.capture(r, "alice", "one", 1, i)
	m.capture(r, "alice", "two", 1, i)
	m.capture(r, "bob", "one", 1, i)
	i.occurrence = 4
	m.capture(r, "alice", "one", 2, i)
	i.occurrence = 3
	m.capture(r, "alice", "one", 1, i)
	keys := m.keys()
	batch := map[localKey]localMatch{}
	for _, key := range keys {
		batch[key] = m.pop(key)
	}
	if len(batch) != 3 || len(m.keys()) != 0 {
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

func TestLocalPendingBudgetAndReplacement(t *testing.T) {
	r := &Router{options: Options{MaxRetainedSize: 8}}
	var m localMatches
	m.capture(r, "alice", "one", 1, item{occurrence: 1, localJSON: make([]byte, 8)})
	keys := m.keys()
	m.capture(r, "alice", "two", 1, item{occurrence: 2, localJSON: make([]byte, 8)})
	m.capture(r, "alice", "one", 2, item{occurrence: 3, localJSON: make([]byte, 4)})
	if len(keys) != 1 || len(m.keys()) != 1 || r.memory.Load() != 4 {
		t.Fatal("Local retained excess data or failed to release the replaced payload")
	}
	if match := m.pop(keys[0]); match.Occurrence != 3 {
		t.Fatal("flush picked an obsolete match")
	}
}

func TestLocalCloseRejectsLateCapture(t *testing.T) {
	r := &Router{options: Options{MaxRetainedSize: 1024}}
	var m localMatches
	i := item{occurrence: 1, localJSON: json.RawMessage(`{"type":"input.block"}`)}
	m.capture(r, "alice", "one", 1, i)
	m.close(r)
	i.occurrence++
	m.capture(r, "alice", "one", 1, i)
	if len(m.keys()) != 0 || r.memory.Load() != 0 || r.capacity.Load() != 0 {
		t.Fatal("Local retained a match after shutdown")
	}
}
