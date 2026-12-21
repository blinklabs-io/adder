// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	ouroboros "github.com/blinklabs-io/gouroboros"
)

const (
	cloudHeartbeat          = 5 * time.Second
	cloudHeartbeatRetry     = time.Second
	cloudMaxControlResponse = 64 << 10
)

var (
	cloudWorkerID      = regexp.MustCompile(`^[a-f0-9]{32}$`)
	errCloudLeaseEnded = errors.New("cloud worker lease ended")
	errCloudSuperseded = errors.New("cloud assignment superseded")
)

// CloudOptions defines the API enrollment endpoint independently of output policy.
type CloudOptions struct {
	APIOrigin       string
	EnrollmentToken string
	// Network and NetworkMagic come from the same resolved options as ChainSync.
	Network      string
	NetworkMagic uint
}

type cloudRegistration struct {
	Network string `json:"network"`
	Magic   uint32 `json:"network_magic"`
}

func (opt CloudOptions) registration() (*cloudRegistration, error) {
	// Keep the original enrollment protocol for embedded clients without a network.
	if opt.Network == "" && opt.NetworkMagic == 0 {
		return nil, nil
	}
	n, ok := ouroboros.NetworkByName(opt.Network)
	if !ok || opt.NetworkMagic != 0 && opt.NetworkMagic != uint(n.NetworkMagic) {
		return nil, errors.New("cloud worker network and magic must agree")
	}
	return &cloudRegistration{Network: opt.Network, Magic: n.NetworkMagic}, nil
}

type cloudLeaseResponse struct {
	LocalMatches bool   `json:"-"`
	Network      string `json:"network,omitempty"`
	ID           string `json:"id"`
	Token        string `json:"token"`
	Generation   uint64 `json:"generation"`
	LeaseMS      int64  `json:"lease_ms"`
}

type localTestLimits map[string]map[string]uint8

// Only an omitted field permits legacy reporting. A null map from a
// server with no active tests must not enable every filter.
func (l *localTestLimits) UnmarshalJSON(data []byte) error {
	var limits map[string]map[string]uint8
	if err := json.Unmarshal(data, &limits); err != nil {
		return err
	}
	if limits == nil {
		limits = make(localTestLimits)
	}
	*l = limits
	return nil
}

type cloudConfiguration struct {
	LocalTests  localTestLimits            `json:"local_tests,omitzero"`
	Network     string                     `json:"network,omitempty"`
	Manifest    Manifest                   `json:"manifest"`
	Customers   map[string]json.RawMessage `json:"customers"`
	Credentials map[string]json.RawMessage `json:"credentials"`
}

type cloudStatusError int

func (s cloudStatusError) Error() string {
	return fmt.Sprintf("worker control request returned HTTP %d", s)
}

func (s cloudStatusError) retryable() bool {
	return s >= 500 || s == http.StatusRequestTimeout || s == http.StatusConflict ||
		s == http.StatusTooEarly || s == http.StatusTooManyRequests
}

type cloudClient struct {
	shai        bool
	bundleLimit int64
	origin      string
	network     string
	client      *http.Client
}

