// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package event_test

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/filter/cardano"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/blinklabs-io/gouroboros/ledger/mary"
	"github.com/blinklabs-io/gouroboros/ledger/shelley"
	"github.com/blinklabs-io/gouroboros/protocol/blockfetch"
	ocommon "github.com/blinklabs-io/gouroboros/protocol/common"
	"github.com/stretchr/testify/require"
)

func TestPublishedTransactionWireShape(t *testing.T) {
	original := event.TransactionEvent{BlockHash: "", Fee: 10, Metadata: common.MetaText{Value: "payload"}}
	wire, err := json.Marshal(original)
	require.NoError(t, err)
	require.Equal(t, `{"metadata":{"Value":"payload"},"blockHash":"","outputs":null,"inputs":null,"fee":10}`, string(wire))
}

func TestDecodePublishedTransaction(t *testing.T) {
	const payment = "addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3jcu5d8ps7zex2k2xt3uqxgjqnnj83ws8lhrn648jjxtwq2ytjqp"
	const resolved = "addr_test1wq5yehcpw4e3r32rltrww40e6ezdckr9v9l0ehptsxeynlg630pts"
	addr, err := ledger.NewAddress(payment)
	require.NoError(t, err)
	spentAddr, err := ledger.NewAddress(resolved)
	require.NoError(t, err)
	policy := common.Blake2b224Hash([]byte("policy"))
	name := []byte{0xff, 0, 1}
	assets := common.NewMultiAsset(map[common.Blake2b224]map[cbor.ByteString]common.MultiAssetTypeOutput{
		policy: {cbor.NewByteString(name): big.NewInt(42)},
	})
	in, err := shelley.NewShelleyTransactionInput(strings.Repeat("12", 32), 3)
	require.NoError(t, err)
	payload := event.TransactionEvent{
		BlockHash:       strings.Repeat("ab", 32),
		Fee:             400,
		TTL:             550,
		Inputs:          []ledger.TransactionInput{in},
		ReferenceInputs: []ledger.TransactionInput{in},
		Outputs: []ledger.TransactionOutput{&shelley.ShelleyTransactionOutput{
			OutputAddress: addr, OutputAmount: math.MaxUint64,
		}},
		ResolvedInputs: []ledger.TransactionOutput{&mary.MaryTransactionOutput{
			OutputAddress: spentAddr, OutputAmount: mary.MaryTransactionOutputValue{Amount: 1, Assets: &assets},
		}},
	}
	ctx := event.TransactionContext{TransactionHash: strings.Repeat("cd", 32), BlockNumber: 42, SlotNumber: math.MaxUint64, TransactionIdx: 2, NetworkMagic: 1}
	evt := event.New(event.TypeTransaction, time.Now().UTC(), ctx, payload)
	wire, err := json.Marshal(evt)
	require.NoError(t, err)
	require.NotContains(t, string(wire), "transactionCbor")
	var generic event.Event
	require.NoError(t, json.Unmarshal(wire, &generic))
	got, err := event.DecodePublished(wire)
	require.NoError(t, err)
	require.Equal(t, evt.Timestamp, got.Timestamp)
	require.Equal(t, ctx, got.Context)
	require.IsType(t, event.TransactionEvent{}, got.Payload)
	tx := got.Payload.(event.TransactionEvent)
	require.Len(t, tx.Outputs, 1)
	require.Len(t, tx.Inputs, 1)
	require.Len(t, tx.ReferenceInputs, 1)
	require.Len(t, tx.ResolvedInputs, 1)
	require.Equal(t, uint64(math.MaxUint64), tx.Outputs[0].Amount().Uint64())
	require.Equal(t, in.String(), tx.Inputs[0].String())
	require.Equal(t, in.String(), tx.ReferenceInputs[0].String())
	require.Equal(t, [][]byte{name}, tx.ResolvedInputs[0].Assets().Assets(policy))
	roundTrip, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, string(wire), string(roundTrip))

	for _, tt := range []struct {
		name     string
		criteria cardano.Criteria
		want     bool
	}{
		{"output address", cardano.Criteria{Addresses: []string{payment}}, true},
		{"spent address", cardano.Criteria{Addresses: []string{resolved}}, true},
		{"spent policy", cardano.Criteria{Policies: []string{policy.String()}}, true},
		{"asset bytes", cardano.Criteria{AssetFingerprints: []string{ledger.NewAssetFingerprint(policy.Bytes(), name).String()}}, true},
		{"unrelated policy", cardano.Criteria{Policies: []string{strings.Repeat("00", 28)}}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			match, err := cardano.Compile(event.TypeTransaction, tt.criteria)
			require.NoError(t, err)
			require.Equal(t, tt.want, match.Match(evt))
			require.False(t, match.Match(generic))
			require.Equal(t, tt.want, match.Match(got))
		})
	}
}

