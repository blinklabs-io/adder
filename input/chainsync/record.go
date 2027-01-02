// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"bytes"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
)

const (
	// RecordVersion identifies the positional CBOR schema used by Record.
	RecordVersion = 1
	// RecordStart marks the current tip before requesting the first block.
	RecordStart = "start"
	// RecordBlock carries one complete block and its available resolved inputs.
	RecordBlock = "block"
	// RecordRollback rewinds the stream to Point.
	RecordRollback = "rollback"
)

// Record is one occurrence in a ChainSync recording. Sequence starts at zero
// and advances even for a rollback or a reapplication of the same block.
// BlockCBOR is always complete. IncludeCBOR governs the derived event JSON.
type Record struct {
	cbor.StructAsArray
	Version        uint
	RecordingID    string
	Sequence       uint64
	NetworkMagic   uint32
	Kind           string
	Point          ocommon.Point
	UnixNano       int64
	BlockType      uint
	BlockCBOR      []byte
	IncludeCBOR    bool
	ResolvedInputs map[uint32][]*ResolvedTransactionOutput
}

// DecodeRecord decodes one complete versioned CBOR envelope. Events checks
// the enclosed block against the recorded point and derives its events.
func DecodeRecord(data []byte) (Record, error) {
	var r Record
	if _, err := cbor.DecodeUntrustedExact(data, &r); err != nil {
		return Record{}, fmt.Errorf("decode ChainSync record: %w", err)
	}
	if err := r.validate(); err != nil {
		return Record{}, err
	}
	return r, nil
}

func validPoint(point ocommon.Point) bool {
	return len(point.Hash) == 32 || (point.Slot == 0 && point.Hash == nil)
}

func (r *Record) validate() error {
	if r.Version != RecordVersion || r.RecordingID == "" || !validPoint(r.Point) {
		return errors.New("invalid ChainSync recording version, ID or point")
	}
	if (r.Sequence == 0) != (r.Kind == RecordStart) {
		return errors.New("only the recording start may have sequence zero")
	}
	switch r.Kind {
	case RecordBlock:
		if len(r.BlockCBOR) == 0 || len(r.Point.Hash) != 32 {
			return errors.New("missing recorded block or hash")
		}
	case RecordStart, RecordRollback:
		if len(r.BlockCBOR) > 0 || len(r.ResolvedInputs) > 0 || r.BlockType != 0 {
			return errors.New("unexpected block data in ChainSync marker")
		}
	default:
		return fmt.Errorf("unknown ChainSync record kind %q", r.Kind)
	}
	return nil
}

// Events reconstructs the ordered events without a node or an input
// resolver. The start marker sets a baseline and emits no events.
func (r *Record) Events() ([]event.Event, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	switch r.Kind {
	case RecordStart:
		return nil, nil
	case RecordRollback:
		return []event.Event{rollbackEvent(r.Point, time.Unix(0, r.UnixNano).UTC())}, nil
	}
	block, err := ledger.NewBlockFromCbor(r.BlockType, r.BlockCBOR, common.VerifyConfig{
		AllowCertifiedBlockInlinedTransactions: true,
	})
	if err != nil {
		return nil, fmt.Errorf("decode recorded block: %w", err)
	}
	if block.SlotNumber() != r.Point.Slot || !bytes.Equal(block.Hash().Bytes(), r.Point.Hash) {
		return nil, errors.New("recorded block does not match its chain point")
	}
	return r.blockEvents(block, r.recordedInputs, r.timestamp)
}

func rollbackEvent(point ocommon.Point, timestamp time.Time) event.Event {
	return event.New(event.TypeRollback, timestamp, nil, event.NewRollbackEvent(point))
}

