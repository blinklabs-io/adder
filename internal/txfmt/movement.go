// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package txfmt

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

func transferAmount(lovelace uint64, unit string, quote *event.ADAUSDQuote) string {
	amount := ada(lovelace) + " " + unit
	if unit != "ADA" || quote == nil || quote.Micros <= 0 || lovelace == 0 {
		return amount
	}
	// Multiply before rounding. Both the ADA amount and the USD rate have six decimals.
	product := new(big.Int).Mul(new(big.Int).SetUint64(lovelace), big.NewInt(quote.Micros))
	usd := new(big.Rat).SetFrac(product, big.NewInt(1_000_000_000_000)).FloatString(2)
	value := "≈ $" + usd + " USD"
	if usd == "0.00" {
		value = "under $0.01 USD"
	}
	return amount + " " + value + " (Shai · " + quote.ObservedAt.UTC().Format("15:04:05 UTC") + ")"
}

type transferKind uint8

const (
	unclassified transferKind = iota
	incoming
	outgoing
	selfTransfer
)

type flow struct {
	label string
	kind  transferKind
}

func matchesAddress(out ledger.TransactionOutput, address string) bool {
	addr := out.Address()
	if addr.String() == address {
		return true
	}
	stake := addr.StakeAddress()
	return stake != nil && stake.String() == address
}

// Watching both addresses doesn't imply common ownership. Only collapse the
// two perspectives when all funds can be traced between those exact addresses.
func watchedTransfer(tx event.TransactionEvent, watched []string, unit string) string {
	if len(watched) < 2 || len(tx.Inputs) == 0 || len(tx.Inputs) != len(tx.ResolvedInputs) ||
		len(tx.Withdrawals) != 0 || len(tx.Certificates) != 0 ||
		(tx.Transaction != nil && !tx.Transaction.IsValid()) {
		return ""
	}
	from := tx.ResolvedInputs[0].Address().String()
	isWatched := func(out ledger.TransactionOutput) bool {
		return slices.ContainsFunc(watched, func(address string) bool { return matchesAddress(out, address) })
	}
	if !isWatched(tx.ResolvedInputs[0]) {
		return ""
	}
	var spent, sent, returned big.Int
	for _, input := range tx.ResolvedInputs {
		if input.Address().String() != from || hasAssets(input) || !input.Amount().IsUint64() {
			return ""
		}
		spent.Add(&spent, input.Amount())
	}
	var to string
	for _, output := range tx.Outputs {
		if hasAssets(output) || !output.Amount().IsUint64() {
			return ""
		}
		addr := output.Address().String()
		if addr == from {
			returned.Add(&returned, output.Amount())
			continue
		}
		if (to == "" && !isWatched(output)) || (to != "" && to != addr) {
			return ""
		}
		to = addr
		sent.Add(&sent, output.Amount())
	}
	total := new(big.Int).Add(&sent, &returned)
	total.Add(total, new(big.Int).SetUint64(tx.Fee))
	if sent.Sign() == 0 || !spent.IsUint64() || spent.Cmp(total) != 0 {
		return ""
	}
	message := fmt.Sprintf("*%s* moved from `%s` to `%s`.",
		transferAmount(sent.Uint64(), unit, tx.ADAUSD), shortAddress(from), shortAddress(to))
	if returned.Sign() > 0 {
		message += "\n" + ada(returned.Uint64()) + " " + unit + " went back to the sender."
	}
	return message
}

func hasAssets(out ledger.TransactionOutput) bool {
	assets := out.Assets()
	return assets != nil && len(assets.Policies()) != 0
}

// An output to a watched address could be change. Only classify a payment
// when all spending inputs are known. Reference inputs never count as spent.
func direction(tx event.TransactionEvent, address, unit string) flow {
	var spent, received, external big.Int
	inputCount, outputCount := 0, 0
	for _, out := range tx.ResolvedInputs {
		if matchesAddress(out, address) {
			inputCount++
			spent.Add(&spent, out.Amount())
		}
	}
	for _, out := range tx.Outputs {
		if matchesAddress(out, address) {
			outputCount++
			received.Add(&received, out.Amount())
		} else {
			external.Add(&external, out.Amount())
		}
	}
	if inputCount+outputCount == 0 {
		return flow{kind: unclassified}
	}
	if len(tx.Inputs) == 0 || len(tx.Inputs) != len(tx.ResolvedInputs) {
		return flow{label: "Direction unknown · incomplete inputs"}
	}
	if !spent.IsUint64() || !received.IsUint64() || !external.IsUint64() {
		return flow{label: "Direction unknown · invalid amounts"}
	}
	if inputCount == 0 {
		return flow{label: "Received " + transferAmount(received.Uint64(), unit, tx.ADAUSD), kind: incoming}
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
			return flow{label: "Self-transfer · net " + delta, kind: selfTransfer}
		}
		return flow{label: "Sent " + transferAmount(external.Uint64(), unit, tx.ADAUSD) + " · net " + delta, kind: outgoing}
	}
	return flow{label: "Spent from address · net " + delta}
}

func (f flow) outputRole(out ledger.TransactionOutput, watched string) string {
	switch {
	case f.kind == incoming && matchesAddress(out, watched):
		return " · Received at watched address"
	case f.kind == selfTransfer:
		return " · Returned to self"
	case f.kind == outgoing && matchesAddress(out, watched):
		return " · Returned to watched address (possible change)"
	case f.kind == outgoing:
		return " · Sent to another address"
	default:
		return ""
	}
}

func movement(tx event.TransactionEvent, watched []string, unit string) string {
	if tx.Transaction != nil && !tx.Transaction.IsValid() {
		return "\n*Failed transaction* · ordinary outputs were not transferred"
	}
	var b strings.Builder
	seen := map[string]bool{}
	var single flow
	var target string
	for _, address := range watched {
		if seen[address] {
			continue
		}
		detail := direction(tx, address, unit)
		if detail.label == "" {
			continue
		}
		if len(seen) == 3 {
			b.WriteString("\nAdditional addresses omitted")
			break
		}
		seen[address] = true
		if len(seen) == 1 {
			single, target = detail, address
		} else {
			// Overlapping filters can give the same output multiple roles.
			single = flow{}
		}
		fmt.Fprintf(&b, "\n*%s* · \x60%s\x60", detail.label, shortAddress(address))
	}
	if single.kind == selfTransfer && len(tx.Outputs) > 1 {
		b.WriteString("\nAll outputs return to the watched address. Change cannot be identified.")
	}
	for index, out := range tx.Outputs {
		if index == 4 {
			fmt.Fprintf(&b, "\n+%d more outputs", len(tx.Outputs)-index)
			break
		}
		fmt.Fprintf(&b, "\nOutput %d · *%s %s* → \x60%s\x60%s", index, ada(out.Amount().Uint64()), unit, shortAddress(out.Address().String()), single.outputRole(out, target))
		if assets := out.Assets(); assets != nil {
			var tokens []string
			for _, policy := range assets.Policies() {
				for _, name := range assets.Assets(policy) {
					id := ledger.NewAssetFingerprint(policy.Bytes(), name)
					tokens = append(tokens, fmt.Sprintf("%s raw units of %s", assets.Asset(policy, name).String(), id.String()))
				}
			}
			slices.Sort(tokens)
			for i, token := range tokens {
				if i == 2 {
					break
				}
				b.WriteString("\n    " + token)
			}
			if len(tokens) > 2 {
				fmt.Fprintf(&b, "\n    +%d more assets", len(tokens)-2)
			}
		}
	}
	return b.String()
}