func newCloudClient(opt CloudOptions) (cloudClient, error) {
	u, err := url.Parse(opt.APIOrigin)
	if err != nil || u.Hostname() == "" || u.User != nil || u.Path != "" || u.ForceQuery || u.RawQuery != "" || u.Fragment != "" {
		return cloudClient{}, errors.New("invalid Adder Cloud API origin")
	}
	local := net.ParseIP(u.Hostname()).IsLoopback()
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return cloudClient{}, errors.New("cloud API requires HTTPS")
	}
	if len(opt.EnrollmentToken) < 32 || strings.ContainsAny(opt.EnrollmentToken, " \t\n\r") {
		return cloudClient{}, errors.New("invalid cloud enrollment token")
	}
	return cloudClient{origin: u.String(), network: opt.Network, client: &http.Client{
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (c cloudClient) request(ctx context.Context, method, path, token string, body, response any) error {
	var payload io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		payload = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.origin+"/worker/v1/"+path, payload)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	if path == "register" {
		req.Header.Set("X-Adder-Local-Tests", "1")
		if c.shai {
			req.Header.Set("X-Adder-Shai", "1")
		}
	}
	if strings.HasSuffix(path, "/configuration") {
		req.Header.Set("X-Adder-Filter-Names", "1")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	// A 409 on /applied can mean the generation advanced. Only heartbeat and configuration conflicts fence the worker.
	if res.StatusCode == http.StatusConflict && (strings.HasSuffix(path, "/heartbeat") || strings.HasSuffix(path, "/configuration")) {
		return errCloudLeaseEnded
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return cloudStatusError(res.StatusCode)
	}
	if response == nil {
		return nil
	}
	limit := int64(cloudMaxControlResponse)
	if _, ok := response.(*cloudConfiguration); ok {
		limit = c.bundleLimit
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil || int64(len(data)) > limit {
		return errors.New("invalid worker response size")
	}
	if registration, ok := response.(*cloudLeaseResponse); ok && path == "register" {
		registration.LocalMatches = res.Header.Get("X-Adder-Local-Matches") == "1"
	}
	if path == "register" || strings.HasSuffix(path, "/configuration") {
		return decodeCloudAssignment(data, response, c.network)
	}
	return decode(data, response)
}

// Check the confirmation independently: a schema error elsewhere in the same
// response must not hide a network mismatch and keep previous routes active.
func decodeCloudAssignment(data []byte, response any, expected string) error {
	var header struct {
		Network string `json:"network"`
	}
	err := json.Unmarshal(data, &header)
	if err != nil && !json.Valid(data) {
		return errors.New("invalid configuration JSON")
	}
	if err != nil || header.Network != expected {
		return fmt.Errorf("%w: API did not confirm the worker network", errCloudLeaseEnded)
	}
	return decode(data, response)
}

// A bundle is immutable while the router validates and switches generations.
// The worker never falls back to local files for missing credentials.
type cloudWorker struct {
	local   *localMatches
	bundle  atomic.Pointer[cloudConfiguration]
	ctx     context.Context
	desired atomic.Uint64
	leaseMu sync.Mutex
	until   time.Time
}

func (w *cloudWorker) canDeliver() bool {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	if w.ctx.Err() != nil || !time.Now().Before(w.until) {
		w.until = time.Time{}
		return false
	}
	return true
}

func (w *cloudWorker) renew(until time.Time) error {
	w.leaseMu.Lock()
	defer w.leaseMu.Unlock()
	now := time.Now()
	if w.ctx.Err() != nil || !now.Before(w.until) || !now.Before(until) {
		w.until = time.Time{}
		return errCloudLeaseEnded
	}
	w.until = until
	return nil
}

func (w *cloudWorker) manifest(limit int64) ([]byte, error) {
	cfg := w.bundle.Load()
	if cfg == nil {
		return nil, errors.New("missing worker configuration")
	}
	data, err := json.Marshal(cfg.Manifest)
	if err != nil || int64(len(data)) > limit {
		return nil, errors.New("invalid or oversized worker manifest")
	}
	return data, nil
}

func (w *cloudWorker) read(name string, secret bool, limit int64) ([]byte, error) {
	cfg := w.bundle.Load()
	if cfg == nil || !basename.MatchString(name) {
		return nil, errors.New("invalid worker configuration reference")
	}
	data := cfg.Customers[name]
	if secret {
		data = cfg.Credentials[name]
	}
	if len(data) == 0 || int64(len(data)) > limit {
		return nil, errors.New("missing or oversized worker configuration")
	}
	return data, nil
}

func cloudLeaseDeadline(from time.Time, leaseMS int64) (time.Time, error) {
	if leaseMS <= 0 || leaseMS > 20000 {
		return time.Time{}, errors.New("invalid worker lease duration")
	}
	// Measuring from before the request makes expiry conservative without clock synchronization.
	until := from.Add(time.Duration(leaseMS) * time.Millisecond)
	if !time.Now().Before(until) {
		return time.Time{}, errCloudLeaseEnded
	}
	return until, nil
}

func heartbeatDelay(delay time.Duration, until time.Time) time.Duration {
	return min(delay, time.Until(until)/2)
}

func (c cloudClient) maintainLease(ctx context.Context, path, token string, until time.Time,
	router *Router, observe func(uint64),
) error {
	delay := cloudHeartbeat
	retrying := false
	timer := time.NewTimer(heartbeatDelay(delay, until))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-timer.C:
		}
		attempt := time.Now()
		if !attempt.Before(until) {
			return errCloudLeaseEnded
		}
		var next cloudLeaseResponse
		requestCtx, done := context.WithDeadline(ctx, until)
		err := c.request(requestCtx, http.MethodPost, path, token, nil, &next)
		done()
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}
		// A late response must never reopen the delivery gate for an expired incarnation.
		if errors.Is(err, errCloudLeaseEnded) || !time.Now().Before(until) {
			return errCloudLeaseEnded
		}
		if err != nil {
			router.diagnostic(slog.LevelWarn, "Adder Cloud heartbeat failed", slog.String("error", err.Error()))
			// Leave room for one retry on short leases. Bound subsequent retries.
			delay = heartbeatDelay(cloudHeartbeatRetry, until)
			if retrying {
				delay = max(10*time.Millisecond, delay)
			}
			retrying = true
		} else {
			retrying = false
			nextDeadline, err := cloudLeaseDeadline(attempt, next.LeaseMS)
			if err != nil {
				return err
			}
			if err := router.cloud.renew(nextDeadline); err != nil {
				return err
			}
			until = nextDeadline
			observe(next.Generation)
			delay = heartbeatDelay(cloudHeartbeat-time.Since(attempt), until)
		}
		timer.Reset(min(delay, time.Until(until)))
	}
}