func decodeAssetRecord(entries ...string) (event.Event, error) {
	const record = `{
		"timestamp":"2026-01-02T03:04:05Z","type":"input.transaction",
		"payload":{"blockHash":"","fee":1,"inputs":[],"outputs":[{
			"address":"addr_test1wq5yehcpw4e3r32rltrww40e6ezdckr9v9l0ehptsxeynlg630pts",
			"amount":1,"assets":[%s]
		}]}
	}`
	return event.DecodePublished([]byte(fmt.Sprintf(record, strings.Join(entries, ","))))
}

func TestPublishedAssetName(t *testing.T) {
	policy := bytes.Repeat([]byte{0xab}, 28)
	for _, tc := range []struct {
		name, field string
		valid       bool
	}{
		{"missing", "", false},
		{"null", `,"nameHex":null`, false},
		{"empty", `,"nameHex":""`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			entry := fmt.Sprintf(`{"policyId":"%x","amount":"1"%s}`, policy, tc.field)
			got, err := decodeAssetRecord(entry)
			if !tc.valid {
				require.ErrorContains(t, err, "nameHex")
				require.Zero(t, got)
				return
			}
			require.NoError(t, err)
			// An explicitly empty asset name has a valid fingerprint.
			match, err := cardano.Compile(event.TypeTransaction, cardano.Criteria{
				AssetFingerprints: []string{ledger.NewAssetFingerprint(policy, nil).String()},
			})
			require.NoError(t, err)
			require.True(t, match.Match(got))
		})
	}
}

func TestPublishedAssetQuantities(t *testing.T) {
	const asset = `{"policyId":"%s","nameHex":"%s","amount":"%s"}`
	first, second := common.Blake2b224{1}, common.Blake2b224{2}
	one := fmt.Sprintf(asset, first, "ff", "18446744073709551615")
	two := fmt.Sprintf(asset, first, "00", "2")
	three := fmt.Sprintf(asset, second, "ff", "3")
	got, err := decodeAssetRecord(one, two, three)
	require.NoError(t, err)
	out := got.Payload.(event.TransactionEvent).Outputs
	require.Len(t, out, 1)
	assets := out[0].Assets()
	require.NotNil(t, assets)
	require.Equal(t, 2, assets.PolicyCount())
	require.Equal(t, new(big.Int).SetUint64(math.MaxUint64), assets.Asset(first, []byte{0xff}))
	require.Equal(t, big.NewInt(2), assets.Asset(first, []byte{0}))
	require.Equal(t, big.NewInt(3), assets.Asset(second, []byte{0xff}))

	for _, tc := range []struct{ name, entry, problem string }{
		{"duplicate", fmt.Sprintf(asset, first, "FF", "2"), "repeats"},
		{"invalid hex", fmt.Sprintf(asset, first, "zz", "2"), "nameHex"},
		{"zero", fmt.Sprintf(asset, first, "01", "0"), "quantity"},
		{"overflow", fmt.Sprintf(asset, first, "01", "18446744073709551616"), "quantity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeAssetRecord(one, tc.entry)
			require.ErrorContains(t, err, tc.problem)
			require.Zero(t, got)
		})
	}
}

