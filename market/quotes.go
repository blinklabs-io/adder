// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package market

import (
	"context"
	"encoding/hex"
	"math/big"
	"strconv"
	"time"

	"github.com/blinklabs-io/adder/event"
)

type pairSpec struct{ asset, sundae string }

var assetIDs = map[string]pairSpec{
	"NIGHT/ADA":  {"0691b2fecca1ac4f53cb6dfb00b7013e561d1f34403b957cbb5af1fa.4e49474854", "5b5d1f9da977498b5faf3efb83693b0442ed5f49d00d9b986a409c0b"},
	"USDCx/ADA":  {"1f3aec8bfe7ea4fe14c5f121e2a92e301afe414147860d557cac7e34.5553444378", "bdf5e1ccc9aea3c8d587cc6b6fb74ea531538e96ab8cb7d56238698e"},
	"STRIKE/ADA": {"f13ac4d66b3ee19a6aa0f2a22298737bd907cc95121662fc971b5275.535452494b45", "e20b2a2ada3297878401938f077edfa329fa5706f0a046d15477650c"},
}

type assetAmount struct {
	Class  struct{ PolicyID, Name []byte }
	Amount uint64
}

func (a assetAmount) fingerprint() string {
	return hex.EncodeToString(a.Class.PolicyID) + "." + hex.EncodeToString(a.Class.Name)
}

type pool struct {
	ID               string `json:"poolId"`
	Protocol         string
	Network          string
	Slot             uint64
	BlockHash        string
	TxHash           string
	TxIndex          uint32
	AssetX, AssetY   assetAmount
	FeeNum, FeeDenom uint64
	FromMempool      bool
}

func (p pool) observed() time.Time {
	return mainnetSlotTime(p.Slot)
}

func mainnetSlotTime(slot uint64) time.Time {
	// Mainnet Shelley slots advance once per second.
	if slot >= 1<<40 {
		return time.Time{}
	}
	return time.Unix(1591566291+int64(slot), 0).UTC()
}

func (p pool) valid(now time.Time) bool {
	return p.Network == "mainnet" && !p.FromMempool && p.Slot > 0 &&
		p.TxHash != "" && p.FeeNum > 0 && p.FeeNum <= p.FeeDenom &&
		p.AssetX.Amount > 0 && p.AssetY.Amount > 0 && fresh(now, p.observed())
}

func fresh(now, sourceTime time.Time) bool {
	age := now.Sub(sourceTime)
	return age >= -5*time.Second && age <= 30*time.Minute
}

func (p pool) reserves() (ada, token assetAmount, ok bool) {
	x, y := p.AssetX, p.AssetY
	if x.fingerprint() == "." && y.fingerprint() != "." {
		return x, y, true
	}
	if y.fingerprint() == "." && x.fingerprint() != "." {
		return y, x, true
	}
	return x, y, false
}

func (p pool) version() string {
	return p.BlockHash + "/" + p.TxHash + "/" + strconv.FormatUint(uint64(p.TxIndex), 10)
}