// RunCloud manages one process incarnation and reconciles assignments until shutdown or lease loss.
// start must start routing and return its shutdown callback; it receives the initialized router.
func RunCloud(ctx context.Context, opt CloudOptions, options Options, start func(context.Context, *Router) (func() error, error)) (err error) {
	client, err := newCloudClient(opt)
	if err != nil {
		return err
	}
	if options.ConfigDir != "" || options.CredentialsDir != "" || start == nil {
		return errors.New("invalid cloud worker startup options")
	}
	explicitLog := options.LogDir != ""
	if !explicitLog {
		dir, err := os.MkdirTemp("", "adder-worker-logs-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		options.LogDir = dir
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	worker := &cloudWorker{ctx: ctx}
	router, err := New(options)
	if err != nil {
		return err
	}
	router.cloud = worker
	client.shai = router.feed != nil
	// Mirror the loader's eightfold reservation for decoded data plus one manifest.
	client.bundleLimit = router.options.MaxRetainedSize/8 + router.options.MaxFileSize
	// Registration and renewals must remain responsive even when the log sink blocks.
	if err := router.startDiagnostics(ctx); err != nil {
		return err
	}
	defer func() {
		cancel(nil)
		router.stopDiagnostics(ctx)
	}()
	enrollment, err := opt.registration()
	if err != nil {
		return err
	}
	var body any
	if enrollment != nil {
		body = enrollment
	}
	var registration cloudLeaseResponse
	var attempt time.Time
	for {
		registration = cloudLeaseResponse{}
		attempt = time.Now()
		err = client.request(ctx, http.MethodPost, "register", opt.EnrollmentToken, body, &registration)
		if err == nil {
			break
		}
		var status cloudStatusError
		if errors.Is(err, errCloudLeaseEnded) || (errors.As(err, &status) && !status.retryable()) {
			return err
		}
		router.diagnostic(slog.LevelWarn, "Adder Cloud registration pending", slog.String("error", err.Error()))
		retry := time.NewTimer(cloudHeartbeat)
		select {
		case <-ctx.Done():
			retry.Stop()
			return nil
		case <-retry.C:
		}
	}
	if !cloudWorkerID.MatchString(registration.ID) || registration.Token == "" || registration.Generation == 0 {
		return errors.New("invalid worker registration")
	}
	initialDeadline, err := cloudLeaseDeadline(attempt, registration.LeaseMS)
	if err != nil {
		return err
	}
	worker.until = initialDeadline
	// A wakeup represents the latest desired generation, even if several arrived during apply.
	refresh := make(chan struct{}, 1)
	observe := func(generation uint64) {
		router.mu.Lock()
		if generation > worker.desired.Load() {
			worker.desired.Store(generation)
		}
		router.mu.Unlock()
		select {
		case refresh <- struct{}{}:
		default:
		}
	}
	observe(registration.Generation)
	path := registration.ID + "/"
	if registration.LocalMatches {
		worker.local = &localMatches{explicitLog: explicitLog}
		localDone := make(chan struct{})
		go func() {
			defer close(localDone)
			worker.local.publish(ctx, router, client, path+"matches", registration.Token)
		}()
		defer func() { cancel(nil); <-localDone }()
	}
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		cancel(client.maintainLease(ctx, path+"heartbeat", registration.Token, initialDeadline, router, observe))
	}()
	router.diagnostic(slog.LevelInfo, "Adder Cloud worker registered", slog.String("network", opt.Network), slog.String("worker_id", registration.ID))
	var applied, acknowledged uint64
	var shutdown func() error
	apply := func(target uint64) error {
		if applied < target {
			var cfg cloudConfiguration
			if err := client.request(ctx, http.MethodGet, path+"configuration", registration.Token, nil, &cfg); err != nil {
				return err
			}
			if !worker.canDeliver() {
				return errCloudLeaseEnded
			}
			if cfg.Manifest.Generation < worker.desired.Load() {
				return errCloudSuperseded
			}
			worker.bundle.Store(&cfg)
			defer worker.bundle.Store(nil)
			var applyErr error
			if applied == 0 {
				shutdown, applyErr = start(ctx, router)
			} else {
				_, applyErr = router.ReloadAll(ctx, cfg.Manifest.Generation)
			}
			if errors.Is(applyErr, errCloudSuperseded) || errors.Is(applyErr, errCloudLeaseEnded) {
				return applyErr
			}
			if applyErr != nil {
				_ = client.request(ctx, http.MethodPost, path+"applied", registration.Token,
					map[string]any{"generation": cfg.Manifest.Generation, "rejected": true}, nil)
				return applyErr
			}
			applied = cfg.Manifest.Generation
		}
		if acknowledged != applied {
			if err := client.request(ctx, http.MethodPost, path+"applied", registration.Token, map[string]uint64{"generation": applied}, nil); err != nil {
				return err
			}
			acknowledged = applied
			router.diagnostic(slog.LevelInfo, "Adder Cloud configuration applied", slog.String("worker_id", registration.ID), slog.Uint64("generation", applied))
		}
		return nil
	}
	defer func() {
		cancel(nil)
		<-heartbeatDone
		if shutdown != nil {
			err = errors.Join(err, shutdown())
		}
	}()
	for {
		select {
		case <-ctx.Done():
			if cause := context.Cause(ctx); !errors.Is(cause, context.Canceled) {
				return cause
			}
			return nil
		case <-refresh:
			if ctx.Err() != nil {
				continue
			}
			if err := apply(worker.desired.Load()); err != nil {
				if errors.Is(err, errCloudLeaseEnded) {
					cancel(err)
					continue
				}
				router.diagnostic(slog.LevelWarn, "Adder Cloud configuration pending", slog.String("error", err.Error()))
			}
		}
	}
}
