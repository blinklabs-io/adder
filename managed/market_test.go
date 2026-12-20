// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/filter/cardano"
	"github.com/blinklabs-io/adder/market"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	mockledger "github.com/blinklabs-io/ouroboros-mock/ledger"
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

func TestMarketRulesRequireEnabledFeed(t *testing.T) {
	b := newAcceptanceBundle(t)
	r, err := New(b.options)
	require.NoError(t, err)
	price := Rule{ID: "alert", EventType: event.TypePriceThreshold, Market: &market.Rule{Pair: "ADA/USD", Direction: "above", Threshold: "0.45"}}
	_, err = r.compileRule(price)
	require.Error(t, err)
	customer := localCustomer("alice")
	price.Destination = "all"
	customer.Filters = []Rule{price}
	b.publish(t, 1, customer)
	require.ErrorContains(t, r.StartContext(t.Context()), "market rules require Shai")
	b.options.ShaiOrigin = "http://127.0.0.1"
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

// The second observation moves just the sell pool. This exercises the feed,
// fee model and actual webhook payloads together.
func nightPools(t *testing.T, moved bool) any {
	t.Helper()
	const policy = "0691b2fecca1ac4f53cb6dfb00b7013e561d1f34403b957cbb5af1fa"
	id, err := hex.DecodeString(policy)
	require.NoError(t, err)
	slot := time.Now().Unix() - 1591566291
	pool := func(poolID, protocol string, lovelace int64) map[string]any {
		return map[string]any{
			"poolId": poolID, "protocol": protocol, "network": "mainnet", "slot": slot, "txHash": fmt.Sprint(lovelace),
			"assetX": map[string]any{"amount": lovelace},
			"assetY": map[string]any{"amount": uint64(20_000_000_000_000), "class": map[string]any{"policyID": id, "name": []byte("NIGHT")}},
			"feeNum": 9970, "feeDenom": 10000,
		}
	}
	sell := int64(8_000_000_000_000)
	if moved {
		sell = 10_000_000_000_000
	}
	return map[string]any{"pools": []any{
		pool("minswap_._"+policy+".4e49474854", "minswap-v2", 8_000_000_000_000),
		pool("5b5d1f9da977498b5faf3efb83693b0442ed5f49d00d9b986a409c0b", "sundaeswap-v3", sell),
	}}
}

func TestSharedMarketFeed(t *testing.T) {
	b := newAcceptanceBundle(t)
	var connections, prices atomic.Int32
	initial, changed := nightPools(t, false), nightPools(t, true)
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
			pools := initial
			if prices.Load() > 1 {
				pools = changed
			}
			_ = json.NewEncoder(w).Encode(pools)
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
	posts := make(chan receipt, 9)
	recipient, err := common.NewAddressFromParts(6, 1, make([]byte, 28), nil)
	require.NoError(t, err)
	var customers []Customer
	for _, id := range []string{"alice", "bob", "carol"} {
		c := localCustomer(id)
		c.Filters = []Rule{{ID: id, EventType: event.TypePriceThreshold, Market: &market.Rule{Pair: "ADA/USD", Threshold: "0.45", Direction: "above"}, Destination: "all"}}
		c.Destinations = nil
		formats := []string{"adder", "slack", "discord", "telegram"}
		if id == "bob" {
			formats = formats[:1]
		} else if id == "carol" {
			c.Filters = []Rule{{ID: "spread", EventType: event.TypePriceSpread, Market: &market.Rule{Pair: "NIGHT/ADA", Threshold: "0.5", Direction: "above", InputADA: 1000}, Destination: "all"}}
		} else {
			c.Filters = append(c.Filters, Rule{
				ID: "wallet", EventType: event.TypeTransaction,
				Criteria: cardano.Criteria{Addresses: []string{recipient.String()}}, Destination: "all",
			})
		}
		for _, format := range formats {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				raw, err := io.ReadAll(req.Body)
				if err != nil {
					t.Error(err)
					return
				}
				select {
				case posts <- receipt{"/" + id + "/" + format, raw}:
				default:
					t.Error("excess deliveries")
				}
				if format == "telegram" {
					_, _ = io.WriteString(w, `{"ok":true}`)
					return
				}
				if format == "discord" {
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"id":"local"}`)
					return
				}
				_, _ = io.WriteString(w, "ok")
			}))
			t.Cleanup(server.Close)
			target := server.URL + "/" + id + "/" + format
			if format == "telegram" {
				target = server.URL + "/botfixture/sendMessage?chat_id=-321"
			}
			d := b.webhook(t, id, format, target, 1)
			d.Options["format"] = format
			d.IntervalMS = 2000
			c.Destinations = append(c.Destinations, d)
		}
		customers = append(customers, c)
	}
	b.publish(t, 1, customers...)
	router := b.start(t, nil)
	seen := map[string]bool{}
	timeout := time.After(10 * time.Second)
	for len(seen) < 9 {
		select {
		case <-timeout:
			t.Fatalf("missing market deliveries, received %v", seen)
		case post := <-posts:
			require.False(t, seen[post.path])
			seen[post.path] = true
			require.True(t, json.Valid(post.body))
			switch post.path {
			case "/carol/adder":
				var body struct {
					Type    string
					Payload event.MarketAlert
				}
				require.NoError(t, json.Unmarshal(post.body, &body))
				require.Equal(t, event.TypePriceSpread, body.Type)
				require.Equal(t, "236.922095", body.Payload.NetADA)
				require.Len(t, body.Payload.Matches, 1)
				require.Equal(t, "spread", body.Payload.Matches[0].RuleID)
			case "/carol/slack", "/carol/discord", "/carol/telegram":
				for _, detail := range []string{"NIGHT/ADA", "above 0.5%", "23.692209%", "Minswap V2 → SundaeSwap V3", "236.922095 ADA net after modeled fees"} {
					require.Contains(t, string(post.body), detail)
				}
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
			case "/alice/slack", "/alice/discord", "/alice/telegram":
				require.Contains(t, string(post.body), "above 0.45 USD per ADA")
				require.Contains(t, string(post.body), "0.46 USD per ADA")
			default:
				t.Fatalf("unexpected delivery to %s", post.path)
			}
		}
	}
	// A payment uses the same qualified rate, without another feed or price lookup.
	sender, err := common.NewAddressFromParts(6, 1, []byte(strings.Repeat("b", 28)), nil)
	require.NoError(t, err)
	out := func(address string, amount uint64) ledger.TransactionOutput {
		t.Helper()
		o, err := mockledger.NewTransactionOutputBuilder().WithAddress(address).WithLovelace(amount).Build()
		require.NoError(t, err)
		return o
	}
	input, err := shelley.NewShelleyTransactionInput(strings.Repeat("b", 64), 1)
	require.NoError(t, err)
	tx := event.TransactionEvent{
		Fee: 200_000, Inputs: []ledger.TransactionInput{input},
		ResolvedInputs: []ledger.TransactionOutput{out(sender.String(), 300_200_000)},
		Outputs:        []ledger.TransactionOutput{out(sender.String(), 100_000_000), out(recipient.String(), 200_000_000)},
	}
	match := event.TransactionContext{
		NetworkMagic: 764824073, SlotNumber: uint64(time.Now().Unix() - 1591566291),
		TransactionHash: strings.Repeat("a", 64),
	}
	before := prices.Load()
	router.dispatch(event.New(event.TypeTransaction, time.Now(), match, tx))
	for range 4 {
		select {
		case post := <-posts:
			require.True(t, seen[post.path])
			delete(seen, post.path)
			switch post.path {
			case "/alice/adder":
				require.NotContains(t, string(post.body), "USD")
			case "/alice/slack", "/alice/discord", "/alice/telegram":
				require.Contains(t, string(post.body), "Received 200 ADA ≈ $92.00 USD (Shai")
				require.Contains(t, string(post.body), "0.2 ADA")
			default:
				t.Fatalf("unexpected transaction delivery to %s", post.path)
			}
		case <-timeout:
			t.Fatal("missing transaction notification")
		}
	}
	require.Equal(t, before, prices.Load())
	require.EqualValues(t, 1, connections.Load())
}

func TestCloudShaiAcrossNetworks(t *testing.T) {
	for _, network := range []string{"mainnet", "preview", "preprod"} {
		t.Run(network, func(t *testing.T) {
			const id = "0123456789abcdef0123456789abcdef"
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var applied atomic.Bool
			customer := localCustomer("alice")
			customer.Filters = []Rule{
				{ID: "price", EventType: event.TypePriceThreshold, Market: &market.Rule{Pair: "ADA/USD", Direction: "above", Threshold: "0.45"}, Destination: "all"},
				{ID: "spread", EventType: event.TypePriceSpread, Market: &market.Rule{Pair: "NIGHT/ADA", Direction: "above", Threshold: "0.5", InputADA: 1000}, Destination: "all"},
			}
			raw, err := json.Marshal(customer)
			require.NoError(t, err)
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/worker/v1/register":
					if r.Header.Get("X-Adder-Shai") != "1" {
						t.Error("missing Shai capability")
					}
					var registration cloudRegistration
					if json.NewDecoder(r.Body).Decode(&registration) != nil || registration.Network != network {
						t.Error("wrong worker network")
					}
					_ = json.NewEncoder(w).Encode(cloudLeaseResponse{Network: network, ID: id, Token: "assigned", Generation: 1, LeaseMS: 20000})
				case "/worker/v1/" + id + "/configuration":
					_ = json.NewEncoder(w).Encode(cloudConfiguration{
						Network:   network,
						Manifest:  Manifest{Generation: 1, Customers: []CustomerRef{{ID: "alice", Revision: 1, File: "alice.json"}}},
						Customers: map[string]json.RawMessage{"alice.json": raw},
					})
				case "/worker/v1/" + id + "/applied":
					var ack struct {
						Generation uint64
						Rejected   bool
					}
					applied.Store(json.NewDecoder(r.Body).Decode(&ack) == nil && ack.Generation == 1 && !ack.Rejected)
					cancel()
				default:
					http.NotFound(w, r)
				}
			}))
			defer api.Close()
			err = RunCloud(ctx, CloudOptions{Network: network, APIOrigin: api.URL, EnrollmentToken: strings.Repeat("t", 32)}, Options{ShaiOrigin: api.URL}, func(ctx context.Context, r *Router) (func() error, error) {
				if err := r.StartContext(ctx); err != nil {
					return nil, err
				}
				return r.Stop, nil
			})
			require.NoError(t, err)
			require.True(t, applied.Load())
		})
	}
}
