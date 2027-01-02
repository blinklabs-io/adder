// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/stretchr/testify/require"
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
		batch[key] = m.pop(key, nil)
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
	require.False(t, m.capture(r, "alice", "two", 1, item{occurrence: 2, localJSON: make([]byte, 8)}))
	m.capture(r, "alice", "one", 2, item{occurrence: 3, localJSON: make([]byte, 4)})
	if len(keys) != 1 || len(m.keys()) != 1 || r.memory.Load() != 4 {
		t.Fatal("Local retained excess data or failed to release the replaced payload")
	}
	if match := m.pop(keys[0], nil); match.Occurrence != 3 {
		t.Fatal("flush picked an obsolete match")
	}
}

func TestLocalCloseRejectsLateCapture(t *testing.T) {
	r := &Router{options: Options{MaxRetainedSize: 1024}}
	var m localMatches
	i := item{occurrence: 1, localJSON: json.RawMessage(`{"type":"input.block"}`)}
	c := &preparedCustomer{config: Customer{Revision: 1}, rules: []compiledRule{{Rule: Rule{ID: "one"}}}}
	m.configure(r, map[string]*preparedCustomer{"alice": c}, map[string]map[string]uint8{"alice": {"one": 3}})
	m.capture(r, "alice", "one", 1, i)
	m.close(r)
	require.Nil(t, m.tests)
	i.occurrence++
	m.capture(r, "alice", "one", 1, i)
	if len(m.keys()) != 0 || r.memory.Load() != 0 || r.capacity.Load() != 0 {
		t.Fatal("Local retained a match after shutdown")
	}
}

func TestLocalCutoverRejectsRetiredLane(t *testing.T) {
	for _, remove := range []bool{true, false} {
		b := newAcceptanceBundle(t)
		m := &localMatches{}
		worker := &cloudWorker{ctx: t.Context(), until: time.Now().Add(time.Minute), local: m}
		customer := localCustomer("alice")
		assign := func(gen uint64, assigned bool) {
			cfg := &cloudConfiguration{Manifest: Manifest{Generation: gen}}
			if assigned {
				customer.Revision = gen
				raw, err := json.Marshal(customer)
				require.NoError(t, err)
				cfg.Manifest.Customers = []CustomerRef{{ID: "alice", Revision: gen, File: "alice.json"}}
				cfg.Customers = map[string]json.RawMessage{"alice.json": raw}
			}
			worker.bundle.Store(cfg)
		}
		assign(1, true)
		r := b.start(t, func(r *Router) { r.cloud = worker })
		active := func() *appliedCustomer {
			t.Helper()
			r.mu.Lock()
			defer r.mu.Unlock()
			lane := r.lanes[customer.ID]
			if lane == nil || lane.active == nil {
				t.Fatal("missing active assignment")
			}
			return lane.active
		}
		old := active()
		i := item{occurrence: 1, config: old, localJSON: json.RawMessage("{}")}
		attempt, cancel := context.WithCancel(t.Context())
		defer cancel()
		m.capture(r, "alice", "other", 1, i)
		inFlight := m.pop(localKey{"alice", "other"}, cancel)
		r.releaseMemory(int64(cap(inFlight.Event)))
		m.capture(r, "alice", "blocks", 1, i)
		require.Len(t, m.keys(), 1)
		assign(2, !remove)
		_, err := r.ReloadAll(t.Context(), 2)
		require.NoError(t, err)
		require.Empty(t, m.keys(), "pending report survived cutover")
		require.ErrorIs(t, attempt.Err(), context.Canceled)
		if remove {
			assign(3, true)
			_, err = r.ReloadAll(t.Context(), 3)
			require.NoError(t, err)
		}
		next := active()
		m.capture(r, "alice", "blocks", customer.Revision, item{occurrence: 3, config: next, localJSON: json.RawMessage("{}")})
		sent := m.pop(localKey{"alice", "blocks"}, nil)
		require.Equal(t, uint64(3), sent.Occurrence)
		r.releaseMemory(int64(cap(sent.Event)))
		i.occurrence = 2
		m.capture(r, "alice", "blocks", 1, i)
		require.Empty(t, m.keys(), "retired lane overwrote flushed report")
	}
}

