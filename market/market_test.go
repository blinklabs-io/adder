// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package market

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/stretchr/testify/require"
)

func TestOriginValidation(t *testing.T) {
	for _, origin := range []string{"http://shai.example", "https://user@shai.example", "https://shai.example/api", "https://shai.example?key=1", "https://shai.example#fragment", "ws://127.0.0.1"} {
		_, err := NewFeed(origin)
		require.Error(t, err, origin)
	}
	remote, err := NewFeed("https://shai.example/")
	require.NoError(t, err)
	require.Equal(t, "wss://shai.example/ws/prices", remote.wsURL)
}

func TestCrossingBoundaries(t *testing.T) {
	for _, direction := range []string{"above", "below"} {
		match, err := Compile(event.TypePriceThreshold, Rule{Pair: "ADA/USD", Direction: direction, Threshold: "0.45"})
		require.NoError(t, err)
		crossed := func(previous, current int64) bool {
			return match(event.Event{Type: event.TypePriceThreshold, Payload: event.MarketAlert{Pair: "ADA/USD", PreviousMicros: previous, ValueMicros: current}})
		}
		const threshold = 450000
		step := int64(1)
		if direction == "below" {
			step = -1
		}
		require.False(t, crossed(threshold-step, threshold))
		require.True(t, crossed(threshold, threshold+step))
		require.False(t, crossed(threshold+step, threshold+2*step))
		require.False(t, crossed(threshold+step, threshold-step))
	}
}

func TestSpreadAfterFees(t *testing.T) {
	buy := pool{Protocol: "minswap-v2", ID: "buy", FeeNum: 9970, FeeDenom: 10000}
	buy.AssetX.Amount = 8000000000000
	buy.AssetY.Amount = 20000000000000
	buy.AssetY.Class.Name = []byte("NIGHT")
	sell := buy
	sell.Protocol = "sundaeswap-v3"
	sell.ID = "sell"
	sell.AssetX.Amount = 10000000000000
	sell.AssetX, sell.AssetY = sell.AssetY, sell.AssetX
	result := map[string]observation{}
	modelSpreads(result, "NIGHT/ADA", buy, sell)
	require.Len(t, result, 3)
	obs := result["NIGHT/ADA/minswap-v2/1000"]
	require.Equal(t, "23.692209", obs.payload.Value)
	require.Equal(t, "236.922095", obs.payload.NetADA)
	require.Equal(t, "5.28", obs.payload.FeesADA)
	require.Equal(t, "buy", obs.payload.Buy.Pool)
	require.Equal(t, "sell", obs.payload.Sell.Pool)
	rule := Rule{Pair: "NIGHT/ADA", InputADA: 1000, Threshold: "0.5", Direction: "above"}
	match, err := Compile(event.TypePriceSpread, rule)
	require.NoError(t, err)
	require.True(t, match(event.Event{Type: obs.eventType, Payload: obs.payload}))
	require.False(t, match(event.Event{Type: obs.eventType, Payload: result["NIGHT/ADA/minswap-v2/100"].payload}))
	rule.Direction = "below"
	_, err = Compile(event.TypePriceSpread, rule)
	require.Error(t, err)
}

func TestPoolEligibility(t *testing.T) {
	now := time.Unix(1591566291+123456789, 0)
	p := pool{Slot: 123456789, Network: "mainnet", TxHash: "fixture", FeeNum: 9970, FeeDenom: 10000}
	p.AssetX.Amount, p.AssetY.Amount = 1, 1
	require.True(t, p.valid(now))
	require.False(t, p.valid(now.Add(time.Hour)))
	require.False(t, p.valid(now.Add(-time.Minute)))
	p.FromMempool = true
	require.False(t, p.valid(now))
	p.FromMempool = false
	p.Network = "preprod"
	require.False(t, p.valid(now))
}

func TestTransactionQuoteFreshness(t *testing.T) {
	f := new(Feed)
	tx := event.TransactionContext{NetworkMagic: 764824073, SlotNumber: 200_000_000}
	now := mainnetSlotTime(tx.SlotNumber)
	q := event.MarketAlert{Pair: "ADA/USD", ValueMicros: 420000, ObservedAt: now}
	require.Nil(t, f.TransactionUSD(tx, now))
	f.cacheUSD(q, now)
	require.Equal(t, &event.ADAUSDQuote{Micros: 420000, ObservedAt: now}, f.TransactionUSD(tx, now.Add(feedGap)))
	require.Nil(t, f.TransactionUSD(tx, now.Add(feedGap+time.Nanosecond)))
	for _, magic := range []uint32{1, 2, 0} {
		require.Nil(t, f.TransactionUSD(event.TransactionContext{NetworkMagic: magic, SlotNumber: tx.SlotNumber}, now))
	}
	old := tx
	old.SlotNumber -= 301
	require.Nil(t, f.TransactionUSD(old, now))
	for _, offset := range []time.Duration{-301 * time.Second, 6 * time.Second} {
		q.ObservedAt = now.Add(offset)
		f.cacheUSD(q, now)
		require.Nil(t, f.TransactionUSD(tx, now))
	}
	q.ObservedAt = now.Add(-5 * time.Minute)
	f.cacheUSD(q, now)
	require.NotNil(t, f.TransactionUSD(tx, now))
	f.cacheUSD(event.MarketAlert{}, now)
	require.Nil(t, f.TransactionUSD(tx, now))
}

