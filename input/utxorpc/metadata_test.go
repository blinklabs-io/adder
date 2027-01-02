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

package utxorpc

import (
	"math/big"
	"testing"

	"github.com/blinklabs-io/adder/event"
	lcommon "github.com/blinklabs-io/gouroboros/ledger/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	cardanopb "github.com/utxorpc/go-codegen/utxorpc/v1beta/cardano"
	syncpb "github.com/utxorpc/go-codegen/utxorpc/v1beta/sync"
	watchpb "github.com/utxorpc/go-codegen/utxorpc/v1beta/watch"
)

func pbText(s string) *cardanopb.Metadatum {
	return &cardanopb.Metadatum{
		Metadatum: &cardanopb.Metadatum_Text{Text: s},
	}
}

func pbMetaInt(v int64) *cardanopb.Metadatum {
	return &cardanopb.Metadatum{
		Metadatum: &cardanopb.Metadatum_Int{Int: v},
	}
}

// pbMetadataTx carries label 674 with a map value and label
// 18446744073709551615 with a list value, covering every metadatum shape.
func pbMetadataTx() *cardanopb.Tx {
	return &cardanopb.Tx{
		Hash: []byte{0xaa},
		Auxiliary: &cardanopb.AuxData{
			Metadata: []*cardanopb.Metadata{
				{
					Label: 674,
					Value: &cardanopb.Metadatum{
						Metadatum: &cardanopb.Metadatum_Map{
							Map: &cardanopb.MetadatumMap{
								Pairs: []*cardanopb.MetadatumPair{{
									Key:   pbText("msg"),
									Value: pbMetaInt(-5),
								}},
							},
						},
					},
				},
				{
					Label: 18446744073709551615,
					Value: &cardanopb.Metadatum{
						Metadatum: &cardanopb.Metadatum_Array{
							Array: &cardanopb.MetadatumArray{
								Items: []*cardanopb.Metadatum{
									{
										Metadatum: &cardanopb.Metadatum_Bytes{
											Bytes: []byte{0x01},
										},
									},
									pbText("x"),
								},
							},
						},
					},
				},
			},
		},
	}
}

func requireMetadataShape(t *testing.T, md lcommon.TransactionMetadatum) {
	t.Helper()
	m, ok := md.(lcommon.MetaMap)
	require.True(t, ok, "metadata must be a MetaMap, got %T", md)
	require.Len(t, m.Pairs, 2)

	k0, ok := m.Pairs[0].Key.(lcommon.MetaInt)
	require.True(t, ok)
	assert.Equal(t, uint64(674), k0.Value.Uint64())
	v0, ok := m.Pairs[0].Value.(lcommon.MetaMap)
	require.True(t, ok)
	require.Len(t, v0.Pairs, 1)
	assert.Equal(t, lcommon.MetaText{Value: "msg"}, v0.Pairs[0].Key)
	assert.Equal(
		t,
		lcommon.MetaInt{Value: big.NewInt(-5)},
		v0.Pairs[0].Value,
	)

	k1, ok := m.Pairs[1].Key.(lcommon.MetaInt)
	require.True(t, ok)
	assert.True(t, k1.Value.IsUint64())
	assert.Equal(t, uint64(18446744073709551615), k1.Value.Uint64())
	v1, ok := m.Pairs[1].Value.(lcommon.MetaList)
	require.True(t, ok)
	assert.Equal(
		t,
		[]lcommon.TransactionMetadatum{
			lcommon.MetaBytes{Value: []byte{0x01}},
			lcommon.MetaText{Value: "x"},
		},
		v1.Items,
	)
}

func followTipTx(tx *cardanopb.Tx) *syncpb.FollowTipResponse {
	return &syncpb.FollowTipResponse{
		Action: &syncpb.FollowTipResponse_Apply{
			Apply: &syncpb.AnyChainBlock{
				Chain: &syncpb.AnyChainBlock_Cardano{
					Cardano: &cardanopb.Block{
						Header: &cardanopb.BlockHeader{
							Slot: 1, Hash: []byte{0x01}, Height: 1,
						},
						Body: &cardanopb.BlockBody{
							Tx: []*cardanopb.Tx{tx},
						},
					},
				},
			},
		},
	}
}

func watchTxApply(tx *cardanopb.Tx) *watchpb.WatchTxResponse {
	return &watchpb.WatchTxResponse{
		Action: &watchpb.WatchTxResponse_Apply{
			Apply: &watchpb.AnyChainTx{
				Chain: &watchpb.AnyChainTx_Cardano{Cardano: tx},
				Block: &watchpb.AnyChainBlock{
					Chain: &watchpb.AnyChainBlock_Cardano{
						Cardano: &cardanopb.Block{
							Header: &cardanopb.BlockHeader{
								Slot: 2, Hash: []byte{0x02}, Height: 2,
							},
						},
					},
				},
			},
		},
	}
}

func TestProtobufMetadataPopulatedFollowTip(t *testing.T) {
	t.Parallel()
	evts, err := mapFollowTipResponse(followTipTx(pbMetadataTx()), false, 0)
	require.NoError(t, err)
	require.Len(t, evts, 2)
	require.Equal(t, event.TypeTransaction, evts[1].Type)
	txEvt := evts[1].Payload.(event.TransactionEvent)
	requireMetadataShape(t, txEvt.Metadata)
	requireMetadataShape(t, txEvt.Transaction.Metadata())
}

func TestProtobufMetadataPopulatedWatchTx(t *testing.T) {
	t.Parallel()
	evts, err := mapWatchTxResponse(watchTxApply(pbMetadataTx()), 0)
	require.NoError(t, err)
	require.NotEmpty(t, evts)
	txEvt := evts[0].Payload.(event.TransactionEvent)
	requireMetadataShape(t, txEvt.Metadata)
	requireMetadataShape(t, txEvt.Transaction.Metadata())
}

func TestProtobufMetadataAbsentStaysNil(t *testing.T) {
	t.Parallel()
	for name, aux := range map[string]*cardanopb.AuxData{
		"no auxiliary":       nil,
		"auxiliary no label": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			tx := &cardanopb.Tx{Hash: []byte{0xbb}, Auxiliary: aux}
			evts, err := mapWatchTxResponse(watchTxApply(tx), 0)
			require.NoError(t, err)
			require.NotEmpty(t, evts)
			txEvt := evts[0].Payload.(event.TransactionEvent)
			assert.Nil(t, txEvt.Metadata)
			assert.Nil(t, txEvt.Transaction.Metadata())
		})
	}
}
