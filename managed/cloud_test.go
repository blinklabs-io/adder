// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
)

type heartbeatTransport func(*http.Request) (*http.Response, error)

func (rt heartbeatTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return rt(req)
}

// Use virtual time so even a 1 ms lease has deterministic network timing.
func TestCloudHeartbeatRetriesBeforeExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for ms := int64(1); ms <= 20000; ms++ {
			testHeartbeatRetry(t, ms, false)
		}
		testHeartbeatRetry(t, 20, true)
	})
}

func testHeartbeatRetry(t *testing.T, ms int64, outage bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	until := time.Now().Add(time.Duration(ms) * time.Millisecond)
	router := &Router{cloud: &cloudWorker{ctx: ctx, until: until}}
	attempts, renewals := 0, 0
	transport := heartbeatTransport(func(req *http.Request) (*http.Response, error) {
		if err := req.Context().Err(); err != nil {
			return nil, err
		}
		attempts++
		status := http.StatusOK
		if outage || attempts%2 == 1 {
			status = http.StatusServiceUnavailable
		}
		body := fmt.Sprintf(`{"generation":1,"lease_ms":%d}`, ms)
		return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	client := cloudClient{origin: "https://worker.invalid", client: &http.Client{Transport: transport}}
	err := client.maintainLease(ctx, "test/heartbeat", "token", until, router, func(uint64) {
		renewals++
		if renewals == 2 {
			cancel()
		}
	})
	if outage {
		if attempts != 2 || !errors.Is(err, errCloudLeaseEnded) || router.cloud.canDeliver() {
			t.Fatalf("persistent outage: attempts=%d err=%v", attempts, err)
		}
		return
	}
	if attempts != 4 || renewals != 2 || !errors.Is(err, context.Canceled) {
		t.Fatalf("%d ms lease: attempts=%d renewals=%d err=%v", ms, attempts, renewals, err)
	}
}

func TestCloudRenewsLeaseDuringSlowReload(t *testing.T) {
	const workerID = "8acb0ed7a6a6788912345678ccab4291"
	const lease = 2 * time.Second
	firstRenewalEnds := make(chan time.Time, 1)
	transientFailure := make(chan struct{})
	recovered := make(chan struct{})
	applied := make(chan struct{})
	var heartbeats atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reply := cloudLeaseResponse{Generation: 1, LeaseMS: lease.Milliseconds()}
		switch r.URL.Path {
		case "/worker/v1/register":
			reply.ID, reply.Token = workerID, "test-token"
			_ = json.NewEncoder(w).Encode(reply)
		case "/worker/v1/" + workerID + "/heartbeat":
			reply.Generation = 2
			switch heartbeats.Add(1) {
			case 1:
				firstRenewalEnds <- time.Now().Add(lease)
			case 2:
				close(transientFailure)
				http.Error(w, "temporary outage", http.StatusServiceUnavailable)
				return
			case 3:
				close(recovered)
			}
			_ = json.NewEncoder(w).Encode(reply)
		case "/worker/v1/" + workerID + "/configuration":
			generation := uint64(1)
			if heartbeats.Load() != 0 {
				generation = 2
			}
			_ = json.NewEncoder(w).Encode(cloudConfiguration{Manifest: Manifest{Generation: generation}})
		case "/worker/v1/" + workerID + "/applied":
			var ack struct {
				Generation uint64
				Rejected   bool
			}
			if err := json.NewDecoder(r.Body).Decode(&ack); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if ack.Rejected {
				t.Errorf("worker rejected generation %d", ack.Generation)
			} else if ack.Generation == 2 {
				close(applied)
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	entered := make(chan *Router, 1)
	release := make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	stopped := make(chan error, 1)
	go func() {
		stopped <- RunCloud(ctx, CloudOptions{APIOrigin: server.URL, EnrollmentToken: "test-enrollment-token-is-long-enough"},
			Options{ReloadTimeout: 18 * time.Second}, func(ctx context.Context, router *Router) (func() error, error) {
				if err := router.StartContext(ctx); err != nil {
					return nil, err
				}
				router.beforeSwitch = func() {
					entered <- router
					<-release
				}
				return router.Stop, nil
			})
	}()
	defer func() {
		cancel()
		unblock()
		select {
		case err := <-stopped:
			if err != nil && !t.Failed() {
				t.Errorf("worker stopped with error: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("worker did not stop")
		}
	}()

	var router *Router
	select {
	case router = <-entered:
	case <-time.After(8 * time.Second):
		t.Fatal("test did not reach the configuration reload")
	}
	oldDeadline := <-firstRenewalEnds
	select {
	case <-transientFailure:
	case <-time.After(time.Until(oldDeadline)):
		t.Fatal("heartbeat stalled during reload, through the previous lease deadline")
	}
	select {
	case <-recovered:
	case <-time.After(time.Until(oldDeadline)):
		t.Fatal("transient heartbeat failure did not recover before lease expiry")
	}
	timer := time.NewTimer(time.Until(oldDeadline.Add(100 * time.Millisecond)))
	defer timer.Stop()
	select {
	case <-timer.C:
	case <-applied:
		t.Fatal("reload applied before the test released it")
	}
	if !router.cloud.canDeliver() {
		t.Fatal("worker lost its lease despite successful heartbeat during reload")
	}
	unblock()
	select {
	case <-applied:
		if generation := router.Status().AppliedGeneration; generation != 2 {
			t.Fatalf("applied generation %d, want 2", generation)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("worker never acknowledged the completed reload")
	}
}

func TestCloudStopsAfterUnrenewedLease(t *testing.T) {
	const workerID = "8acb0ed7a6a6788912345678ccab4291"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/worker/v1/register":
			_ = json.NewEncoder(w).Encode(cloudLeaseResponse{ID: workerID, Token: "test-token", Generation: 1, LeaseMS: 750})
		case "/worker/v1/" + workerID + "/configuration":
			_ = json.NewEncoder(w).Encode(cloudConfiguration{Manifest: Manifest{Generation: 1}})
		case "/worker/v1/" + workerID + "/applied":
			w.WriteHeader(http.StatusNoContent)
		default:
			http.Error(w, "temporary outage", http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()

	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var canDeliver func() bool
	err := RunCloud(ctx, CloudOptions{APIOrigin: server.URL, EnrollmentToken: "test-enrollment-token-is-long-enough"},
		Options{}, func(ctx context.Context, router *Router) (func() error, error) {
			canDeliver = router.cloud.canDeliver
			return router.Stop, router.StartContext(ctx)
		})
	if !errors.Is(err, errCloudLeaseEnded) || canDeliver == nil || canDeliver() {
		t.Fatalf("worker did not stop delivery at lease expiry: %v", err)
	}
}

func TestCloudValidatesOriginAndEnrollment(t *testing.T) {
	const token = "enrollment-token-for-local-tests-only"
	for _, origin := range []string{
		"http://example.org", "https://user@example.org", "https://example.org/path",
		"https://example.org?", "https://example.org#fragment", "",
	} {
		if _, err := newCloudClient(CloudOptions{APIOrigin: origin, EnrollmentToken: token}); err == nil {
			t.Errorf("accepted invalid origin %q", origin)
		}
	}
	if _, err := newCloudClient(CloudOptions{APIOrigin: "https://example.org"}); err == nil {
		t.Error("accepted missing enrollment token")
	}
}

func TestCloudAssignmentRoutesToWebhook(t *testing.T) {
	for _, mode := range []string{"success", "stalled", "rate-limited", "recovery"} {
		t.Run(mode, func(t *testing.T) {
			testCloudWebhook(t, mode)
		})
	}
}

func testCloudWebhook(t *testing.T, mode string) {
	const (
		enrollment = "enrollment-token-for-local-tests-only"
		id         = "0123456789abcdef0123456789abcdef"
		base       = "/worker/v1/" + id
	)
	delivered := make(chan string, 1)
	unblock := make(chan struct{})
	var calls atomic.Int32
	receiver := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.Header.Get("Authorization") != "" {
			t.Error("worker credentials forwarded to destination")
		}
		var body struct{ Payload struct{ BlockHash string } }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		select {
		case delivered <- body.Payload.BlockHash:
		default:
			t.Error("unexpected delivery")
		}
		switch mode {
		case "recovery":
			if calls.Load() == 1 {
				<-r.Context().Done()
			} else {
				w.WriteHeader(http.StatusNoContent)
			}
		case "stalled":
			select {
			case <-r.Context().Done():
			case <-unblock:
			}
		case "rate-limited":
			w.Header().Set("Retry-After", "86400")
			w.WriteHeader(http.StatusTooManyRequests)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer receiver.Close()
	defer close(unblock)
	customer := localCustomer("alice")
	customer.Destinations = []Destination{{
		ID: "remote", Plugin: "webhook",
		Credentials: map[string]CredentialRef{"url": {File: "hook.json", Version: 1}},
		LimitGroup:  receiver.Listener.Addr().String(), IntervalMS: 1,
	}}
	bundle := map[string]any{
		"manifest":    Manifest{Generation: 1, Customers: []CustomerRef{{ID: customer.ID, Revision: 1, File: "manifest.json"}}},
		"customers":   map[string]Customer{"manifest.json": customer},
		"credentials": map[string]credential{"hook.json": {CustomerID: customer.ID, Version: 1, Value: receiver.URL}},
	}
	applied := make(chan struct{}, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		want := "Bearer assigned"
		if r.URL.Path == "/worker/v1/register" {
			want = "Bearer " + enrollment
		}
		if r.Header.Get("Authorization") != want {
			t.Error("unexpected bearer token")
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.Method + " " + r.URL.Path {
		case "POST /worker/v1/register":
			_ = json.NewEncoder(w).Encode(cloudLeaseResponse{ID: id, Token: "assigned", Generation: 1, LeaseMS: 20000})
		case "GET " + base + "/configuration":
			_ = json.NewEncoder(w).Encode(bundle)
		case "POST " + base + "/applied":
			var ack struct {
				Generation int
				Rejected   bool
			}
			if err := json.NewDecoder(r.Body).Decode(&ack); err != nil || ack.Generation != 1 || ack.Rejected {
				t.Error("worker failed to acknowledge the assignment")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			select {
			case applied <- struct{}{}:
			default:
				t.Error("duplicate acknowledgement")
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	ready := make(chan *Router, 1)
	stopped := make(chan error, 1)
	options := Options{AllowLocalTargets: true, AllowedHosts: []string{"127.0.0.1"}}
	if mode == "recovery" {
		options.SendTimeout = 800 * time.Millisecond
	}
	go func() {
		stopped <- RunCloud(ctx, CloudOptions{APIOrigin: server.URL, EnrollmentToken: enrollment},
			options,
			func(ctx context.Context, router *Router) (func() error, error) {
				if err := router.StartContext(ctx); err != nil {
					return nil, err
				}
				ready <- router
				return router.Stop, nil
			})
	}()
	select {
	case <-applied:
	case err := <-stopped:
		t.Fatalf("worker stopped before applying configuration: %v", err)
	case <-ctx.Done():
		t.Fatal("configuration not applied")
	}
	router := <-ready
	router.dispatch(block("synthetic"))
	select {
	case got := <-delivered:
		if got != "synthetic" {
			t.Errorf("unexpected block %q", got)
		}
	case <-ctx.Done():
		t.Error("no delivery")
	}
	if mode == "rate-limited" || mode == "recovery" {
		router.dispatch(block("queued"))
	}
	if mode == "recovery" {
		select {
		case got := <-delivered:
			require.Equal(t, "queued", got)
		case <-ctx.Done():
			t.Fatal("timed out receiver prevented the next event")
		}
	}
	if mode == "rate-limited" {
		router.mu.Lock()
		var transport *limitedTransport
		if lane := router.lanes["alice"]; lane != nil && lane.active != nil {
			if dest := lane.active.destinations["remote"]; dest != nil {
				transport = dest.transport
			}
		}
		router.mu.Unlock()
		if transport == nil {
			t.Fatal("missing webhook transport")
			return
		}
		require.Eventually(t, func() bool {
			_, waiting := transport.quotaTime()
			return waiting
		}, 3*time.Second, time.Millisecond, "did not observe Retry-After")
		transport.group.mu.Lock()
		wait := time.Until(transport.group.next)
		transport.group.mu.Unlock()
		require.LessOrEqual(t, wait, time.Minute)
		require.Greater(t, wait, 50*time.Second)
	}
	if mode == "stalled" {
		router.dispatch(block("queued"))
	}
	cancel()
	select {
	case err := <-stopped:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker did not stop")
	}
	wantCalls := int32(1)
	if mode == "recovery" {
		wantCalls = 2
	}
	require.Equal(t, wantCalls, calls.Load())
}

func TestCloudBundleRejectsMissingAndOversizedSecrets(t *testing.T) {
	w := new(cloudWorker)
	w.bundle.Store(&cloudConfiguration{
		Customers:   map[string]json.RawMessage{"other.json": json.RawMessage("{}")},
		Credentials: map[string]json.RawMessage{"hook.json": json.RawMessage("{}")},
	})
	for _, name := range []string{"other.json", "absent.json", "hook.json", "../hook.json"} {
		if _, err := w.read(name, true, 1); err == nil {
			t.Errorf("accepted invalid credential %q", name)
		}
	}
}

func TestCloudRegistrationDenied(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	err := RunCloud(ctx, CloudOptions{APIOrigin: server.URL, EnrollmentToken: "test-enrollment-token-is-long-enough"},
		Options{}, func(context.Context, *Router) (func() error, error) {
			t.Fatal("unexpected worker start")
			return nil, nil
		})
	if !errors.Is(err, cloudStatusError(http.StatusUnauthorized)) {
		t.Fatalf("expected registration denial, got %v", err)
	}
	for _, status := range []cloudStatusError{http.StatusConflict, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		if !status.retryable() {
			t.Errorf("%v should be retried", status)
		}
	}
}

func TestCloudSupersededAtCutover(t *testing.T) {
	r, err := New(Options{LogDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	r.cloud = &cloudWorker{ctx: t.Context(), until: time.Now().Add(time.Minute)}
	r.cloud.bundle.Store(&cloudConfiguration{Manifest: Manifest{Generation: 1}})
	if err := r.StartContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := r.Stop(); err != nil {
			t.Error(err)
		}
	}()
	customer, err := json.Marshal(localCustomer("alice"))
	if err != nil {
		t.Fatal(err)
	}
	r.cloud.bundle.Store(&cloudConfiguration{
		Manifest:  Manifest{Generation: 2, Customers: []CustomerRef{{ID: "alice", Revision: 1, File: "alice.json"}}},
		Customers: map[string]json.RawMessage{"alice.json": customer},
	})
	r.beforeSwitch = func() { r.cloud.desired.Store(3) }
	if _, err := r.ReloadAll(t.Context(), 2); !errors.Is(err, errCloudSuperseded) {
		t.Fatalf("superseded assignment was not discarded: %v", err)
	}
	if status := r.Status(); status.AppliedGeneration != 1 || len(status.Customers) != 0 {
		t.Fatal("stale assignment became active")
	}
}

func TestCloudExpiryIsTerminal(t *testing.T) {
	w := &cloudWorker{ctx: t.Context(), until: time.Now().Add(-time.Second)}
	if w.canDeliver() {
		t.Fatal("expired worker can deliver")
	}
	if err := w.renew(time.Now().Add(time.Minute)); !errors.Is(err, errCloudLeaseEnded) || w.canDeliver() {
		t.Fatal("late heartbeat reopened an expired lease")
	}
}

func TestCloudQuotaWaitStopsWithLease(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	r := &Router{cloud: &cloudWorker{ctx: ctx, until: time.Now().Add(time.Minute)}}
	transport := r.transport(&limitGroup{next: time.Now().Add(time.Minute)})
	done := make(chan error, 1)
	go func() { done <- transport.wait(t.Context()) }()
	awaitDiagnosticSignal(t, transport.changed, "quota wait")
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("quota wait: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("quota wait survived lease cancellation")
	}
}

func TestCloudBlockedDiagnosticsDoNotDelayShutdown(t *testing.T) {
	sink := newHeldDiagnosticSink(&diagnosticCapture{changed: make(chan struct{}, 1)})
	defer sink.free()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunCloud(ctx, CloudOptions{APIOrigin: server.URL, EnrollmentToken: "test-enrollment-token-is-long-enough"},
			Options{Logger: slog.New(slog.NewTextHandler(sink, nil))}, func(context.Context, *Router) (func() error, error) { return nil, nil })
	}()
	awaitDiagnosticSignal(t, sink.entered, "blocked registration diagnostic")
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker shutdown blocked on diagnostics")
	}
}

func TestCloudResponseLimitsAndConflicts(t *testing.T) {
	body := `{"manifest":{"generation":1}}` + strings.Repeat(" ", 8<<20)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/configuration") {
			_, _ = w.Write([]byte(body))
			return
		}
		w.WriteHeader(http.StatusConflict)
	}))
	defer server.Close()
	client := cloudClient{origin: server.URL, client: server.Client(), bundleLimit: int64(len(body))}
	for _, delta := range []int64{0, 1} {
		client.bundleLimit = int64(len(body)) - delta
		err := client.request(t.Context(), http.MethodGet, "id/configuration", "token", nil, &cloudConfiguration{})
		if (err == nil) != (delta == 0) {
			t.Fatalf("bundle size boundary %d: %v", delta, err)
		}
	}
	for _, path := range []string{"id/applied", "id/heartbeat"} {
		err := client.request(t.Context(), http.MethodPost, path, "token", nil, nil)
		if err == nil || errors.Is(err, errCloudLeaseEnded) != (path == "id/heartbeat") {
			t.Errorf("unexpected conflict handling on %s: %v", path, err)
		}
	}
}

func TestCloudLocalTestLimitsOnWire(t *testing.T) {
	for _, tc := range []struct {
		body   string
		legacy bool
		left   uint8
	}{
		{`{"network":"preview"}`, true, 0},
		{`{"network":"preview","local_tests":null}`, false, 0},
		{`{"network":"preview","local_tests":{}}`, false, 0},
		{`{"network":"preview","local_tests":{"alice":{"blocks":2}}}`, false, 2},
	} {
		var cfg cloudConfiguration
		require.NoError(t, decodeCloudAssignment([]byte(tc.body), &cfg, "preview"))
		require.Equal(t, tc.legacy, cfg.LocalTests == nil, tc.body)
		require.Equal(t, tc.left, cfg.LocalTests["alice"]["blocks"], tc.body)
	}
}
