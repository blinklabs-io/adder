// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package event

import (
	"encoding/json"
	"errors"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// Credentials, DReps and anchors marshal as objects, but their ledger
// UnmarshalJSON methods expect strings for those same fields.
func decodePublishedCertificate(data json.RawMessage) (ledger.Certificate, error) {
	type credential struct {
		Type *uint              `json:"CredType"`
		Hash *common.Blake2b224 `json:"Credential"`
	}
	type drep struct {
		Type       *int   `json:"Type"`
		Credential []byte `json:"Credential"`
	}
	type anchor struct {
		URL  string `json:"Url"`
		Hash []byte `json:"DataHash"`
	}
	var w struct {
		Kind           *common.CertificateType `json:"certType"`
		Stake          *credential             `json:"StakeCredential"`
		Cold           *credential             `json:"ColdCredential"`
		Hot            *credential             `json:"HotCredential"`
		DRepCredential *credential             `json:"DrepCredential"`
		DRep           *drep                   `json:"Drep"`
		Anchor         *anchor                 `json:"Anchor"`
		Pool           *common.PoolKeyHash     `json:"PoolKeyHash"`
		Epoch          *uint64                 `json:"Epoch"`
		Amount         *uint64                 `json:"Amount"`
	}
	if err := json.Unmarshal(data, &w); err != nil {
		return nil, err
	}
	if w.Kind == nil {
		return nil, errors.New("missing certType")
	}

	for _, c := range []*credential{w.Stake, w.Hot, w.Cold, w.DRepCredential} {
		if c != nil && (c.Type == nil || *c.Type > common.CredentialTypeScriptHash || c.Hash == nil) {
			return nil, errors.New("invalid certificate credential")
		}
	}
	cred := func(c *credential) common.Credential {
		return common.Credential{CredType: *c.Type, Credential: *c.Hash}
	}
	var target common.Drep
	if w.DRep != nil {
		if w.DRep.Type == nil {
			return nil, errors.New("missing DRep type")
		}
		target = common.Drep{Type: *w.DRep.Type, Credential: w.DRep.Credential}
		switch target.Type {
		case common.DrepTypeAddrKeyHash, common.DrepTypeScriptHash:
			if len(target.Credential) != common.Blake2b224Size {
				return nil, errors.New("invalid DRep credential")
			}
		case common.DrepTypeAbstain, common.DrepTypeNoConfidence:
			if len(target.Credential) != 0 {
				return nil, errors.New("unexpected DRep credential")
			}
		default:
			return nil, errors.New("invalid DRep type")
		}
	}
	var gov *common.GovAnchor
	if w.Anchor != nil {
		if len(w.Anchor.Hash) != common.Blake2b256Size {
			return nil, errors.New("invalid anchor hash")
		}
		gov = &common.GovAnchor{Url: w.Anchor.URL, DataHash: [32]byte(w.Anchor.Hash)}
	}

	kind := *w.Kind
	tag := uint(kind)
	// UTxO RPC pool certificates leave CertType at zero. A genuine stake
	// registration never carries PoolKeyHash.
	if kind == common.CertificateTypeStakeRegistration && w.Pool != nil {
		kind = common.CertificateTypeStakeDelegation
		if w.Epoch != nil {
			kind = common.CertificateTypePoolRetirement
		}
	}
	var amount uint64
	if slices.Contains([]common.CertificateType{
		common.CertificateTypeRegistration, common.CertificateTypeDeregistration,
		common.CertificateTypeStakeRegistrationDelegation,
		common.CertificateTypeVoteRegistrationDelegation,
		common.CertificateTypeStakeVoteRegistrationDelegation,
		common.CertificateTypeRegistrationDrep, common.CertificateTypeDeregistrationDrep,
	}, kind) {
		if w.Amount == nil {
			return nil, errors.New("missing Amount")
		}
		amount = *w.Amount
	}
	var cert ledger.Certificate
	switch kind {
	case common.CertificateTypeStakeRegistration:
		if w.Stake == nil {
			return nil, errors.New("missing stake credential")
		}
		return &common.StakeRegistrationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
		}, nil
	case common.CertificateTypeStakeDeregistration:
		if w.Stake == nil {
			return nil, errors.New("missing stake credential")
		}
		return &common.StakeDeregistrationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
		}, nil
	case common.CertificateTypeStakeDelegation:
		if w.Pool == nil {
			return nil, errors.New("missing pool key hash")
		}
		if *w.Kind == common.CertificateTypeStakeDelegation && w.Stake == nil {
			return nil, errors.New("missing stake credential")
		}
		c := &common.StakeDelegationCertificate{CertType: tag, PoolKeyHash: *w.Pool}
		if w.Stake != nil {
			value := cred(w.Stake)
			c.StakeCredential = &value
		}
		return c, nil
	case common.CertificateTypePoolRegistration:
		return decodePublishedPool(data)
	case common.CertificateTypePoolRetirement:
		if w.Pool == nil {
			return nil, errors.New("missing pool key hash")
		}
		if w.Epoch == nil {
			return nil, errors.New("missing Epoch")
		}
		cert = &common.PoolRetirementCertificate{}
	case common.CertificateTypeGenesisKeyDelegation:
		cert = &common.GenesisKeyDelegationCertificate{}
	case common.CertificateTypeMoveInstantaneousRewards:
		cert = &common.MoveInstantaneousRewardsCertificate{}
	case common.CertificateTypeRegistration:
		if w.Stake == nil {
			return nil, errors.New("missing stake credential")
		}
		return &common.RegistrationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
			Amount:          amount,
		}, nil
	case common.CertificateTypeDeregistration:
		if w.Stake == nil {
			return nil, errors.New("missing stake credential")
		}
		return &common.DeregistrationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
			Amount:          amount,
		}, nil
	case common.CertificateTypeVoteDelegation:
		if w.Stake == nil || w.DRep == nil {
			return nil, errors.New("missing stake credential or DRep")
		}
		return &common.VoteDelegationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
			Drep:            target,
		}, nil
	case common.CertificateTypeStakeVoteDelegation:
		if w.Stake == nil || w.Pool == nil || w.DRep == nil {
			return nil, errors.New("missing stake credential, pool key hash or DRep")
		}
		return &common.StakeVoteDelegationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
			Drep:            target,
			PoolKeyHash:     *w.Pool,
		}, nil
	case common.CertificateTypeStakeRegistrationDelegation:
		if w.Stake == nil || w.Pool == nil {
			return nil, errors.New("missing stake credential or pool key hash")
		}
		return &common.StakeRegistrationDelegationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
			PoolKeyHash:     *w.Pool,
			Amount:          amount,
		}, nil
	case common.CertificateTypeVoteRegistrationDelegation:
		if w.Stake == nil || w.DRep == nil {
			return nil, errors.New("missing stake credential or DRep")
		}
		return &common.VoteRegistrationDelegationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
			Drep:            target,
			Amount:          amount,
		}, nil
	case common.CertificateTypeStakeVoteRegistrationDelegation:
		if w.Stake == nil || w.Pool == nil || w.DRep == nil {
			return nil, errors.New("missing stake credential, pool key hash or DRep")
		}
		return &common.StakeVoteRegistrationDelegationCertificate{
			CertType:        tag,
			StakeCredential: cred(w.Stake),
			Drep:            target,
			PoolKeyHash:     *w.Pool,
			Amount:          amount,
		}, nil
	case common.CertificateTypeAuthCommitteeHot:
		if w.Cold == nil || w.Hot == nil {
			return nil, errors.New("missing committee credential")
		}
		return &common.AuthCommitteeHotCertificate{
			CertType:       tag,
			ColdCredential: cred(w.Cold),
			HotCredential:  cred(w.Hot),
		}, nil
	case common.CertificateTypeResignCommitteeCold:
		if w.Cold == nil {
			return nil, errors.New("missing committee credential")
		}
		return &common.ResignCommitteeColdCertificate{
			CertType:       tag,
			ColdCredential: cred(w.Cold),
			Anchor:         gov,
		}, nil
	case common.CertificateTypeRegistrationDrep:
		if w.DRepCredential == nil {
			return nil, errors.New("missing DRep credential")
		}
		return &common.RegistrationDrepCertificate{
			CertType:       tag,
			DrepCredential: cred(w.DRepCredential),
			Amount:         amount,
			Anchor:         gov,
		}, nil
	case common.CertificateTypeDeregistrationDrep:
		if w.DRepCredential == nil {
			return nil, errors.New("missing DRep credential")
		}
		return &common.DeregistrationDrepCertificate{
			CertType:       tag,
			DrepCredential: cred(w.DRepCredential),
			Amount:         amount,
		}, nil
	case common.CertificateTypeUpdateDrep:
		if w.DRepCredential == nil {
			return nil, errors.New("missing DRep credential")
		}
		return &common.UpdateDrepCertificate{
			CertType:       tag,
			DrepCredential: cred(w.DRepCredential),
			Anchor:         gov,
		}, nil
	default:
		return nil, errors.New("unsupported certType")
	}
	if err := json.Unmarshal(data, cert); err != nil {
		return nil, err
	}
	return cert, nil
}

// Pool margins are published as rational strings. The ledger JSON reader
// expects a number or a numerator/denominator object instead.
func decodePublishedPool(data []byte) (ledger.Certificate, error) {
	type pool common.PoolRegistrationCertificate
	var wire struct {
		pool
		Margin   string              `json:"margin"`
		Operator *common.PoolKeyHash `json:"operator"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return nil, err
	}
	n, d, ok := strings.Cut(wire.Margin, "/")
	if !ok {
		d = "1"
	}
	num, errN := strconv.ParseUint(n, 10, 64)
	den, errD := strconv.ParseUint(d, 10, 64)
	if errN != nil || errD != nil || den == 0 || num > den {
		return nil, errors.New("invalid pool margin")
	}
	if wire.Operator == nil {
		return nil, errors.New("missing pool operator")
	}
	cert := common.PoolRegistrationCertificate(wire.pool)
	cert.Operator = *wire.Operator
	cert.Margin.Rat = new(big.Rat).SetFrac(new(big.Int).SetUint64(num), new(big.Int).SetUint64(den))
	return &cert, nil
}