func (c *ChainSync) liveBlockEvents(blockType uint, block ledger.Block) ([]event.Event, error) {
	r := Record{
		Kind: RecordBlock, BlockType: blockType, NetworkMagic: c.networkMagic,
		IncludeCBOR: c.includeCbor,
	}
	if c.recorder != nil {
		r.Point = ocommon.NewPoint(block.SlotNumber(), block.Hash().Bytes())
		r.BlockCBOR = block.Cbor()
		r.UnixNano = time.Now().UnixNano()
	}
	timestamp := time.Now
	if c.recorder != nil {
		timestamp = r.timestamp
	}
	events, err := r.blockEvents(block, func(idx uint32, tx ledger.Transaction) ([]ledger.TransactionOutput, error) {
		return r.liveInputs(idx, tx, c)
	}, timestamp)
	if err != nil {
		return nil, err
	}
	if c.recorder != nil {
		if err := c.record(r); err != nil {
			return nil, err
		}
	}
	return events, nil
}

// A live resolver returns the exact inputs used to construct the transaction
// event. On replay only the recorded copies are available.
func (r *Record) liveInputs(idx uint32, tx ledger.Transaction, live *ChainSync) ([]ledger.TransactionOutput, error) {
	resolved, err := resolveTransactionInputs(tx, live)
	if err != nil {
		slog.Error("failed to resolve transaction inputs, emitting without resolved inputs", "err", err)
		return nil, nil
	}
	if live.recorder != nil && len(resolved) > 0 {
		if r.ResolvedInputs == nil {
			r.ResolvedInputs = make(map[uint32][]*ResolvedTransactionOutput)
		}
		outputs := make([]*ResolvedTransactionOutput, len(resolved))
		for j, output := range resolved {
			res, ok := output.(*ResolvedTransactionOutput)
			if !ok || res == nil {
				return nil, errors.New("unexpected resolved output type")
			}
			outputs[j] = res
		}
		r.ResolvedInputs[idx] = outputs
	}
	return resolved, nil
}

func (r *Record) recordedInputs(idx uint32, tx ledger.Transaction) ([]ledger.TransactionOutput, error) {
	resolved, ok := r.ResolvedInputs[idx]
	if !ok {
		return nil, nil
	}
	if len(resolved) != len(tx.Inputs()) {
		return nil, errors.New("invalid recorded transaction input count")
	}
	inputs := make([]ledger.TransactionOutput, len(resolved))
	for j, output := range resolved {
		if output == nil {
			return nil, errors.New("nil recorded transaction input")
		}
		inputs[j] = output
	}
	return inputs, nil
}

func (r *Record) timestamp() time.Time { return time.Unix(0, r.UnixNano).UTC() }

func (r *Record) blockEvents(
	block ledger.Block,
	resolve func(uint32, ledger.Transaction) ([]ledger.TransactionOutput, error),
	timestamp func() time.Time,
) ([]event.Event, error) {
	txs := block.Transactions()
	for idx := range r.ResolvedInputs {
		if uint64(idx) >= uint64(len(txs)) {
			return nil, errors.New("invalid recorded transaction index")
		}
	}
	events := make([]event.Event, 0, 1+len(txs))
	events = append(events, event.New(
		event.TypeBlock, timestamp(), event.NewBlockContext(block, r.NetworkMagic),
		event.NewBlockEvent(block, r.IncludeCBOR),
	))
	for i, tx := range txs {
		if i > math.MaxUint32 {
			return nil, errors.New("invalid number of transactions")
		}
		idx := uint32(i)
		inputs, err := resolve(idx, tx)
		if err != nil {
			return nil, err
		}
		events = append(events, event.New(
			event.TypeTransaction, timestamp(),
			event.NewTransactionContext(block, tx, idx, r.NetworkMagic),
			event.NewTransactionEvent(block, tx, r.IncludeCBOR, inputs),
		))
		if event.HasGovernanceData(tx) {
			events = append(events, event.New(
				event.TypeGovernance, timestamp(),
				event.NewGovernanceContext(block, tx, idx, r.NetworkMagic),
				event.NewGovernanceEvent(block, tx, r.IncludeCBOR),
			))
		}
		if certs := event.ExtractDRepCertificates(tx); len(certs) > 0 {
			ctx := event.NewGovernanceContext(block, tx, idx, r.NetworkMagic)
			for _, cert := range certs {
				if typ, ok := event.DRepEventType(cert.CertificateType); ok {
					events = append(events, event.New(typ, timestamp(), ctx, event.NewDRepCertificateEvent(block, cert)))
				}
			}
		}
	}
	return events, nil
}