func TestRegressiveObservationDoesNotReplayCrossing(t *testing.T) {
	now := time.Now()
	history := make(observations)
	var got []int64
	for _, v := range []int64{44, 46, 44, 46, 47} {
		observationTime := now.Add(time.Duration(v) * time.Second)
		quote := observation{version: observationTime.String(), payload: event.MarketAlert{ObservedAt: observationTime, ValueMicros: v}}
		history.update(map[string]observation{"ADA/USD": quote}, now, func(evt event.Event) {
			got = append(got, evt.Payload.(event.MarketAlert).ValueMicros)
		})
	}
	require.Equal(t, []int64{46, 47}, got)
}

func TestPartialSnapshotExpiresEachPairIndependently(t *testing.T) {
	start := time.Now()
	history := make(observations)
	var got []string
	observe := func(after time.Duration, pairs ...string) {
		when := start.Add(after)
		current := map[string]observation{}
		for _, pair := range pairs {
			current[pair] = observation{version: when.String(), payload: event.MarketAlert{Pair: pair, ObservedAt: when, ValueMicros: after.Milliseconds() + 1}}
		}
		history.update(current, when, func(evt event.Event) {
			got = append(got, evt.Payload.(event.MarketAlert).Pair)
		})
	}
	observe(0, "ADA/USD", "NIGHT/ADA", "STRIKE/ADA")
	observe(feedGap/2, "ADA/USD")
	observe(feedGap, "NIGHT/ADA")
	observe(feedGap+time.Second, "ADA/USD", "STRIKE/ADA")
	require.Equal(t, []string{"ADA/USD", "NIGHT/ADA", "ADA/USD"}, got)
}

func TestSpreadRejectsRegressingPool(t *testing.T) {
	now := time.Now()
	history := make(observations)
	var got []int64
	for i, slots := range [][2]uint64{{100, 200}, {220, 150}, {220, 230}} {
		var buy, sell pool
		buy.ID, buy.Protocol, buy.Slot = "buy", "minswap-v2", slots[0]
		sell.ID, sell.Protocol, sell.Slot = "sell", "sundaeswap-v3", slots[1]
		buy.FeeNum, buy.FeeDenom, sell.FeeNum, sell.FeeDenom = 9970, 10000, 9970, 10000
		buy.AssetX.Amount, sell.AssetX.Amount = 8_000_000_000_000, 8_000_000_000_000+uint64(i)*1_000_000_000_000
		buy.AssetY.Amount, sell.AssetY.Amount = 20_000_000_000_000, 20_000_000_000_000
		buy.AssetY.Class.Name, sell.AssetY.Class.Name = []byte("NIGHT"), []byte("NIGHT")
		sell.TxHash = string(rune('a' + i))
		current := map[string]observation{}
		modelSpreads(current, "NIGHT/ADA", buy, sell)
		history.update(current, now, func(evt event.Event) {
			p := evt.Payload.(event.MarketAlert)
			if p.InputADA == 1000 {
				got = append(got, p.ValueMicros)
			}
		})
	}
	require.Equal(t, []int64{23692209}, got)
}

func TestFeedPollsWhileSocketUnavailable(t *testing.T) {
	var prices atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ws/prices":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/api/v1/prices/ada-usd":
			_, _ = fmt.Fprintf(w, `{"priceNumerator":"%d","priceDenominator":"100","validation":"qualified","observedAt":"%s"}`, 43+prices.Add(1), time.Now().UTC().Format(time.RFC3339Nano))
		case "/api/v1/pools":
			_, _ = w.Write([]byte("{}"))
		}
	}))
	defer srv.Close()
	f, err := NewFeed(srv.URL)
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(t.Context(), reconcile+5*time.Second)
	defer cancel()
	var disconnected atomic.Bool
	var got event.Event
	f.Run(ctx, func() { disconnected.Store(true) }, func(e event.Event) { got = e; cancel() })
	require.True(t, disconnected.Load())
	require.Equal(t, event.TypePriceThreshold, got.Type)
	a := got.Payload.(event.MarketAlert)
	require.Equal(t, int64(440000), a.PreviousMicros)
	require.Equal(t, int64(450000), a.ValueMicros)
}
