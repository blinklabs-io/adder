// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package market

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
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
	usd            atomic.Pointer[usdSnapshot]
}

type usdSnapshot struct {
	quote     event.ADAUSDQuote
	refreshed time.Time
}

func (f *Feed) cacheUSD(alert event.MarketAlert, now time.Time) {
	if alert.Pair != "ADA/USD" || alert.ValueMicros <= 0 {
		f.usd.Store(nil)
		return
	}
	f.usd.Store(&usdSnapshot{
		quote:     event.ADAUSDQuote{Micros: alert.ValueMicros, ObservedAt: alert.ObservedAt},
		refreshed: now,
	})
}

// TransactionUSD reads the qualified quote from the shared feed without I/O.
// Skip historical replay and stale observations even if the socket is healthy.
func (f *Feed) TransactionUSD(tx event.TransactionContext, now time.Time) *event.ADAUSDQuote {
	const maxAge = 5 * time.Minute
	snapshot := f.usd.Load()
	if snapshot == nil || tx.NetworkMagic != 764824073 || now.Sub(snapshot.refreshed) > feedGap {
		return nil
	}
	block := mainnetSlotTime(tx.SlotNumber)
	for _, at := range []time.Time{block, snapshot.quote.ObservedAt} {
		if age := now.Sub(at); age < -5*time.Second || age > maxAge {
			return nil
		}
	}
	quote := snapshot.quote
	return &quote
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

// Run uses one socket for low-latency updates. The HTTP poll and baselines
// survive reconnects as long as each pair still has fresh observations.
func (f *Feed) Run(ctx context.Context, onDisconnect func(), emit func(event.Event)) {
	updates := make(chan struct{}, 1)
	disconnected := make(chan struct{}, 1)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		for ctx.Err() == nil {
			f.watch(ctx, updates)
			if ctx.Err() != nil {
				return
			}
			select {
			case disconnected <- struct{}{}:
			default:
			}
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}()
	defer func() { <-stopped; f.usd.Store(nil) }()
	history := make(observations)
	refresh := func() {
		current := f.snapshot(ctx)
		if ctx.Err() != nil {
			return
		}
		now := time.Now()
		history.update(current, now, emit)
		f.cacheUSD(current["ADA/USD"].payload, now)
	}
	tick := time.NewTicker(reconcile)
	defer tick.Stop()
	refresh()
	var pending <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-disconnected:
			onDisconnect()
		case <-updates:
			if pending == nil {
				pending = time.After(refreshDelay)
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

type observation struct {
	refreshed         time.Time
	eventType         string
	payload           event.MarketAlert
	version           string
	buySlot, sellSlot uint64
}

type observations map[string]observation

func (h observations) update(current map[string]observation, now time.Time, emit func(event.Event)) {
	// A partial response must neither clear nor refresh another pair's baseline.
	for key, old := range h {
		if now.Sub(old.refreshed) > feedGap {
			delete(h, key)
		}
	}
	for key, value := range current {
		old, exists := h[key]
		if exists && (value.buySlot < old.buySlot || value.sellSlot < old.sellSlot || value.payload.ObservedAt.Before(old.payload.ObservedAt)) {
			delete(current, key)
			continue
		}
		value.refreshed = now
		h[key] = value
		if !exists || value.version == old.version || value.payload.ValueMicros == old.payload.ValueMicros {
			continue
		}
		value.payload.PreviousMicros = old.payload.ValueMicros
		value.payload.Previous = old.payload.Value
		emit(event.New(value.eventType, now.UTC(), nil, value.payload))
	}
}

func (f *Feed) watch(ctx context.Context, updates chan<- struct{}) {
	dialer := *websocket.DefaultDialer
	dialer.HandshakeTimeout = 4 * time.Second
	conn, response, err := dialer.DialContext(ctx, f.wsURL, nil)
	if err != nil {
		if response != nil && response.Body != nil {
			_ = response.Body.Close()
		}
		return
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	conn.SetReadLimit(64 << 10)
	renew := func() { _ = conn.SetReadDeadline(time.Now().Add(75 * time.Second)) }
	ping := conn.PingHandler()
	conn.SetPingHandler(func(msg string) error { renew(); return ping(msg) })
	for ctx.Err() == nil {
		renew()
		if _, _, err := conn.ReadMessage(); err != nil {
			return
		}
		select {
		case updates <- struct{}{}:
		default:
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