func (f *Feed) snapshot(ctx context.Context) map[string]observation {
	result := make(map[string]observation)
	var usd struct {
		PriceNumerator, PriceDenominator, Validation string
		ObservedAt                                   time.Time
	}
	if f.get(ctx, "/api/v1/prices/ada-usd", &usd) && usd.Validation == "qualified" && fresh(time.Now(), usd.ObservedAt) {
		if value, valid := ratioMicros(usd.PriceNumerator, usd.PriceDenominator); valid {
			result["ADA/USD"] = observation{
				eventType: event.TypePriceThreshold, version: usd.ObservedAt.String() + "/" + decimal(value),
				payload: event.MarketAlert{Pair: "ADA/USD", Value: decimal(value), ValueMicros: value, Unit: "USD per ADA", Source: "Shai DEX estimate", ObservedAt: usd.ObservedAt.UTC()},
			}
		}
	}
	var all struct{ Pools []pool }
	if !f.get(ctx, "/api/v1/pools", &all) {
		return result
	}
	pools := make(map[string]pool)
	now := time.Now()
	for _, candidate := range all.Pools {
		if !candidate.valid(now) {
			continue
		}
		if old, exists := pools[candidate.ID]; !exists || candidate.Slot > old.Slot {
			pools[candidate.ID] = candidate
		}
	}
	for pair, spec := range assetIDs {
		minswap := pools["minswap_._"+spec.asset]
		sundae := pools[spec.sundae]
		ada, token, ok := minswap.reserves()
		if !ok || token.fingerprint() != spec.asset || minswap.Protocol != "minswap-v2" {
			continue
		}
		if value, valid := ratioMicros(strconv.FormatUint(ada.Amount, 10), strconv.FormatUint(token.Amount, 10)); valid {
			// The curated assets and ADA each use six display decimals.
			result[pair] = observation{
				eventType: event.TypePriceThreshold, version: minswap.version(), buySlot: minswap.Slot,
				payload: event.MarketAlert{Pair: pair, Value: decimal(value), ValueMicros: value, Unit: "ADA per " + pair[:len(pair)-4], Source: "Shai · Minswap V2 spot estimate", ObservedAt: minswap.observed()},
			}
		}
		_, otherToken, ok := sundae.reserves()
		if !ok || otherToken.fingerprint() != spec.asset || sundae.Protocol != "sundaeswap-v3" {
			continue
		}
		modelSpreads(result, pair, minswap, sundae)
		modelSpreads(result, pair, sundae, minswap)
	}
	return result
}

func ratioMicros(numerator, denominator string) (int64, bool) {
	if len(numerator) > 80 || len(denominator) > 80 {
		return 0, false
	}
	num, ok1 := new(big.Int).SetString(numerator, 10)
	denom, ok2 := new(big.Int).SetString(denominator, 10)
	if !ok1 || !ok2 || num.Sign() <= 0 || denom.Sign() <= 0 {
		return 0, false
	}
	value := num.Mul(num, big.NewInt(scale)).Quo(num, denom)
	return value.Int64(), value.IsInt64() && value.Sign() > 0
}

// These are round-trip execution and network assumptions, separate from pool fees.
const estimatedFees = 5_280_000

func modelSpreads(result map[string]observation, pair string, buy, sell pool) {
	buyADA, buyToken, _ := buy.reserves()
	sellADA, sellToken, _ := sell.reserves()
	for _, size := range []uint16{100, 1000, 5000} {
		amount := int64(size) * scale
		got := quote(uint64(size)*scale, buyADA.Amount, buyToken.Amount, buy)
		out := quote(got, sellToken.Amount, sellADA.Amount, sell)
		if out == 0 || out > 1<<63-1 {
			continue
		}
		net := int64(out) - amount - estimatedFees
		scaled := new(big.Int).Mul(big.NewInt(net), big.NewInt(100*scale))
		percent := scaled.Quo(scaled, big.NewInt(amount))
		if !percent.IsInt64() || percent.Int64() == -1<<63 {
			continue
		}
		value := percent.Int64()
		key := pair + "/" + buy.Protocol + "/" + strconv.Itoa(int(size))
		result[key] = observation{
			eventType: event.TypePriceSpread, version: buy.version() + ";" + sell.version(), buySlot: buy.Slot, sellSlot: sell.Slot,
			payload: event.MarketAlert{
				Pair: pair, Value: decimal(value), ValueMicros: value, Unit: "percent", Source: "Shai pool observations", ObservedAt: minTime(buy.observed(), sell.observed()), InputADA: int(size), NetADA: decimal(net), FeesADA: decimal(estimatedFees),
				Buy: &event.MarketVenue{Protocol: buy.Protocol, Pool: buy.ID}, Sell: &event.MarketVenue{Protocol: sell.Protocol, Pool: sell.ID},
			},
		}
	}
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func quote(amount, in, out uint64, venue pool) uint64 {
	scaled := new(big.Int).Mul(new(big.Int).SetUint64(amount), new(big.Int).SetUint64(venue.FeeNum))
	denom := new(big.Int).Mul(new(big.Int).SetUint64(in), new(big.Int).SetUint64(venue.FeeDenom))
	denom.Add(denom, scaled)
	numerator := scaled.Mul(scaled, new(big.Int).SetUint64(out))
	return numerator.Quo(numerator, denom).Uint64()
}
