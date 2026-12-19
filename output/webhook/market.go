// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"fmt"
	"strings"
	"time"

	"github.com/blinklabs-io/adder/event"
)

func marketNotification(alert event.MarketAlert) (string, []*DiscordMessageEmbedField) {
	label := "Price"
	if alert.InputADA != 0 {
		label = "Estimated net spread"
	}
	unit := " " + alert.Unit
	if alert.Unit == "percent" {
		unit = "%"
	}
	fields := []*DiscordMessageEmbedField{{Name: label, Value: alert.Value + unit}}
	if alert.Buy != nil && alert.Sell != nil {
		fields = append(fields,
			&DiscordMessageEmbedField{Name: "Trade size and net", Value: fmt.Sprintf("%d ADA in • %s ADA net after modeled fees", alert.InputADA, alert.NetADA)},
			&DiscordMessageEmbedField{Name: "Route", Value: marketVenueName(alert.Buy.Protocol) + " → " + marketVenueName(alert.Sell.Protocol)},
		)
	}
	if len(alert.Matches) > 0 {
		const limit = 16
		crossings := make([]string, 0, min(limit, len(alert.Matches)))
		for _, match := range alert.Matches[:min(limit, len(alert.Matches))] {
			crossings = append(crossings, match.Direction+" "+match.Threshold)
		}
		crossed := strings.Join(crossings, ", ") + unit
		if extra := len(alert.Matches) - limit; extra > 0 {
			crossed += fmt.Sprintf(" (+%d more)", extra)
		}
		fields = append(fields, &DiscordMessageEmbedField{Name: "Crossed", Value: crossed})
	}
	fields = append(fields, &DiscordMessageEmbedField{Name: "Observation", Value: alert.Source + " • " + alert.ObservedAt.UTC().Format(time.RFC3339)})
	return alert.Pair + " · " + label + " alert", fields
}

func marketVenueName(protocol string) string {
	switch protocol {
	case "minswap-v2":
		return "Minswap V2"
	case "sundaeswap-v3":
		return "SundaeSwap V3"
	default:
		return protocol
	}
}
