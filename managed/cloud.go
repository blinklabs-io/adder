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
	"sync/atomic"
	"time"
)

const (
	cloudHeartbeat      = 5 * time.Second
	cloudHeartbeatRetry = time.Second
	cloudMaxResponse    = 8 << 20
)

var (
	cloudWorkerID      = regexp.MustCompile(`^[a-f0-9]{32}$`)
	errCloudLeaseEnded = errors.New("cloud worker lease ended")
)

// CloudOptions defines the API enrollment endpoint independently of output policy.
type CloudOptions struct {
	APIOrigin       string
	EnrollmentToken string
}

type cloudLeaseResponse struct {
	ID         string `json:"id"`
	Token      string `json:"token"`
	Generation uint64 `json:"generation"`
	LeaseMS    int64  `json:"lease_ms"`
}

type cloudConfiguration struct {
	Manifest    Manifest                   `json:"manifest"`
	Customers   map[string]json.RawMessage `json:"customers"`
	Credentials map[string]json.RawMessage `json:"credentials"`
}
type cloudClient struct {
	origin string
	client *http.Client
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
	return cloudClient{origin: u.String(), client: &http.Client{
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
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	// A configuration conflict on acknowledgement can also mean the generation advanced.
	if res.StatusCode == http.StatusConflict && (strings.HasSuffix(path, "/heartbeat") || strings.HasSuffix(path, "/configuration")) {
		return errCloudLeaseEnded
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("worker control request returned HTTP %d", res.StatusCode)
	}
	if response == nil {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, cloudMaxResponse+1))
	if err != nil || len(data) > cloudMaxResponse {
		return errors.New("invalid worker response size")
	}
	return decode(data, response)
}

// A bundle is immutable while the router validates and switches generations.
// The worker never falls back to local files for missing credentials.
type cloudWorker struct {
	bundle     atomic.Pointer[cloudConfiguration]
	canDeliver func() bool
}

func (w *cloudWorker) read(name string, secret bool, limit int64) ([]byte, error) {
	cfg := w.bundle.Load()
	if cfg == nil || !basename.MatchString(name) {
		return nil, errors.New("invalid worker configuration reference")
	}
	var data []byte
	switch {
	case secret:
		data = cfg.Credentials[name]
	case name == "manifest.json":
		var err error
		data, err = json.Marshal(cfg.Manifest)
		if err != nil {
			return nil, err
		}
	default:
		data = cfg.Customers[name]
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

func (c cloudClient) maintainLease(ctx context.Context, path, token string, deadline *atomic.Pointer[time.Time],
	logger *slog.Logger, observe func(uint64),
) error {
	delay := cloudHeartbeat
	timer := time.NewTimer(min(delay, time.Until(*deadline.Load())))
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case <-timer.C:
		}
		until := *deadline.Load()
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
			logger.Warn("Adder Cloud heartbeat failed", "error", err)
			delay = cloudHeartbeatRetry
		} else {
			nextDeadline, err := cloudLeaseDeadline(attempt, next.LeaseMS)
			if err != nil {
				return err
			}
			deadline.Store(&nextDeadline)
			until = nextDeadline
			observe(next.Generation)
			delay = cloudHeartbeat - time.Since(attempt)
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
	if options.LogDir == "" {
		dir, err := os.MkdirTemp("", "adder-worker-logs-")
		if err != nil {
			return err
		}
		defer os.RemoveAll(dir)
		options.LogDir = dir
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	var deadline atomic.Pointer[time.Time]
	worker := &cloudWorker{}
	worker.canDeliver = func() bool {
		until := deadline.Load()
		return ctx.Err() == nil && until != nil && time.Now().Before(*until)
	}
	router, err := New(options)
	if err != nil {
		return err
	}
	router.cloud = worker
	var registration cloudLeaseResponse
	var attempt time.Time
	for {
		registration = cloudLeaseResponse{}
		attempt = time.Now()
		err = client.request(ctx, http.MethodPost, "register", opt.EnrollmentToken, nil, &registration)
		if err == nil {
			break
		}
		router.options.Logger.Warn("Adder Cloud registration pending", "error", err)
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
	deadline.Store(&initialDeadline)
	var desired atomic.Uint64
	// A wakeup represents the latest desired generation, even if several arrived during apply.
	refresh := make(chan struct{}, 1)
	observe := func(generation uint64) {
		if generation > desired.Load() {
			desired.Store(generation)
		}
		select {
		case refresh <- struct{}{}:
		default:
		}
	}
	observe(registration.Generation)
	path := registration.ID + "/"
	heartbeatDone := make(chan struct{})
	go func() {
		defer close(heartbeatDone)
		cancel(client.maintainLease(ctx, path+"heartbeat", registration.Token, &deadline, router.options.Logger, observe))
	}()
	router.options.Logger.Info("Adder Cloud worker registered", "worker_id", registration.ID)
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
			if cfg.Manifest.Generation < desired.Load() {
				return errors.New("stale worker bundle")
			}
			worker.bundle.Store(&cfg)
			defer worker.bundle.Store(nil)
			var applyErr error
			if applied == 0 {
				shutdown, applyErr = start(ctx, router)
			} else {
				_, applyErr = router.ReloadAll(ctx, cfg.Manifest.Generation)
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
			router.options.Logger.Info("Adder Cloud configuration applied", "worker_id", registration.ID, "generation", applied)
		}
		return nil
	}
	defer func() {
		cancel(nil)
		<-heartbeatDone
		deadline.Store(nil)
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
			if err := apply(desired.Load()); err != nil {
				if errors.Is(err, errCloudLeaseEnded) {
					cancel(err)
					continue
				}
				router.options.Logger.Warn("Adder Cloud configuration pending", "error", err)
			}
		}
	}
}
