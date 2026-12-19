// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package slackfmt

import (
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/cardanofmt"
	"github.com/blinklabs-io/gouroboros/ledger"
)

func shortAddress(address string) string {
	return cardanofmt.TruncateMiddle(address, 14, 6, "…")
}

// An output to a watched address could be change. Only classify a payment
// when all spending inputs are known. Reference inputs never count as spent.
func direction(tx event.TransactionEvent, address, unit string) string {
	matches := func(out ledger.TransactionOutput) bool {
		addr := out.Address()
		if addr.String() == address {
			return true
		}
		stake := addr.StakeAddress()
		return stake != nil && stake.String() == address
	}
	var spent, received, external big.Int
	inputCount, outputCount := 0, 0
	for _, out := range tx.ResolvedInputs {
		if matches(out) {
			inputCount++
			spent.Add(&spent, out.Amount())
		}
	}
	for _, out := range tx.Outputs {
		if matches(out) {
			outputCount++
			received.Add(&received, out.Amount())
		} else {
			external.Add(&external, out.Amount())
		}
	}
	if inputCount+outputCount == 0 {
		return ""
	}
	if len(tx.Inputs) == 0 || len(tx.Inputs) != len(tx.ResolvedInputs) {
		return "Direction unknown · incomplete inputs"
	}
	if !spent.IsUint64() || !received.IsUint64() || !external.IsUint64() {
		return "Direction unknown · invalid amounts"
	}
	if inputCount == 0 {
		return "Received " + ada(received.Uint64()) + " " + unit
	}
	net := new(big.Int).Sub(&received, &spent)
	delta := ada(new(big.Int).Abs(net).Uint64()) + " " + unit
	if net.Sign() < 0 {
		delta = "−" + delta
	} else if net.Sign() > 0 {
		delta = "+" + delta
	}
	total := new(big.Int).Add(&received, &external)
	total.Add(total, new(big.Int).SetUint64(tx.Fee))
	if inputCount == len(tx.Inputs) && spent.Cmp(total) == 0 {
		if outputCount == len(tx.Outputs) {
			return "Self-transfer · net " + delta
		}
		return "Sent " + ada(external.Uint64()) + " " + unit + " · net " + delta
	}
	return "Spent from address · net " + delta
}

func movement(tx event.TransactionEvent, watched []string, unit string) string {
	if tx.Transaction != nil && !tx.Transaction.IsValid() {
		return "\n*Failed transaction* · ordinary outputs were not transferred"
	}
	var b strings.Builder
	seen := map[string]bool{}
	for _, address := range watched {
		if seen[address] {
			continue
		}
		label := direction(tx, address, unit)
		if label == "" {
			continue
		}
		if len(seen) == 3 {
			b.WriteString("\nAdditional addresses omitted")
			break
		}
		seen[address] = true
		fmt.Fprintf(&b, "\n*%s* · \x60%s\x60", label, shortAddress(address))
	}
	for index, out := range tx.Outputs {
		if index == 4 {
			fmt.Fprintf(&b, "\n+%d more outputs", len(tx.Outputs)-index)
			break
		}
		fmt.Fprintf(&b, "\nOutput %d · *%s %s* → \x60%s\x60", index, ada(out.Amount().Uint64()), unit, shortAddress(out.Address().String()))
		if assets := out.Assets(); assets != nil {
			var tokens []string
			for _, policy := range assets.Policies() {
				for _, name := range assets.Assets(policy) {
					id := ledger.NewAssetFingerprint(policy.Bytes(), name)
					tokens = append(tokens, fmt.Sprintf("%s raw units of %s", assets.Asset(policy, name).String(), id.String()))
				}
			}
			slices.Sort(tokens)
			for _, token := range tokens[:min(len(tokens), 2)] {
				b.WriteString("\n    " + token)
			}
			if len(tokens) > 2 {
				fmt.Fprintf(&b, "\n    +%d more assets", len(tokens)-2)
			}
		}
	}
	return b.String()
}
