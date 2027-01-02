// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package event

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/babbage"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/mary"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
)

// DecodePublished decodes transaction and rollback JSON for typed matching.
// Other event types return an error. Resolved inputs are available only when
// published. The full ledger transaction requires transactionCbor.
func DecodePublished(data []byte) (Event, error) {
	var wire struct {
		Type      string           `json:"type"`
		Timestamp *time.Time       `json:"timestamp"`
		Context   *json.RawMessage `json:"context"`
		Payload   *json.RawMessage `json:"payload"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return Event{}, fmt.Errorf("published event: %w", err)
	}
	if wire.Timestamp == nil || wire.Type == "" || wire.Payload == nil {
		return Event{}, errors.New("published event requires timestamp, type and payload")
	}
	switch wire.Type {
	case TypeTransaction:
		tx, err := decodePublishedTransaction(*wire.Payload)
		if err != nil {
			return Event{}, fmt.Errorf("transaction payload: %w", err)
		}
		result := New(wire.Type, *wire.Timestamp, nil, tx)
		if wire.Context != nil {
			var ctx TransactionContext
			if err := json.Unmarshal(*wire.Context, &ctx); err != nil {
				return Event{}, fmt.Errorf("transaction context: %w", err)
			}
			if tx.Transaction != nil && ctx.TransactionHash != tx.Transaction.Hash().String() {
				return Event{}, errors.New("transactionCbor does not match transactionHash")
			}
			result.Context = ctx
		}
		return result, nil
	case TypeRollback:
		var point struct {
			BlockHash  *string `json:"blockHash"`
			SlotNumber *uint64 `json:"slotNumber"`
		}
		if err := json.Unmarshal(*wire.Payload, &point); err != nil {
			return Event{}, fmt.Errorf("rollback payload: %w", err)
		}
		// A missing point must never turn into a rollback to genesis.
		if point.BlockHash == nil || point.SlotNumber == nil {
			return Event{}, errors.New("rollback requires blockHash and slotNumber")
		}
		if *point.BlockHash != "" || *point.SlotNumber != 0 {
			var hash common.Blake2b256
			if err := hash.UnmarshalText([]byte(*point.BlockHash)); err != nil {
				return Event{}, fmt.Errorf("rollback blockHash: %w", err)
			}
		}
		return New(wire.Type, *wire.Timestamp, nil, RollbackEvent{
			BlockHash:  *point.BlockHash,
			SlotNumber: *point.SlotNumber,
		}), nil
	default:
		return Event{}, errors.New("unsupported published event type")
	}
}

func decodePublishedTransaction(data []byte) (TransactionEvent, error) {
	var wire struct {
		BlockHash       *string           `json:"blockHash"`
		TransactionCBOR string            `json:"transactionCbor"`
		Withdrawals     map[string]uint64 `json:"withdrawals"`
		Metadata        json.RawMessage   `json:"metadata"`
		Certificates    []json.RawMessage `json:"certificates"`
		Inputs          json.RawMessage   `json:"inputs"`
		ReferenceInputs json.RawMessage   `json:"referenceInputs"`
		Outputs         json.RawMessage   `json:"outputs"`
		ResolvedInputs  json.RawMessage   `json:"resolvedInputs"`
		Fee             *uint64           `json:"fee"`
		TTL             uint64            `json:"ttl"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return TransactionEvent{}, err
	}
	if wire.BlockHash == nil || wire.Fee == nil || wire.Inputs == nil || wire.Outputs == nil {
		return TransactionEvent{}, errors.New("transaction requires blockHash, fee, inputs and outputs")
	}
	if *wire.BlockHash != "" {
		var hash common.Blake2b256
		if err := hash.UnmarshalText([]byte(*wire.BlockHash)); err != nil {
			return TransactionEvent{}, fmt.Errorf("blockHash: %w", err)
		}
	}
	var tx TransactionEvent
	var err error
	if wire.TransactionCBOR != "" {
		raw, err := hex.DecodeString(wire.TransactionCBOR)
		if err != nil {
			return TransactionEvent{}, fmt.Errorf("transactionCbor: %w", err)
		}
		era, err := ledger.DetermineTransactionType(raw)
		if err != nil {
			return TransactionEvent{}, fmt.Errorf("transactionCbor type: %w", err)
		}
		native, err := ledger.NewTransactionFromCbor(era, raw)
		if err != nil {
			return TransactionEvent{}, fmt.Errorf("transactionCbor: %w", err)
		}
		tx = NewTransactionEventFromTx(native, true)
	} else {
		tx.Fee = *wire.Fee
		tx.TTL = wire.TTL
		tx.Withdrawals = wire.Withdrawals
		tx.MetadataJSON = wire.Metadata
		tx.Inputs, err = decodePublishedInputs(wire.Inputs)
		if err != nil {
			return TransactionEvent{}, fmt.Errorf("inputs: %w", err)
		}
		tx.ReferenceInputs, err = decodePublishedInputs(wire.ReferenceInputs)
		if err != nil {
			return TransactionEvent{}, fmt.Errorf("referenceInputs: %w", err)
		}
		tx.Outputs, err = decodePublishedOutputs(wire.Outputs)
		if err != nil {
			return TransactionEvent{}, fmt.Errorf("outputs: %w", err)
		}
		for i, cert := range wire.Certificates {
			decoded, err := decodePublishedCertificate(cert)
			if err != nil {
				return TransactionEvent{}, fmt.Errorf("certificates[%d]: %w", i, err)
			}
			tx.Certificates = append(tx.Certificates, decoded)
		}
	}
	tx.BlockHash = *wire.BlockHash
	tx.ResolvedInputs, err = decodePublishedOutputs(wire.ResolvedInputs)
	if err != nil {
		return TransactionEvent{}, fmt.Errorf("resolvedInputs: %w", err)
	}
	if len(tx.ResolvedInputs) > len(tx.Inputs) {
		return TransactionEvent{}, errors.New("more resolvedInputs than inputs")
	}
	return tx, nil
}

