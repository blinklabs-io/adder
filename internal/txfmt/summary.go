// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

// Package txfmt shares Cardano transaction details between notification formats.
package txfmt

import (
	"errors"
	"regexp"
	"strings"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/cardanofmt"
)

// ErrUnknownNetwork indicates that no display currency or explorer is known.
var ErrUnknownNetwork = errors.New("unknown Cardano network for notification")

var hashPattern = regexp.MustCompile("^[a-f0-9]{64}$")

// Summary contains display values derived from one address-filtered event.
type Summary struct {
	Network, Fee, Explorer, Movement string
	BetweenWatched                   bool
}

// Summarize uses the source network for both the currency and the explorer.
func Summarize(match event.TransactionContext, tx event.TransactionEvent, watched []string) (Summary, error) {
	var network, prefix, unit string
	switch match.NetworkMagic {
	case 764824073:
		network, unit = "Mainnet", "ADA"
	case 1:
		network, prefix, unit = "Preprod", "preprod.", "tADA"
	case 2:
		network, prefix, unit = "Preview", "preview.", "tADA"
	default:
		return Summary{}, ErrUnknownNetwork
	}
	if !hashPattern.MatchString(match.TransactionHash) {
		return Summary{}, errors.New("invalid transaction hash for notification")
	}
	summary := Summary{
		Network:  network,
		Fee:      ada(tx.Fee) + " " + unit,
		Explorer: "https://" + prefix + "cardanoscan.io/transaction/" + match.TransactionHash,
	}
	if transfer := watchedTransfer(tx, watched, unit); transfer != "" {
		summary.BetweenWatched = true
		summary.Movement = transfer
	} else {
		summary.Movement = strings.TrimSpace(movement(tx, watched, unit))
	}
	return summary, nil
}

func ada(amount uint64) string {
	return strings.TrimRight(strings.TrimRight(cardanofmt.LovelaceToADA(amount), "0"), ".")
}
