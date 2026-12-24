// Copyright 2026 Blink Labs Software
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package cardano

import (
	"encoding/hex"
	"math/big"
	"strings"
	"testing"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/gouroboros/ledger"
	"github.com/blinklabs-io/gouroboros/ledger/common"
	mockledger "github.com/blinklabs-io/ouroboros-mock/ledger"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func metadataWithLabels(labels ...uint64) common.TransactionMetadatum {
	pairs := make([]common.MetaPair, 0, len(labels))
	for _, label := range labels {
		pairs = append(pairs, common.MetaPair{
			Key:   common.MetaInt{Value: new(big.Int).SetUint64(label)},
			Value: common.MetaText{Value: "v"},
		})
	}
	return common.MetaMap{Pairs: pairs}
}

func txEventWithMetadata(md common.TransactionMetadatum) event.Event {
	return event.Event{
		Type:    event.TypeTransaction,
		Payload: event.TransactionEvent{Metadata: md},
	}
}

func metadataLabelPlugin(t *testing.T, raw string) *Cardano {
	t.Helper()
	c, ok := mustConfiguredPlugin(
		t,
		map[string]any{"metadata-label": raw},
	).(*Cardano)
	require.True(t, ok, "plugin should be a *Cardano")
	return c
}

func TestMetadataLabelFilterMatchesConfiguredLabel(t *testing.T) {
	t.Parallel()
	c := metadataLabelPlugin(t, "17")
	assert.True(t, c.filterEvent(txEventWithMetadata(metadataWithLabels(17))))
	assert.True(
		t,
		c.filterEvent(txEventWithMetadata(metadataWithLabels(674, 17))),
		"label may be one of several in the transaction",
	)
	assert.False(t, c.filterEvent(txEventWithMetadata(metadataWithLabels(721))))
}

func TestMetadataLabelFilterAnyOfMultipleLabels(t *testing.T) {
	t.Parallel()
	c := metadataLabelPlugin(t, "17, 674")
	assert.True(t, c.filterEvent(txEventWithMetadata(metadataWithLabels(17))))
	assert.True(t, c.filterEvent(txEventWithMetadata(metadataWithLabels(674))))
	assert.False(
		t,
		c.filterEvent(txEventWithMetadata(metadataWithLabels(721, 1))),
	)
}

func TestMetadataLabelFilterRejectsTransactionWithoutMetadata(t *testing.T) {
	t.Parallel()
	c := metadataLabelPlugin(t, "17")
	assert.False(t, c.filterEvent(txEventWithMetadata(nil)))
	assert.False(t, c.filterEvent(txEventWithMetadata(metadataWithLabels())))
	assert.False(
		t,
		c.filterEvent(txEventWithMetadata(common.MetaText{Value: "17"})),
		"non-map metadata carries no labels",
	)
}

func TestMetadataLabelFilterIgnoresNonLabelKeys(t *testing.T) {
	t.Parallel()
	c := metadataLabelPlugin(t, "17")
	md := common.MetaMap{Pairs: []common.MetaPair{
		{Key: common.MetaText{Value: "17"}, Value: common.MetaText{Value: "v"}},
		{
			Key:   common.MetaInt{Value: big.NewInt(-17)},
			Value: common.MetaText{Value: "v"},
		},
	}}
	assert.False(t, c.filterEvent(txEventWithMetadata(md)))
}

func TestMetadataLabelFilterLargeLabel(t *testing.T) {
	t.Parallel()
	c := metadataLabelPlugin(t, "18446744073709551615")
	assert.True(
		t,
		c.filterEvent(
			txEventWithMetadata(metadataWithLabels(18446744073709551615)),
		),
	)
}

func TestMetadataLabelFilterCombinesWithOtherFiltersUsingAnd(t *testing.T) {
	t.Parallel()
	const address = "addr_test1qz2fxv2umyhttkxyxp8x0dlpdt3k6cwng5pxj3jhsydzer3jcu5d8ps7zex2k2xt3uqxgjqnnj83ws8lhrn648jjxtwq2ytjqp"
	policy := common.Blake2b224Hash([]byte("policy1"))
	output, err := mockledger.NewTransactionOutputBuilder().
		WithAddress(address).
		WithAssets(mockledger.Asset{
			PolicyId: policy[:], AssetName: []byte("asset1"), Amount: 1,
		}).Build()
	require.NoError(t, err)
	txEvent := func(
		md common.TransactionMetadatum,
	) event.Event {
		return event.Event{
			Type: event.TypeTransaction,
			Payload: event.TransactionEvent{
				Outputs:  []ledger.TransactionOutput{output},
				Metadata: md,
			},
		}
	}
	c := New(
		WithMetadataLabels([]uint64{17}),
		WithPolicies([]string{policy.String()}),
	)
	assert.True(t, c.filterEvent(txEvent(metadataWithLabels(17))))
	assert.False(
		t,
		c.filterEvent(txEvent(metadataWithLabels(721))),
		"policy matches but label does not",
	)
	assert.False(
		t,
		c.filterEvent(txEvent(nil)),
		"policy matches but there is no metadata",
	)
	other := New(
		WithMetadataLabels([]uint64{17}),
		WithPolicies([]string{strings.Repeat("ab", 28)}),
	)
	assert.False(
		t,
		other.filterEvent(txEvent(metadataWithLabels(17))),
		"label matches but policy does not",
	)
}

func TestMetadataLabelFilterDoesNotAffectOtherEventTypes(t *testing.T) {
	t.Parallel()
	c := metadataLabelPlugin(t, "17")
	assert.True(t, c.filterEvent(event.Event{
		Type: event.TypeBlock, Payload: event.BlockEvent{},
	}))
	assert.True(t, c.filterEvent(event.Event{
		Type: event.TypeGovernance, Payload: event.GovernanceEvent{},
	}))
	assert.True(t, c.filterEvent(event.Event{
		Type: event.TypeRollback, Payload: event.RollbackEvent{},
	}))
}

func TestMetadataLabelFilterRejectsInvalidLabels(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"abc",
		"17,abc",
		"-1",
		"1.5",
		"18446744073709551616",
		"0x11",
		",",
		" , ",
		"17,",
		",17",
		"17,,18",
	} {
		t.Run(raw, func(t *testing.T) {
			t.Parallel()
			_, err := plugin.GetPlugin(
				plugin.PluginTypeFilter,
				"cardano",
				map[string]any{"metadata-label": raw},
			)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "metadata label")
		})
	}
}

