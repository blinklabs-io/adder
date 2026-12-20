// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"encoding/hex"
	"errors"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"golang.org/x/sync/errgroup"
)

type inputValue struct {
	Unit     string `json:"unit"`
	Quantity string `json:"quantity"`
}
type spentOutput struct {
	Index   *uint32      `json:"output_index"`
	Address string       `json:"address"`
	Amount  []inputValue `json:"amount"`
}

// ChainSync can deliver a transaction before the indexer knows its hash.
// Look up the outputs it spends, even if consumed_by_tx is still null.
func resolveBlockfrost(ctx context.Context, base string, inputs []ledger.TransactionInput) ([]ledger.TransactionOutput, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	// Only ledger order pairs resolved outputs with their spending inputs.
	positions := make(map[string]map[uint32]int)
	for i, input := range inputs {
		hash, index := input.Id().String(), input.Index()
		if positions[hash] == nil {
			positions[hash] = make(map[uint32]int)
		}
		if _, exists := positions[hash][index]; exists {
			return nil, errors.New("duplicate spending input")
		}
		positions[hash][index] = i
	}

	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	group, lookupCtx := errgroup.WithContext(ctx)
	// Bound fan-out for transactions that consolidate many UTxOs.
	group.SetLimit(4)
	resolved := make([]ledger.TransactionOutput, len(inputs))
	for hash, indexes := range positions {
		if lookupCtx.Err() != nil {
			break
		}
		group.Go(func() error {
			outputs, err := blockfrostOutputs(lookupCtx, base, hash)
			if err != nil {
				return err
			}
			for index, pos := range indexes {
				out, ok := outputs[index]
				if !ok {
					return errors.New("missing spending input")
				}
				parsed, err := out.parse()
				if err != nil {
					return err
				}
				// Each position belongs to exactly one parent.
				resolved[pos] = parsed
			}
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return resolved, nil
}

func blockfrostOutputs(ctx context.Context, base, hash string) (map[uint32]spentOutput, error) {
	endpoint, err := url.JoinPath(base, "txs", hash, "utxos")
	if err != nil {
		return nil, err
	}
	var result struct {
		Hash    string        `json:"hash"`
		Outputs []spentOutput `json:"outputs"`
	}
	client := &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if err := fetchInputJSON(ctx, client, endpoint, &result); err != nil {
		return nil, err
	}
	if result.Hash != hash {
		return nil, errors.New("input response transaction mismatch")
	}
	outputs := make(map[uint32]spentOutput, len(result.Outputs))
	for _, out := range result.Outputs {
		if out.Index == nil {
			return nil, errors.New("missing output index")
		}
		if _, exists := outputs[*out.Index]; exists {
			return nil, errors.New("duplicate output index")
		}
		outputs[*out.Index] = out
	}
	return outputs, nil
}

func (out spentOutput) parse() (*ResolvedTransactionOutput, error) {
	addr, err := common.NewAddress(out.Address)
	if err != nil {
		return nil, errors.New("invalid spent output address")
	}
	parsed := &ResolvedTransactionOutput{AddressField: addr}
	assets := map[common.Blake2b224]map[cbor.ByteString]*big.Int{}
	hasADA := false
	for _, value := range out.Amount {
		if value.Unit == "lovelace" {
			if hasADA {
				return nil, errors.New("duplicate lovelace amount")
			}
			parsed.AmountField, err = strconv.ParseUint(value.Quantity, 10, 64)
			if err != nil {
				return nil, err
			}
			hasADA = true
			continue
		}
		raw, err := hex.DecodeString(value.Unit)
		if err != nil || len(raw) < 28 || len(raw) > 60 {
			return nil, errors.New("invalid asset ID")
		}
		policy, name := common.NewBlake2b224(raw[:28]), cbor.NewByteString(raw[28:])
		if assets[policy] == nil {
			assets[policy] = map[cbor.ByteString]*big.Int{}
		}
		qty, ok := new(big.Int).SetString(value.Quantity, 10)
		if !ok || !qty.IsUint64() || assets[policy][name] != nil {
			return nil, errors.New("invalid asset quantity")
		}
		assets[policy][name] = qty
	}
	if !hasADA {
		return nil, errors.New("spent output has no ADA amount")
	}
	if len(assets) > 0 {
		multi := common.NewMultiAsset(assets)
		parsed.AssetsField = &multi
	}
	return parsed, nil
}