func TestOptInStopsAfterThreeReports(t *testing.T) {
	var m localMatches
	r := &Router{options: Options{MaxRetainedSize: 4096}}
	c := &preparedCustomer{config: Customer{Revision: 2}, rules: []compiledRule{{Rule: Rule{ID: "one"}}, {Rule: Rule{ID: "two"}}}}
	m.configure(r, map[string]*preparedCustomer{"alice": c}, map[string]map[string]uint8{"alice": {"one": 3}})
	key := localKey{"alice", "one"}
	for n := uint64(1); n <= 4; n++ {
		i := item{occurrence: n, localJSON: json.RawMessage("{}")}
		m.capture(r, "alice", "two", 2, i)
		m.capture(r, "bob", "one", 2, i)
		m.capture(r, "alice", "one", 2, i)
		if n == 4 {
			require.Empty(t, m.keys())
			break
		}
		require.Equal(t, []localKey{key}, m.keys())
		got := m.pop(key, nil)
		r.releaseMemory(int64(cap(got.Event)))
		if n == 3 {
			m.capture(r, "alice", "one", 2, item{occurrence: 5, localJSON: json.RawMessage("{}")})
		}
		m.received(r, key, 2, false)
	}
	require.Zero(t, r.memory.Load())
}

func TestLocalLimitRefreshWithoutRuleEdit(t *testing.T) {
	b := newAcceptanceBundle(t)
	m := &localMatches{}
	worker := &cloudWorker{ctx: t.Context(), until: time.Now().Add(time.Minute), local: m}
	customer := localCustomer("alice")
	raw, err := json.Marshal(customer)
	require.NoError(t, err)
	assign := func(generation uint64, remaining uint8) {
		worker.bundle.Store(&cloudConfiguration{
			Manifest: Manifest{Generation: generation, Customers: []CustomerRef{
				{ID: "alice", Revision: 1, File: "alice.json"},
			}},
			Customers:  map[string]json.RawMessage{"alice.json": raw},
			LocalTests: map[string]map[string]uint8{"alice": {"blocks": remaining}},
		})
	}
	assign(1, 3)
	r := b.start(t, func(r *Router) { r.cloud = worker })
	capture := func(n uint64) {
		m.capture(r, "alice", "blocks", 1, item{occurrence: n, localJSON: json.RawMessage("{}")})
	}
	capture(1)
	require.Len(t, m.keys(), 1)
	withLimit := r.historyWeight
	assign(2, 0)
	_, err = r.ReloadAll(t.Context(), 2)
	require.NoError(t, err)
	require.Less(t, r.historyWeight, withLimit, "disabling should release the per-rule history reservation")
	require.Empty(t, m.keys(), "disabled test still holds a queued report")
	capture(2)
	require.Empty(t, m.keys(), "disabled test accepted another event")
	withoutLimit := r.historyWeight
	assign(3, 2)
	_, err = r.ReloadAll(t.Context(), 3)
	require.NoError(t, err)
	require.Equal(t, withLimit, r.historyWeight)
	worker.bundle.Store(&cloudConfiguration{Manifest: Manifest{Generation: 4}, LocalTests: map[string]map[string]uint8{}})
	_, err = r.ReloadAll(t.Context(), 4)
	require.NoError(t, err)
	require.Greater(t, r.historyWeight, withoutLimit, "retired limits still occupy revision history")
}

func TestLateLocalResponseAfterReassignment(t *testing.T) {
	var m localMatches
	r := &Router{options: Options{MaxRetainedSize: 1024}}
	c := &preparedCustomer{config: Customer{Revision: 1}, rules: []compiledRule{{Rule: Rule{ID: "one"}}}}
	tests := map[string]map[string]uint8{"alice": {"one": 1}}
	key := localKey{"alice", "one"}
	m.configure(r, map[string]*preparedCustomer{"alice": c}, tests)
	m.capture(r, "alice", "one", 1, item{occurrence: 1, localJSON: json.RawMessage("{}")})
	old := m.pop(key, nil)
	r.releaseMemory(int64(cap(old.Event)))
	m.retire(r, "alice", &appliedCustomer{})
	m.configure(r, map[string]*preparedCustomer{"alice": c}, tests)
	m.capture(r, "alice", "one", 1, item{occurrence: 2, localJSON: json.RawMessage("{}")})
	m.received(r, key, old.Revision, true)
	require.Equal(t, []localKey{key}, m.keys(), "late response ended replacement test")
}

