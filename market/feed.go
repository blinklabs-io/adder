// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package market

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/gorilla/websocket"
)

const (
	reconcile    = 15 * time.Second
	feedGap      = 3 * reconcile
	refreshDelay = 200 * time.Millisecond
)

// Feed shares Shai observations across a single worker's customers.
type Feed struct {
	httpURL, wsURL string
	client         *http.Client
}

// NewFeed validates the operator's Shai HTTP or HTTPS origin.
func NewFeed(origin string) (*Feed, error) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.ForceQuery || parsed.RawQuery != "" || parsed.Fragment != "" || (parsed.Path != "" && parsed.Path != "/") {
		return nil, errors.New("the Shai origin must be an HTTP or HTTPS origin")
	}
	if parsed.Scheme != "https" && (parsed.Scheme != "http" || !net.ParseIP(parsed.Hostname()).IsLoopback()) {
		return nil, errors.New("the Shai origin requires HTTPS or literal loopback HTTP")
	}
	base := parsed.Scheme + "://" + parsed.Host
	socket := "ws" + strings.TrimPrefix(base, "http")
	return &Feed{httpURL: base, wsURL: socket + "/ws/prices", client: &http.Client{
		Timeout:       3 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

// Run holds at most one connection and resets crossing baselines after loss.
func (f *Feed) Run(ctx context.Context, log *slog.Logger, emit func(event.Event)) {
	for ctx.Err() == nil {
		err := f.connected(ctx, emit)
		if ctx.Err() != nil {
			return
		}
		log.Warn("Shai feed unavailable; retrying", "error", err)
		timer := time.NewTimer(2 * time.Second)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

type observation struct {
	eventType string
	payload   event.MarketAlert
	version   string
	slot      uint64
}

func (f *Feed) connected(ctx context.Context, emit func(event.Event)) error {
	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = 4 * time.Second
	conn, response, err := dialer.DialContext(ctx, f.wsURL, nil)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return err
	}
	updates := make(chan struct{}, 1)
	stopped := make(chan struct{})
	done := make(chan struct{})
	defer func() { close(done); _ = conn.Close(); <-stopped }()
	go func() {
		defer close(stopped)
		conn.SetReadLimit(64 << 10)
		_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
		ping := conn.PingHandler()
		conn.SetPingHandler(func(msg string) error {
			_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
			return ping(msg)
		})
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
			_ = conn.SetReadDeadline(time.Now().Add(75 * time.Second))
			select {
			case <-done:
				return
			case updates <- struct{}{}:
			default:
			}
		}
	}()

	previous := map[string]observation{}
	var refreshed time.Time
	refresh := func() {
		current := f.snapshot(ctx)
		select {
		case <-stopped:
			return
		default:
		}
		now := time.Now()
		for k, value := range current {
			old, exists := previous[k]
			if !exists || now.Sub(refreshed) > feedGap || value.slot < old.slot ||
				value.payload.ObservedAt.Before(old.payload.ObservedAt) || value.version == old.version {
				continue
			}
			value.payload.PreviousMicros = old.payload.ValueMicros
			value.payload.Previous = old.payload.Value
			if value.payload.PreviousMicros != value.payload.ValueMicros {
				emit(event.New(value.eventType, now.UTC(), nil, value.payload))
			}
		}
		previous, refreshed = current, now
	}
	refresh()
	tick := time.NewTicker(reconcile)
	defer tick.Stop()
	timer := time.NewTimer(refreshDelay)
	timer.Stop()
	defer timer.Stop()
	var pending <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-stopped:
			return errors.New("price stream disconnected")
		case <-updates:
			if pending == nil {
				timer.Reset(refreshDelay)
				pending = timer.C
			}
		case <-pending:
			pending = nil
			refresh()
		case <-tick.C:
			if pending == nil {
				refresh()
			}
		}
	}
}

func (f *Feed) get(ctx context.Context, path string, dst any) bool {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.httpURL+path, nil)
	if err != nil {
		return false
	}
	response, err := f.client.Do(req)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false
	}
	const limit = 8 << 20
	data, err := io.ReadAll(io.LimitReader(response.Body, limit+1))
	return err == nil && len(data) <= limit && json.Unmarshal(data, dst) == nil
}