func decodePublishedInputs(data json.RawMessage) ([]ledger.TransactionInput, error) {
	if data == nil {
		return nil, nil
	}
	var refs []string
	if err := json.Unmarshal(data, &refs); err != nil {
		return nil, err
	}
	if refs == nil {
		return nil, nil
	}
	result := make([]ledger.TransactionInput, len(refs))
	for i, ref := range refs {
		hash, index, ok := strings.Cut(ref, "#")
		if !ok {
			return nil, fmt.Errorf("input %d requires transaction hash and index", i)
		}
		n, err := strconv.ParseUint(index, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("input %d index: %w", i, err)
		}
		var id common.Blake2b256
		if err := id.UnmarshalText([]byte(hash)); err != nil {
			return nil, fmt.Errorf("input %d hash: %w", i, err)
		}
		result[i] = shelley.ShelleyTransactionInput{TxId: id, OutputIndex: uint32(n)}
	}
	return result, nil
}

// An absent nameHex must not become a match for a valid empty asset name.
type publishedAsset struct {
	PolicyID *common.Blake2b224 `json:"policyId"`
	NameHex  *string            `json:"nameHex"`
	Amount   string             `json:"amount"`
}

func decodePublishedAssets(entries []publishedAsset) (*common.MultiAsset[common.MultiAssetTypeOutput], error) {
	if entries == nil {
		return nil, nil
	}
	values := make(map[common.Blake2b224]map[cbor.ByteString]common.MultiAssetTypeOutput)
	for i, entry := range entries {
		if entry.PolicyID == nil || entry.NameHex == nil {
			return nil, fmt.Errorf("asset %d requires policyId and nameHex", i)
		}
		name, err := hex.DecodeString(*entry.NameHex)
		if err != nil {
			return nil, fmt.Errorf("asset %d nameHex: %w", i, err)
		}
		amount, err := strconv.ParseUint(entry.Amount, 10, 64)
		if err != nil || amount == 0 {
			return nil, fmt.Errorf("asset %d requires a positive uint64 quantity", i)
		}
		assets := values[*entry.PolicyID]
		if assets == nil {
			assets = make(map[cbor.ByteString]common.MultiAssetTypeOutput)
			values[*entry.PolicyID] = assets
		}
		key := cbor.NewByteString(name)
		if _, exists := assets[key]; exists {
			return nil, fmt.Errorf("asset %d repeats a policy and name", i)
		}
		assets[key] = new(big.Int).SetUint64(amount)
	}
	result := common.NewMultiAsset(values)
	return &result, nil
}

func decodePublishedOutputs(data json.RawMessage) ([]ledger.TransactionOutput, error) {
	if data == nil {
		return nil, nil
	}
	var outputs []struct {
		Address   *common.Address    `json:"address"`
		Amount    *uint64            `json:"amount"`
		Assets    []publishedAsset   `json:"assets"`
		Datum     *common.Datum      `json:"datum"`
		DatumHash *common.Blake2b256 `json:"datumHash"`
	}
	if err := json.Unmarshal(data, &outputs); err != nil {
		return nil, err
	}
	if outputs == nil {
		return nil, nil
	}
	result := make([]ledger.TransactionOutput, len(outputs))
	for i, out := range outputs {
		if out.Address == nil || out.Amount == nil {
			return nil, fmt.Errorf("output %d requires address and amount", i)
		}
		assets, err := decodePublishedAssets(out.Assets)
		if err != nil {
			return nil, fmt.Errorf("output %d assets: %w", i, err)
		}
		decoded := &babbage.BabbageTransactionOutput{
			OutputAddress: *out.Address,
			OutputAmount:  mary.MaryTransactionOutputValue{Amount: *out.Amount, Assets: assets},
		}
		if out.Datum != nil || out.DatumHash != nil {
			if out.Datum != nil && out.DatumHash != nil {
				return nil, fmt.Errorf("output %d has both datum and datumHash", i)
			}
			option := []any{babbage.DatumOptionTypeHash, out.DatumHash}
			if out.Datum != nil {
				option = []any{babbage.DatumOptionTypeData, cbor.Tag{Number: cbor.CborTagCbor, Content: out.Datum.Cbor()}}
			}
			raw, err := cbor.Encode(option)
			if err != nil {
				return nil, fmt.Errorf("output %d datum: %w", i, err)
			}
			decoded.DatumOption = &babbage.BabbageTransactionOutputDatumOption{}
			if err := decoded.DatumOption.UnmarshalCBOR(raw); err != nil {
				return nil, fmt.Errorf("output %d datum: %w", i, err)
			}
		}
		result[i] = decoded
	}
	return result, nil
}