func TestLocalReportResponseHandling(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := &Router{
			options: Options{MaxRetainedSize: 4096},
			cloud:   &cloudWorker{ctx: ctx, until: time.Now().Add(time.Minute)},
		}
		var m localMatches
		c := &preparedCustomer{config: Customer{Revision: 1}, rules: []compiledRule{{Rule: Rule{ID: "blocks"}}}}
		tests := map[string]map[string]uint8{"alice": {"blocks": 2}}
		m.configure(r, map[string]*preparedCustomer{"alice": c}, tests)
		var requests int
		client := cloudClient{origin: "https://example.test", client: &http.Client{Transport: heartbeatTransport(func(req *http.Request) (*http.Response, error) {
			requests++
			status := http.StatusNoContent
			switch requests {
			case 1:
				status = http.StatusServiceUnavailable
			case 4:
				status = http.StatusGone
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}}
		go m.publish(ctx, r, client, "worker/matches", "fixture")
		synctest.Wait()
		for n := uint64(1); n <= 6; n++ {
			if n == 5 {
				m.retire(r, "alice", &appliedCustomer{})
				c.config.Revision++
			}
			m.configure(r, map[string]*preparedCustomer{"alice": c}, tests)
			m.capture(r, "alice", "blocks", c.config.Revision, item{occurrence: n, localJSON: json.RawMessage("{}")})
			time.Sleep(2 * time.Second)
			synctest.Wait()
			require.Equal(t, []int{1, 2, 3, 3, 4, 4}[n-1], requests, "occurrence %d", n)
		}
		require.Zero(t, r.memory.Load())
	})
}

func TestLocalReloadWhileReceiptInFlight(t *testing.T) {
	var m localMatches
	r := &Router{options: Options{MaxRetainedSize: 1024}}
	c := &preparedCustomer{config: Customer{Revision: 1}, rules: []compiledRule{{Rule: Rule{ID: "blocks"}}}}
	key := localKey{"alice", "blocks"}
	m.configure(r, map[string]*preparedCustomer{"alice": c}, map[string]map[string]uint8{"alice": {"blocks": 3}})
	for n := uint64(1); n <= 3; n++ {
		m.capture(r, "alice", "blocks", 1, item{occurrence: n, localJSON: json.RawMessage("{}")})
		sent := m.pop(key, nil)
		require.Equal(t, n, sent.Occurrence, "a refreshed count and late response charged the same receipt twice")
		r.releaseMemory(int64(cap(sent.Event)))
		if n == 1 {
			// The server persisted this receipt before the HTTP response arrived.
			m.configure(r, map[string]*preparedCustomer{"alice": c}, map[string]map[string]uint8{"alice": {"blocks": 2}})
		}
		m.received(r, key, 1, false)
	}
	m.capture(r, "alice", "blocks", 1, item{occurrence: 4, localJSON: json.RawMessage("{}")})
	require.Empty(t, m.keys())
}

func TestLocalExhaustionSurvivesReassignment(t *testing.T) {
	var m localMatches
	r := &Router{options: Options{MaxRetainedSize: 1024}}
	c := &preparedCustomer{config: Customer{Revision: 1}, rules: []compiledRule{{Rule: Rule{ID: "one"}}}}
	tests := map[string]map[string]uint8{"alice": {"one": 1}}
	key := localKey{"alice", "one"}
	m.configure(r, map[string]*preparedCustomer{"alice": c}, tests)
	m.capture(r, "alice", "one", 1, item{occurrence: 1, localJSON: json.RawMessage("{}")})
	sent := m.pop(key, nil)
	r.releaseMemory(int64(cap(sent.Event)))
	m.received(r, key, sent.Revision, false)
	m.retire(r, "alice", &appliedCustomer{})
	m.configure(r, map[string]*preparedCustomer{"alice": c}, tests)
	m.capture(r, "alice", "one", 1, item{occurrence: 2, localJSON: json.RawMessage("{}")})
	require.Empty(t, m.keys())
}

func TestLocalEmptyBundleEnablesLimits(t *testing.T) {
	b := newAcceptanceBundle(t)
	m := &localMatches{}
	worker := &cloudWorker{ctx: t.Context(), until: time.Now().Add(time.Minute), local: m}
	worker.bundle.Store(&cloudConfiguration{
		Manifest:   Manifest{Generation: 1, Customers: []CustomerRef{}},
		Customers:  map[string]json.RawMessage{},
		LocalTests: map[string]map[string]uint8{},
	})
	r := b.start(t, func(r *Router) { r.cloud = worker })
	raw, err := json.Marshal(localCustomer("alice"))
	require.NoError(t, err)
	worker.bundle.Store(&cloudConfiguration{
		Manifest:  Manifest{Generation: 2, Customers: []CustomerRef{{ID: "alice", Revision: 1, File: "alice.json"}}},
		Customers: map[string]json.RawMessage{"alice.json": raw},
	})
	_, err = r.ReloadAll(t.Context(), 2)
	require.NoError(t, err)
	m.capture(r, "alice", "blocks", 1, item{occurrence: 1, localJSON: json.RawMessage("{}")})
	require.Empty(t, m.keys())
}

func TestLocalLegacyGoneIsDiagnostic(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		r := &Router{
			options:     Options{MaxRetainedSize: 4096},
			cloud:       &cloudWorker{ctx: ctx, until: time.Now().Add(time.Minute)},
			diagnostics: make(chan diagnosticEntry, 1),
		}
		var m localMatches
		var requests int
		c := &preparedCustomer{config: Customer{Revision: 1}, rules: []compiledRule{{Rule: Rule{ID: "blocks"}}}}
		client := cloudClient{origin: "https://example.test", client: &http.Client{Transport: heartbeatTransport(func(req *http.Request) (*http.Response, error) {
			requests++
			if requests == 2 {
				// The second legacy request is still in flight when limits arrive.
				m.configure(r, map[string]*preparedCustomer{"alice": c}, map[string]map[string]uint8{"alice": {"blocks": 3}})
			}
			return &http.Response{StatusCode: http.StatusGone, Body: io.NopCloser(strings.NewReader(""))}, nil
		})}}
		go m.publish(ctx, r, client, "worker/matches", "fixture")
		synctest.Wait()
		for n := uint64(1); n <= 4; n++ {
			m.capture(r, "alice", "blocks", 1, item{occurrence: n, localJSON: json.RawMessage("{}")})
			time.Sleep(2 * time.Second)
			synctest.Wait()
			if n <= 2 {
				require.Len(t, r.diagnostics, 1)
				entry := <-r.diagnostics
				require.Equal(t, slog.LevelWarn, entry.level)
				require.Equal(t, "Local match update failed", entry.message)
				require.Contains(t, entry.attrs, slog.String("error", "worker control request returned HTTP 410"))
			} else {
				require.Empty(t, r.diagnostics, "budget exhaustion should be silent")
			}
		}
		require.Equal(t, 3, requests, "only the first budgeted 410 should end the test")
		require.Zero(t, r.memory.Load())
	})
}

