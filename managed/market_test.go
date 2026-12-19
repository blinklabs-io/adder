// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/market"
	"github.com/gorilla/websocket"

	"github.com/stretchr/testify/require"
)

func TestMarketAssignmentWireFormat(t *testing.T) {
	for _, raw := range []string{
		`{"id":"price","event_type":"price.threshold_crossed","market":{"pair":"ADA/USD","threshold":"0.45","direction":"above"},"destination":"all"}`,
		`{"id":"spread","event_type":"price.spread_crossed","market":{"pair":"NIGHT/ADA","threshold":"0.5","direction":"above","input_ada":1000},"destination":"all"}`,
	} {
		var rule Rule
		require.NoError(t, decode([]byte(raw), &rule))
		require.True(t, supports("webhook", rule.EventType))
	}
}

func TestMarketRulesRequireEnabledMainnetFeed(t *testing.T) {
	b := newAcceptanceBundle(t)
	r, err := New(b.options)
	require.NoError(t, err)
	price := Rule{ID: "alert", EventType: event.TypePriceThreshold, Market: &market.Rule{Pair: "ADA/USD", Direction: "above", Threshold: "0.45"}}
	_, err = r.compileRule(price)
	require.Error(t, err)
	b.options.ShaiOrigin = "http://127.0.0.1"
	for _, network := range []string{"preview", "preprod"} {
		err = RunCloud(t.Context(), CloudOptions{Network: network}, b.options, nil)
		require.ErrorContains(t, err, "mainnet")
	}
	r, err = New(b.options)
	require.NoError(t, err)
	_, err = r.compileRule(price)
	require.NoError(t, err)
	price.Criteria.Addresses = []string{"invalid"}
	_, err = r.compileRule(price)
	require.Error(t, err)
	price.Criteria.Addresses = nil
	price.EventType = event.TypeBlock
	_, err = r.compileRule(price)
	require.Error(t, err)
}

func TestSharedMarketFeed(t *testing.T) {
	b := newAcceptanceBundle(t)
	var connections, prices atomic.Int32
	baseline := make(chan struct{}, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	feed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/ws/prices":
			var up websocket.Upgrader
			conn, err := up.Upgrade(w, req, nil)
			if err != nil {
				t.Error(err)
				return
			}
			defer conn.Close()
			connections.Add(1)
			select {
			case <-baseline:
				if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"pool.update"}`)); err != nil {
					t.Error(err)
					return
				}
			case <-ctx.Done():
				return
			}
			_, _, _ = conn.ReadMessage()
		case "/api/v1/prices/ada-usd":
			cents := 44
			if prices.Add(1) > 1 {
				cents = 46
			}
			_, _ = fmt.Fprintf(w, `{"priceNumerator":"%d","priceDenominator":"100","validation":"qualified","observedAt":"%s"}`, cents, time.Now().UTC().Format(time.RFC3339Nano))
		case "/api/v1/pools":
			_, _ = io.WriteString(w, `{"pools":[]}`)
			select {
			case baseline <- struct{}{}:
			default:
			}
		default:
			http.NotFound(w, req)
		}
	}))
	t.Cleanup(feed.Close)
	b.options.ShaiOrigin = feed.URL
	type receipt struct {
		path string
		body []byte
	}
	posts := make(chan receipt, 8)
	var customers []Customer
	for _, id := range []string{"alice", "bob"} {
		c := localCustomer(id)
		c.Filters = []Rule{{ID: id, EventType: event.TypePriceThreshold, Market: &market.Rule{Pair: "ADA/USD", Threshold: "0.45", Direction: "above"}, Destination: "all"}}
		c.Destinations = nil
		formats := []string{"adder", "slack", "discord"}
		if id == "bob" {
			formats = formats[:1]
		}
		for _, format := range formats {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Error(err)
					return
				}
				select {
				case posts <- receipt{req.URL.Path, raw}:
				default:
					t.Error("excess deliveries")
				}
				_, _ = io.WriteString(w, "ok")
			}))
			t.Cleanup(server.Close)
			d := b.webhook(t, id, format, server.URL+"/"+id+"/"+format, 1)
			d.Options["format"] = format
			d.IntervalMS = 2000
			c.Destinations = append(c.Destinations, d)
		}
		customers = append(customers, c)
	}
	b.publish(t, 1, customers...)
	b.start(t, nil)
	seen := map[string]bool{}
	timeout := time.After(6 * time.Second)
	for len(seen) < 4 {
		select {
		case <-timeout:
			t.Fatalf("missing market deliveries, received %v", seen)
		case post := <-posts:
			require.False(t, seen[post.path])
			seen[post.path] = true
			require.True(t, json.Valid(post.body))
			switch post.path {
			case "/alice/adder", "/bob/adder":
				var body struct {
					Type    string
					Payload event.MarketAlert
				}
				require.NoError(t, json.Unmarshal(post.body, &body))
				require.Equal(t, event.TypePriceThreshold, body.Type)
				require.Equal(t, "0.44", body.Payload.Previous)
				require.Equal(t, "0.46", body.Payload.Value)
				require.Len(t, body.Payload.Matches, 1)
				require.Equal(t, post.path, "/"+body.Payload.Matches[0].RuleID+"/adder")
			case "/alice/slack", "/alice/discord":
				require.Contains(t, string(post.body), "above 0.45 USD per ADA")
				require.Contains(t, string(post.body), "0.46 USD per ADA")
			default:
				t.Fatalf("unexpected delivery to %s", post.path)
			}
		}
	}
	require.EqualValues(t, 1, connections.Load())
}
