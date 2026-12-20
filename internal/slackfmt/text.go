// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

// Package slackfmt shares Slack text without registering another output plugin.
package slackfmt

import (
	"errors"
	"fmt"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/txfmt"
)

// Text renders one Cardano event for a Slack incoming webhook.
func Text(evt event.Event) (string, error) {
	switch evt.Type {
	case event.TypeBlock:
		payload, ok := evt.Payload.(event.BlockEvent)
		ctx, ctxOK := evt.Context.(event.BlockContext)
		if !ok || !ctxOK {
			return "", errors.New("invalid block event for Slack output")
		}
		era := ctx.Era
		if era != "" {
			era = ", " + era
		}
		return fmt.Sprintf("Cardano block #%d (slot %d%s)\nHash: %s\nTransactions: %d",
			ctx.BlockNumber, ctx.SlotNumber, era, payload.BlockHash, payload.TransactionCount), nil
	case event.TypeTransaction:
		payload, ok := evt.Payload.(event.TransactionEvent)
		ctx, ctxOK := evt.Context.(event.TransactionContext)
		if !ok || !ctxOK {
			return "", errors.New("invalid transaction event for Slack output")
		}
		if labels, addresses := evt.MatchedFilters(); labels != "" {
			text, err := transactionText(ctx, payload, labels, addresses)
			if !errors.Is(err, txfmt.ErrUnknownNetwork) {
				return text, err
			}
		}
		return fmt.Sprintf("Cardano transaction %s (block %d, slot %d)\nFee: %d lovelace",
			ctx.TransactionHash, ctx.BlockNumber, ctx.SlotNumber, payload.Fee), nil
	case event.TypeRollback:
		payload, ok := evt.Payload.(event.RollbackEvent)
		if !ok {
			return "", errors.New("invalid rollback event for Slack output")
		}
		if payload.BlockHash == "" {
			return fmt.Sprintf("Cardano rollback to slot %d", payload.SlotNumber), nil
		}
		return fmt.Sprintf("Cardano rollback to slot %d\nHash: %s", payload.SlotNumber, payload.BlockHash), nil
	case event.TypeGovernance:
		payload, ok := evt.Payload.(event.GovernanceEvent)
		ctx, ctxOK := evt.Context.(event.GovernanceContext)
		if !ok || !ctxOK {
			return "", errors.New("invalid governance event for Slack output")
		}
		return fmt.Sprintf("Cardano governance event in transaction %s (slot %d)\nProposals: %d; votes: %d; DRep certificates: %d",
			ctx.TransactionHash, ctx.SlotNumber, len(payload.ProposalProcedures), len(payload.VotingProcedures), len(payload.DRepCertificates)), nil
	case event.TypeDRepRegistration, event.TypeDRepUpdate, event.TypeDRepRetirement:
		payload, ok := evt.Payload.(event.DRepCertificateEvent)
		ctx, ctxOK := evt.Context.(event.GovernanceContext)
		if !ok || !ctxOK {
			return "", errors.New("invalid DRep event for Slack output")
		}
		return fmt.Sprintf("Cardano DRep %s: %s (transaction %s, slot %d)",
			payload.Certificate.CertificateType, payload.Certificate.DRepId,
			ctx.TransactionHash, ctx.SlotNumber), nil
	default:
		return "", fmt.Errorf("unsupported Slack event type %q", evt.Type)
	}
}