func TestDecodePublishedConsumerFeed(t *testing.T) {
	const watched = "addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3jcu5d8ps7zex2k2xt3uqxgjqnnj83ws8lhrn648jjxtwq2ytjqp"
	const other = "addr_test1wq5yehcpw4e3r32rltrww40e6ezdckr9v9l0ehptsxeynlg630pts"
	// A literal broker record catches field renames shared by the publisher and decoder.
	const record = `{
		"timestamp":"2026-01-02T03:04:05Z","type":"input.transaction",
		"context":{"transactionHash":"%s"},
		"payload":{"blockHash":"","fee":42,"ttl":9007199254740993,
			"inputs":["%s#2"],"referenceInputs":["%s#3"],
			"outputs":[{"address":"%s","amount":1}]}
	}`
	reports, err := cardano.Compile(event.TypeTransaction, cardano.Criteria{})
	require.NoError(t, err)
	alerts, err := cardano.Compile(event.TypeTransaction, cardano.Criteria{Addresses: []string{watched}})
	require.NoError(t, err)
	for _, tc := range []struct {
		hash, address string
		alert         bool
	}{
		{strings.Repeat("aa", 32), watched, true},
		{strings.Repeat("bb", 32), other, false},
	} {
		spent, ref := strings.Repeat("12", 32), strings.Repeat("34", 32)
		wire := fmt.Sprintf(record, tc.hash, spent, ref, tc.address)
		got, err := event.DecodePublished([]byte(wire))
		require.NoError(t, err)
		require.Equal(t, tc.alert, alerts.Match(got))
		require.True(t, reports.Match(got))
		require.Equal(t, event.TransactionContext{TransactionHash: tc.hash}, got.Context)
		tx := got.Payload.(event.TransactionEvent)
		require.Equal(t, uint64(9007199254740993), tx.TTL)
		require.Len(t, tx.Inputs, 1)
		require.Equal(t, spent+"#2", tx.Inputs[0].String())
		require.Len(t, tx.ReferenceInputs, 1)
		require.Equal(t, ref+"#3", tx.ReferenceInputs[0].String())
	}
}

func TestDecodePublishedRollback(t *testing.T) {
	m, err := cardano.Compile(event.TypeRollback, cardano.Criteria{})
	require.NoError(t, err)
	for _, pt := range []ocommon.Point{
		{}, ocommon.NewPoint(math.MaxUint64, bytes.Repeat([]byte{0xac}, 32)),
	} {
		evt := event.New(event.TypeRollback, time.Now().UTC(), nil, event.NewRollbackEvent(pt))
		wire, err := json.Marshal(evt)
		require.NoError(t, err)
		got, err := event.DecodePublished(wire)
		require.NoError(t, err)
		require.Equal(t, evt, got)
		require.True(t, m.Match(got))
	}
}

func TestPublishedTransactionInMainnetBlock(t *testing.T) {
	encoded, err := os.ReadFile("../input/utxorpc/testdata/mainnet_nativebytes.hex")
	require.NoError(t, err)
	raw, err := hex.DecodeString(strings.TrimSpace(string(encoded)))
	require.NoError(t, err)
	var wrapped blockfetch.WrappedBlock
	_, err = cbor.Decode(raw, &wrapped)
	require.NoError(t, err)
	block, err := ledger.NewBlockFromCbor(wrapped.Type, wrapped.RawBlock)
	require.NoError(t, err)
	require.NotEmpty(t, block.Transactions())
	for _, includeCBOR := range []bool{false, true} {
		for i, tx := range block.Transactions() {
			t.Run(fmt.Sprintf("tx%d/CBOR=%t", i, includeCBOR), func(t *testing.T) {
				payload := event.NewTransactionEvent(block, tx, includeCBOR, nil)
				if outputs := tx.Outputs(); len(outputs) > 0 {
					payload.ResolvedInputs = outputs[:1]
				}
				source := event.New(event.TypeTransaction, time.Now().UTC(),
					event.NewTransactionContext(block, tx, uint32(i), 764824073), payload)
				wire, err := json.Marshal(source)
				require.NoError(t, err)
				decoded, err := event.DecodePublished(wire)
				require.NoError(t, err)
				got := decoded.Payload.(event.TransactionEvent)
				require.Equal(t, source.Context, decoded.Context)
				if includeCBOR {
					require.NotNil(t, got.Transaction)
					require.Equal(t, tx.Hash(), got.Transaction.Hash())
					if i == 0 {
						inconsistent := bytes.Replace(wire, []byte(tx.Hash().String()), []byte(strings.Repeat("00", 32)), 1)
						_, err := event.DecodePublished(inconsistent)
						require.ErrorContains(t, err, "transactionHash")
					}
				}
				again, err := json.Marshal(decoded)
				require.NoError(t, err)
				require.JSONEq(t, string(wire), string(again))
			})
		}
	}
}