func TestLocalLegacyReceiptCannotSpendNewLimit(t *testing.T) {
	for _, gone := range []bool{false, true} {
		var m localMatches
		r := &Router{options: Options{MaxRetainedSize: 1024}}
		key := localKey{"alice", "blocks"}
		c := &preparedCustomer{config: Customer{Revision: 1}, rules: []compiledRule{{Rule: Rule{ID: key.rule}}}}
		capture := func(n uint64) {
			m.capture(r, key.account, key.rule, 1, item{occurrence: n, localJSON: json.RawMessage("{}")})
		}
		capture(1)
		legacy := m.pop(key, nil)
		r.releaseMemory(int64(cap(legacy.Event)))
		m.configure(r, map[string]*preparedCustomer{key.account: c}, map[string]map[string]uint8{key.account: {key.rule: 1}})
		capture(2)
		m.received(r, key, legacy.Revision, gone)
		next := m.pop(key, nil)
		require.Equal(t, uint64(2), next.Occurrence, "legacy response (gone=%t) discarded the new test", gone)
		r.releaseMemory(int64(cap(next.Event)))
		m.received(r, key, next.Revision, false)
		capture(3)
		require.Empty(t, m.keys())
		require.Zero(t, r.memory.Load())
	}
}

func TestLocalReassignmentHonorsLowerServerLimit(t *testing.T) {
	var m localMatches
	r := &Router{options: Options{MaxRetainedSize: 4096}}
	key := localKey{"alice", "blocks"}
	c := &preparedCustomer{config: Customer{Revision: 1}, rules: []compiledRule{{Rule: Rule{ID: key.rule}}}}
	assign := func(left uint8) {
		m.configure(r, map[string]*preparedCustomer{key.account: c}, map[string]map[string]uint8{key.account: {key.rule: left}})
	}
	assign(3)
	m.retire(r, key.account, &appliedCustomer{})
	// Another worker accepted two reports during the handoff.
	assign(1)
	m.capture(r, key.account, key.rule, 1, item{occurrence: 1, localJSON: json.RawMessage("{}")})
	sent := m.pop(key, nil)
	require.Equal(t, uint64(1), sent.Occurrence)
	r.releaseMemory(int64(cap(sent.Event)))
	m.received(r, key, sent.Revision, false)
	m.capture(r, key.account, key.rule, 1, item{occurrence: 2, localJSON: json.RawMessage("{}")})
	require.Empty(t, m.keys())
	require.Zero(t, r.memory.Load())
}
