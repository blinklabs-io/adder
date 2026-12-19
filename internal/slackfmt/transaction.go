// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package slackfmt

import (
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/cardanofmt"
)

var (
	hashPattern = regexp.MustCompile("^[a-f0-9]{64}$")
	// Filter names are customer input. Treat them as literal text even if they
	// contain Slack mentions, links or inline code delimiters.
	escapeLabel = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\x60", "′")
)

func transactionText(match event.TransactionContext, tx event.TransactionEvent, labels string, watched []string) (string, error) {
	var network, prefix, unit string
	switch match.NetworkMagic {
	case 764824073:
		network, unit = "Mainnet", "ADA"
	case 1:
		network, prefix, unit = "Preprod", "preprod.", "tADA"
	case 2:
		network, prefix, unit = "Preview", "preview.", "tADA"
	default:
		return "", errors.New("unknown Cardano network for Slack notification")
	}
	if !hashPattern.MatchString(match.TransactionHash) {
		return "", errors.New("invalid transaction hash for Slack notification")
	}
	return fmt.Sprintf("*Transaction matched* · %s\n*Filter*  \x60%s\x60%s\n*Transaction*  \x60%s\x60\n*Block*  %d    ·    *Fee*  %s %s\n<https://%scardanoscan.io/transaction/%s|View in Explorer>",
		network, escapeLabel.Replace(labels), movement(tx, watched, unit), match.TransactionHash, match.BlockNumber, ada(tx.Fee), unit, prefix, match.TransactionHash), nil
}

func ada(amount uint64) string {
	return strings.TrimRight(strings.TrimRight(cardanofmt.LovelaceToADA(amount), "0"), ".")
}
