// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package slackfmt

import (
	"fmt"
	"strings"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/txfmt"
)

// Filter names are customer input. Treat them as literal text even if they
// contain Slack mentions, links or inline code delimiters.
var escapeLabel = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "\x60", "′")

func transactionText(match event.TransactionContext, tx event.TransactionEvent, labels string, watched []string) (string, error) {
	details, err := txfmt.Summarize(match, tx, watched)
	if err != nil {
		return "", err
	}
	if details.BetweenWatched {
		return fmt.Sprintf("*Transfer between watched addresses* · %s\n%s\nThe only cost was the *%s* network fee.\n*Matched*  `%s`\n<%s|View transaction>",
			details.Network, details.Movement, details.Fee, escapeLabel.Replace(labels), details.Explorer), nil
	}
	movement := details.Movement
	if movement != "" {
		movement = "\n" + movement
	}
	return fmt.Sprintf("*Transaction matched* · %s\n*Filter*  \x60%s\x60%s\n*Transaction*  \x60%s\x60\n*Block*  %d    ·    *Fee*  %s\n<%s|View in Explorer>",
		details.Network, escapeLabel.Replace(labels), movement, match.TransactionHash, match.BlockNumber, details.Fee, details.Explorer), nil
}