func TestPublishedTransactionStakeDelegation(t *testing.T) {
	cert := &common.StakeDelegationCertificate{
		CertType:        uint(common.CertificateTypeStakeDelegation),
		StakeCredential: &common.Credential{Credential: common.Blake2b224Hash([]byte("owner"))},
		PoolKeyHash:     common.Blake2b224Hash([]byte("pool")),
	}
	evt := event.New(event.TypeTransaction, time.Now().UTC(), nil, event.TransactionEvent{
		Certificates: []ledger.Certificate{cert},
		Metadata:     common.MetaMap{Pairs: []common.MetaPair{{Key: common.MetaInt{Value: big.NewInt(674)}, Value: common.MetaText{Value: "foo"}}}},
	})
	wire, err := json.Marshal(evt)
	require.NoError(t, err)
	got, err := event.DecodePublished(wire)
	require.NoError(t, err)
	matcher, err := cardano.Compile(event.TypeTransaction, cardano.Criteria{PoolIDs: []string{cert.PoolKeyHash.String()}})
	require.NoError(t, err)
	require.True(t, matcher.Match(evt))
	require.True(t, matcher.Match(got))
	again, err := json.Marshal(got)
	require.NoError(t, err)
	require.JSONEq(t, string(wire), string(again))
}

func TestDecodePublishedRejectsMissingData(t *testing.T) {
	const addr = "addr_test1wq5yehcpw4e3r32rltrww40e6ezdckr9v9l0ehptsxeynlg630pts"
	const tx = `{"blockHash":"","fee":0,"inputs":[],"outputs":[]}`
	replace := func(key, value string) string {
		return strings.Replace(tx, `"`+key+`":[]`, `"`+key+`":`+value, 1)
	}
	add := func(data string) string { return strings.TrimSuffix(tx, "}") + "," + data + "}" }
	for _, tt := range []struct {
		name, kind, payload, problem string
	}{
		{"unsupported type", "other", `{}`, "unsupported"},
		{"null payload", event.TypeTransaction, `null`, "payload"},
		{"malformed block hash", event.TypeTransaction, strings.Replace(tx, `"blockHash":""`, `"blockHash":"zz"`, 1), "blockHash"},
		{"excess resolved", event.TypeTransaction, add(`"resolvedInputs":[{"address":"` + addr + `","amount":42}]`), "resolvedInputs"},
		{"missing outputs", event.TypeTransaction, `{"inputs":[],"fee":0,"blockHash":""}`, "outputs"},
		{"missing inputs", event.TypeTransaction, `{"outputs":[],"fee":0,"blockHash":""}`, "inputs"},
		{"nil output", event.TypeTransaction, replace("outputs", `[null]`), "address"},
		{"missing amount", event.TypeTransaction, replace("outputs", `[{"address":"`+addr+`"}]`), "amount"},
		{"invalid resolved address", event.TypeTransaction, add(`"resolvedInputs":[{"address":"invalid","amount":0}]`), "resolvedInputs"},
		{"missing policy", event.TypeTransaction, replace("outputs", `[{"address":"`+addr+`","amount":1,"assets":[{"nameHex":"01","amount":"1"}]}]`), "outputs"},
		{"negative amount", event.TypeTransaction, replace("outputs", `[{"address":"`+addr+`","amount":1,"assets":[{"policyId":"`+strings.Repeat("ab", 28)+`","nameHex":"02","amount":"-1"}]}]`), "quantity"},
		{"invalid datum", event.TypeTransaction, replace("outputs", `[{"address":"`+addr+`","amount":0,"datum":"zz"}]`), "datum"},
		{"malformed input", event.TypeTransaction, replace("inputs", `["not an input"]`), "inputs"},
		{"short hash", event.TypeTransaction, replace("inputs", `["aabb#0"]`), "input 0 hash"},
		{"invalid index", event.TypeTransaction, add(`"referenceInputs":["aabb#4294967296"]`), "referenceInputs"},
		{"invalid hex", event.TypeTransaction, add(`"transactionCbor":"GG"`), "transactionCbor"},
		{"invalid cbor", event.TypeTransaction, add(`"transactionCbor":"00"`), "transactionCbor"},
		{"missing cert type", event.TypeTransaction, add(`"certificates":[{}]`), "certType"},
		{"unsupported cert", event.TypeTransaction, add(`"certificates":[{"CertType":999}]`), "certType"},
		{"invalid credential", event.TypeTransaction, add(`"certificates":[{"CertType":2,"StakeCredential":{}}]`), "credential"},
		{"missing delegation credential", event.TypeTransaction, add(`"certificates":[{"CertType":2,"PoolKeyHash":"` + strings.Repeat("ab", 28) + `"}]`), "missing stake credential"},
		{"invalid DRep", event.TypeTransaction, add(`"certificates":[{"CertType":9,"Drep":{"Type":1,"Credential":"AQI="}}]`), "DRep credential"},
		{"invalid anchor", event.TypeTransaction, add(`"certificates":[{"CertType":18,"Anchor":{"DataHash":[1]}}]`), "anchor hash"},
		{"invalid margin", event.TypeTransaction, add(`"certificates":[{"certType":3,"margin":"2/1"}]`), "pool margin"},
		{"missing slot", event.TypeRollback, `{"blockHash":""}`, "slotNumber"},
		{"missing hash", event.TypeRollback, `{"slotNumber":0}`, "blockHash"},
		{"bad hash", event.TypeRollback, `{"slotNumber":43,"blockHash":"abc"}`, "blockHash"},
		{"empty hash", event.TypeRollback, `{"slotNumber":42,"blockHash":""}`, "blockHash"},
		{"null slot", event.TypeRollback, `{"slotNumber":null,"blockHash":""}`, "slotNumber"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			wire, err := json.Marshal(event.New(tt.kind, time.Now(), nil, json.RawMessage(tt.payload)))
			require.NoError(t, err)
			got, err := event.DecodePublished(wire)
			require.ErrorContains(t, err, tt.problem)
			require.Zero(t, got)
		})
	}
	for _, bad := range []string{`not json`, `{}`, `{"type":"input.rollback","payload":{"slotNumber":0,"blockHash":""}}`} {
		_, err := event.DecodePublished([]byte(bad))
		require.Error(t, err)
	}
}

