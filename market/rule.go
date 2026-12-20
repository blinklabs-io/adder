// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package market

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"github.com/blinklabs-io/adder/event"
)

// Rule describes one threshold in quote currency per token or spread percent.
type Rule struct {
	Pair      string `json:"pair"`
	Direction string `json:"direction"`
	Threshold string `json:"threshold"`
	InputADA  int    `json:"input_ada,omitempty"`
}

const scale = 1_000_000

var decimalPattern = regexp.MustCompile(`^[0-9]{1,6}(\.[0-9]{1,6})?$`)

// IsEvent reports whether the event is produced by the market feed.
func IsEvent(typ string) bool {
	return typ == event.TypePriceThreshold || typ == event.TypePriceSpread
}

// Compile validates a rule and returns its decision function.
func Compile(typ string, rule Rule) (func(event.Event) bool, error) {
	_, adaPair := assetIDs[rule.Pair]
	switch typ {
	case event.TypePriceThreshold:
		if (rule.Pair != "ADA/USD" && !adaPair) || rule.InputADA != 0 {
			return nil, errors.New("choose a supported price pair")
		}
	case event.TypePriceSpread:
		if !adaPair || (rule.InputADA != 100 && rule.InputADA != 1000 && rule.InputADA != 5000) {
			return nil, errors.New("choose a spread pair and one of 100, 1,000 or 5,000 ADA")
		}
	default:
		return nil, errors.New("invalid market event")
	}
	if rule.Direction != "above" && (rule.Direction != "below" || typ == event.TypePriceSpread) {
		return nil, errors.New("choose an available crossing direction")
	}
	limit, ok := parseDecimal(rule.Threshold)
	if !ok || limit <= 0 || (typ == event.TypePriceSpread && limit > 100*scale) {
		return nil, errors.New("enter a positive threshold with up to six decimal places (maximum 100% for a spread)")
	}
	return func(evt event.Event) bool {
		p, ok := evt.Payload.(event.MarketAlert)
		if !ok || evt.Type != typ || p.Pair != rule.Pair || p.InputADA != rule.InputADA {
			return false
		}
		if rule.Direction == "above" {
			return p.PreviousMicros <= limit && p.ValueMicros > limit
		}
		return p.PreviousMicros >= limit && p.ValueMicros < limit
	}, nil
}

func parseDecimal(value string) (int64, bool) {
	if !decimalPattern.MatchString(value) {
		return 0, false
	}
	whole, fraction, _ := strings.Cut(value, ".")
	integer, _ := strconv.ParseInt(whole+fraction+strings.Repeat("0", 6-len(fraction)), 10, 64)
	return integer, true
}

func decimal(value int64) string {
	sign := ""
	if value < 0 {
		sign, value = "-", -value
	}
	return sign + strings.TrimRight(strings.TrimRight(fmt.Sprintf("%d.%06d", value/scale, value%scale), "0"), ".")
}
