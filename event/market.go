// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package event

import "time"

const (
	TypePriceThreshold = "price.threshold_crossed"
	TypePriceSpread    = "price.spread_crossed"
)

// MarketVenue identifies the source of a pool quote.
type MarketVenue struct {
	Protocol string `json:"protocol"`
	Pool     string `json:"pool_id"`
}

// MarketThreshold identifies a rule that matched a market observation.
type MarketThreshold struct {
	RuleID    string `json:"rule_id"`
	Direction string `json:"direction"`
	Threshold string `json:"threshold"`
}

// MarketAlert describes a crossing of a price or estimated net spread.
type MarketAlert struct {
	Pair       string            `json:"pair"`
	Value      string            `json:"value"`
	Previous   string            `json:"previous"`
	Unit       string            `json:"unit"`
	Source     string            `json:"source"`
	ObservedAt time.Time         `json:"observed_at"`
	InputADA   int               `json:"input_ada,omitempty"`
	NetADA     string            `json:"estimated_net_ada,omitempty"`
	FeesADA    string            `json:"estimated_execution_and_network_fees_ada,omitempty"`
	Buy        *MarketVenue      `json:"buy,omitempty"`
	Sell       *MarketVenue      `json:"sell,omitempty"`
	Matches    []MarketThreshold `json:"matches,omitempty"`

	// Set both alongside Value and Previous. Crossing rules compare these
	// signed values in millionths of Unit, without parsing the display strings.
	ValueMicros    int64 `json:"-"`
	PreviousMicros int64 `json:"-"`
}
