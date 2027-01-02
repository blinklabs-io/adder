// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package managed

import (
	"math"
	"strconv"
	"strings"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/cardanofmt"
)

type localTransaction struct {
	Fee            uint64           `json:"fee"`
	Sender         string           `json:"sender,omitempty"`
	Sent           string           `json:"sent,omitempty"`
	PossibleChange string           `json:"possibleChange,omitempty"`
	ReturnedToSelf string           `json:"returnedToSelf,omitempty"`
	Recipients     []localRecipient `json:"recipients,omitempty"`
	Outputs        []localOutput    `json:"outputs,omitempty"`
	Omitted        int              `json:"omittedAddresses,omitempty"`
}

type localRecipient struct {
	Address  string `json:"address"`
	Received string `json:"received"`
}

type localOutput struct {
	Address string `json:"address"`
	Amount  string `json:"amount"`
}

// A Local event is shared across filters. Describe the payment addresses on
// chain without assuming any two of them belong to the same wallet.
func compactTransaction(magic uint32, tx event.TransactionEvent) localTransaction {
	result := localTransaction{Fee: tx.Fee}
	if tx.Transaction != nil && !tx.Transaction.IsValid() {
		return result
	}
	amount := func(n uint64) string {
		var unit string
		switch magic {
		case 764824073:
			unit = " ADA"
		case 1, 2:
			unit = " tADA"
		default:
			return strconv.FormatUint(n, 10) + " lovelace"
		}
		return strings.TrimRight(strings.TrimRight(cardanofmt.LovelaceToADA(n), "0"), ".") + unit
	}
	var total uint64
	// Aggregate before limiting details: change may be the last output.
	byAddress := make(map[string]uint64)
	var addresses []string
	for _, out := range tx.Outputs {
		if out == nil {
			return result
		}
		value := out.Amount()
		if value == nil || !value.IsUint64() || value.Uint64() > math.MaxUint64-total {
			return result
		}
		total += value.Uint64()
		addr := out.Address().String()
		if _, ok := byAddress[addr]; !ok {
			addresses = append(addresses, addr)
		}
		byAddress[addr] += value.Uint64()
	}
	if sender := balancedSender(tx, total); sender != "" {
		result.Sender = sender
		returned := byAddress[sender]
		if sent := total - returned; sent > 0 {
			result.Sent = amount(sent)
			if returned > 0 {
				result.PossibleChange = amount(returned)
			}
		} else if returned > 0 {
			result.ReturnedToSelf = amount(returned)
		}
	}
	// Reserve space for the envelope and totals. Base58 and Bech32 need no
	// JSON escaping. Each row adds at most 72 bytes of keys and amount text.
	remaining := localLimit - 1024
	for _, addr := range addresses {
		if result.Sender != "" && addr == result.Sender {
			continue
		}
		cost := len(addr) + 72
		if cost > remaining {
			result.Omitted++
			continue
		}
		remaining -= cost
		if result.Sender == "" {
			result.Outputs = append(result.Outputs, localOutput{addr, amount(byAddress[addr])})
		} else {
			result.Recipients = append(result.Recipients, localRecipient{addr, amount(byAddress[addr])})
		}
	}
	return result
}

// Reference inputs are not spent. Funding from multiple addresses or other
// sources cannot safely be attributed to one sender.
func balancedSender(tx event.TransactionEvent, outputs uint64) string {
	if len(tx.Inputs) == 0 || len(tx.Inputs) != len(tx.ResolvedInputs) ||
		len(tx.Withdrawals) != 0 || len(tx.Certificates) != 0 || tx.Fee > math.MaxUint64-outputs {
		return ""
	}
	remaining := outputs + tx.Fee
	var sender string
	for i, in := range tx.ResolvedInputs {
		if in == nil {
			return ""
		}
		addr, value := in.Address().String(), in.Amount()
		if i == 0 {
			sender = addr
		}
		if addr != sender || value == nil || !value.IsUint64() || value.Uint64() > remaining {
			return ""
		}
		remaining -= value.Uint64()
	}
	if remaining != 0 {
		return ""
	}
	return sender
}