func TestPublishedOutputDatums(t *testing.T) {
	const addr = "addr_test1wq5yehcpw4e3r32rltrww40e6ezdckr9v9l0ehptsxeynlg630pts"
	for _, datum := range []string{`"datum":"182a"`, `"datumHash":"` + strings.Repeat("ab", 32) + `"`} {
		payload := json.RawMessage(`{"blockHash":"","fee":1,"inputs":[],"outputs":[{"address":"` + addr + `","amount":0,` + datum + `}]}`)
		wire, err := json.Marshal(event.New(event.TypeTransaction, time.Now().UTC(), nil, payload))
		require.NoError(t, err)
		got, err := event.DecodePublished(wire)
		require.NoError(t, err)
		again, err := json.Marshal(got)
		require.NoError(t, err)
		require.JSONEq(t, string(wire), string(again))
	}
}

func TestPublishedCertificateRequiredNumbers(t *testing.T) {
	drep := common.Drep{Type: common.DrepTypeAbstain}
	for _, tc := range []struct {
		field string
		cert  ledger.Certificate
	}{
		{"Epoch", &common.PoolRetirementCertificate{CertType: 4}},
		{"Amount", &common.RegistrationCertificate{CertType: 7}},
		{"Amount", &common.DeregistrationCertificate{CertType: 8}},
		{"Amount", &common.StakeRegistrationDelegationCertificate{CertType: 11}},
		{"Amount", &common.VoteRegistrationDelegationCertificate{CertType: 12, Drep: drep}},
		{"Amount", &common.StakeVoteRegistrationDelegationCertificate{CertType: 13, Drep: drep}},
		{"Amount", &common.RegistrationDrepCertificate{CertType: 16}},
		{"Amount", &common.DeregistrationDrepCertificate{CertType: 17}},
	} {
		t.Run(fmt.Sprintf("%s_%d", tc.field, tc.cert.Type()), func(t *testing.T) {
			wire, err := json.Marshal(event.New(event.TypeTransaction, time.Now(), nil, event.TransactionEvent{
				Certificates: []ledger.Certificate{tc.cert},
			}))
			require.NoError(t, err)
			key := `,"` + tc.field + `":`
			require.Contains(t, string(wire), key+"0")
			_, err = event.DecodePublished(wire)
			require.NoError(t, err)
			for _, replacement := range []string{"", key + "null"} {
				incomplete := bytes.Replace(wire, []byte(key+"0"), []byte(replacement), 1)
				_, err := event.DecodePublished(incomplete)
				require.ErrorContains(t, err, "missing "+tc.field)
			}
		})
	}
}

