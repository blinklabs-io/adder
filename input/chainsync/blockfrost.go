// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

type inputValue struct {
	Unit     string `json:"unit"`
	Quantity string `json:"quantity"`
}
type spentOutput struct {
	Hash       string       `json:"tx_hash"`
	Index      uint32       `json:"output_index"`
	Address    string       `json:"address"`
	Amount     []inputValue `json:"amount"`
	Reference  bool         `json:"reference"`
	Collateral bool         `json:"collateral"`
}

// Only a complete set of spending inputs can distinguish receipt from change.
// An indexer can return references and collateral too, in a different order.
func resolveBlockfrost(ctx context.Context, base, hash string, inputs []ledger.TransactionInput) ([]ledger.TransactionOutput, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	endpoint, err := url.JoinPath(base, "txs", hash, "utxos")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	client := http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	// #nosec G704 -- only operator configuration and a ledger transaction hash form this URL.
	res, err := client.Do(req)
	if err != nil {
		// url.Error includes the configured endpoint, which can contain private paths.
		var requestErr *url.Error
		if errors.As(err, &requestErr) {
			err = requestErr.Err
		}
		return nil, fmt.Errorf("transaction input lookup failed: %w", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("input lookup HTTP %d", res.StatusCode)
	}
	const limit = 4 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if err != nil {
		return nil, fmt.Errorf("read input response: %w", err)
	}
	if len(data) > limit {
		return nil, errors.New("invalid input response size")
	}
	var result struct {
		Hash   string        `json:"hash"`
		Inputs []spentOutput `json:"inputs"`
	}
	if err = json.Unmarshal(data, &result); err != nil {
		return nil, fmt.Errorf("decode input response: %w", err)
	}
	if result.Hash != hash {
		return nil, errors.New("input response transaction mismatch")
	}
	type ref struct {
		hash  string
		index uint32
	}
	byRef := make(map[ref]spentOutput, len(inputs))
	for _, out := range result.Inputs {
		if out.Reference || out.Collateral {
			continue
		}
		key := ref{out.Hash, out.Index}
		if _, exists := byRef[key]; exists {
			return nil, errors.New("duplicate input")
		}
		byRef[key] = out
	}
	if len(byRef) != len(inputs) {
		return nil, errors.New("unexpected spending input count")
	}
	resolved := make([]ledger.TransactionOutput, 0, len(inputs))
	for _, input := range inputs {
		key := ref{input.Id().String(), input.Index()}
		out, ok := byRef[key]
		if !ok {
			return nil, errors.New("missing spending input")
		}
		delete(byRef, key)
		parsed, err := out.parse()
		if err != nil {
			return nil, err
		}
		resolved = append(resolved, parsed)
	}
	return resolved, nil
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