func TestMetadataLabelFilterBlankValueDisablesFilter(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{"", "   "} {
		c := metadataLabelPlugin(t, raw)
		assert.False(t, c.hasMetadataLabelFilter)
		assert.True(t, c.filterEvent(txEventWithMetadata(nil)))
	}
}

// The hand-built fixtures above assume the decoder yields a MetaMap keyed by
// MetaInt; decoding real auxiliary data in each wire format checks that.
func TestMetadataLabelFilterMatchesDecodedAuxiliaryData(t *testing.T) {
	t.Parallel()
	for name, cborHex := range map[string]string{
		"shelley metadata map":   "a11902a2626869",
		"shelley-ma array":       "82a11902a262686980",
		"alonzo tag 259 map":     "d90103a100a11902a2626869",
		"max uint64 label (674)": "a21bffffffffffffffff001902a2626869",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			raw, err := hex.DecodeString(cborHex)
			require.NoError(t, err)
			aux, err := common.DecodeAuxiliaryDataForEra(
				raw,
				common.AuxiliaryDataEraConway,
			)
			require.NoError(t, err)
			md, err := aux.Metadata()
			require.NoError(t, err)
			assert.True(
				t,
				metadataLabelPlugin(t, "674").filterEvent(txEventWithMetadata(md)),
			)
			assert.False(
				t,
				metadataLabelPlugin(t, "17").filterEvent(txEventWithMetadata(md)),
			)
		})
	}
}