func TestPublishedCertificateTypes(t *testing.T) {
	cred := common.Credential{CredType: 1, Credential: common.Blake2b224Hash([]byte("stake"))}
	pool := common.Blake2b224Hash([]byte("pool"))
	drep := common.Drep{Type: common.DrepTypeScriptHash, Credential: pool.Bytes()}
	anchor := &common.GovAnchor{Url: "https://example.test", DataHash: [32]byte{1, 2, 3}}
	certificates := []ledger.Certificate{
		&common.StakeDelegationCertificate{PoolKeyHash: pool},
		&common.PoolRetirementCertificate{PoolKeyHash: pool, Epoch: 7},
		&common.StakeRegistrationCertificate{CertType: 0, StakeCredential: cred},
		&common.StakeDeregistrationCertificate{CertType: 1, StakeCredential: cred},
		&common.StakeDelegationCertificate{CertType: 2, StakeCredential: &cred, PoolKeyHash: pool},
		&common.PoolRegistrationCertificate{CertType: 3, Operator: pool, Margin: common.NewGenesisRat(1, 10)},
		&common.PoolRetirementCertificate{CertType: 4, PoolKeyHash: pool, Epoch: 7},
		&common.GenesisKeyDelegationCertificate{CertType: 5, GenesisHash: pool.Bytes()},
		&common.RegistrationCertificate{CertType: 7, StakeCredential: cred, Amount: 1},
		&common.DeregistrationCertificate{CertType: 8, StakeCredential: cred, Amount: 2},
		&common.VoteDelegationCertificate{CertType: 9, StakeCredential: cred, Drep: drep},
		&common.StakeVoteDelegationCertificate{CertType: 10, StakeCredential: cred, Drep: drep, PoolKeyHash: pool},
		&common.StakeRegistrationDelegationCertificate{CertType: 11, StakeCredential: cred, PoolKeyHash: pool, Amount: 4},
		&common.VoteRegistrationDelegationCertificate{CertType: 12, StakeCredential: cred, Drep: common.Drep{Type: common.DrepTypeAbstain}, Amount: 5},
		&common.StakeVoteRegistrationDelegationCertificate{CertType: 13, StakeCredential: cred, Drep: drep, PoolKeyHash: pool, Amount: 6},
		&common.AuthCommitteeHotCertificate{CertType: 14, ColdCredential: cred, HotCredential: cred},
		&common.ResignCommitteeColdCertificate{CertType: 15, ColdCredential: cred, Anchor: anchor},
		&common.RegistrationDrepCertificate{CertType: 16, DrepCredential: cred, Anchor: anchor, Amount: 7},
		&common.DeregistrationDrepCertificate{CertType: 17, DrepCredential: cred, Amount: 8},
		&common.UpdateDrepCertificate{CertType: 18, DrepCredential: cred, Anchor: anchor},
	}
	for _, cert := range certificates {
		t.Run(fmt.Sprintf("%T", cert), func(t *testing.T) {
			e := event.New(event.TypeTransaction, time.Now().UTC(), nil, event.TransactionEvent{
				Certificates: []ledger.Certificate{cert},
			})
			wire, err := json.Marshal(e)
			require.NoError(t, err)
			got, err := event.DecodePublished(wire)
			require.NoError(t, err)
			tx := got.Payload.(event.TransactionEvent)
			require.Len(t, tx.Certificates, 1)
			require.IsType(t, cert, tx.Certificates[0])
			require.Equal(t, cert.Type(), tx.Certificates[0].Type())
			back, err := json.Marshal(got)
			require.NoError(t, err)
			require.JSONEq(t, string(wire), string(back))
		})
	}
}
