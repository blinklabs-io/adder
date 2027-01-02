// Copyright 2025 Blink Labs Software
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
	"strings"

	"github.com/blinklabs-io/adder/plugin"
	"github.com/btcsuite/btcd/btcutil/bech32"
)

type CardanoOptionFunc func(*Cardano)

// WithLogger specifies the logger object to use for logging messages
func WithLogger(logger plugin.Logger) CardanoOptionFunc {
	return func(c *Cardano) {
		c.SetLogger(logger)
	}
}

// WithAddresses pre-processes addresses into optimized lookup structures
func WithAddresses(addresses []string) CardanoOptionFunc {
	return func(c *Cardano) {
		if c.addresses == nil {
			c.addresses = &addressFilter{
				paymentAddresses:      make(map[string]struct{}),
				stakeAddresses:        make(map[string]struct{}),
				stakeCredentialHashes: make(map[string][]byte),
			}
		}

		for _, addr := range addresses {
			if strings.HasPrefix(addr, "stake") {
				c.addresses.stakeAddresses[addr] = struct{}{}
				// Pre-decode the bech32 to get credential hash
				if _, data, err := bech32.Decode(addr); err == nil {
					if decoded, err := bech32.ConvertBits(data, 5, 8, false); err == nil {
						c.addresses.stakeCredentialHashes[addr] = decoded
					}
				}
			} else {
				c.addresses.paymentAddresses[addr] = struct{}{}
			}
		}
		c.hasAddressFilter = true
	}
}

// WithPoolIds pre-computes both hex and bech32 representations
func WithPoolIds(poolIds []string) CardanoOptionFunc {
	return func(c *Cardano) {
		if c.pools == nil {
			c.pools = &poolFilter{
				hexPoolIds:    make(map[string]struct{}),
				bech32PoolIds: make(map[string]struct{}),
				hexToBech32:   make(map[string]string),
				bytesPoolIds:  make(map[string][]byte),
				bytesLookup:   make(map[string]struct{}),
			}
		}

		for _, poolId := range poolIds {
			if strings.HasPrefix(poolId, "pool") {
				// It's bech32 format - always store the original
				c.pools.bech32PoolIds[poolId] = struct{}{}
				// Try to decode and compute hex representation
				if _, data, err := bech32.Decode(poolId); err == nil {
					if decoded, err := bech32.ConvertBits(data, 5, 8, false); err == nil {
						hexId := hex.EncodeToString(decoded)
						c.pools.hexPoolIds[hexId] = struct{}{}
						c.pools.hexToBech32[hexId] = poolId
						// Pre-compute byte slice for direct comparison
						c.pools.bytesPoolIds[hexId] = decoded // Store as byte string for O(1) lookup without encoding
						c.pools.bytesLookup[string(decoded)] = struct{}{}
					}
				}
			} else {
				// It's hex format - store and compute bech32
				c.pools.hexPoolIds[poolId] = struct{}{}
				if hexBytes, err := hex.DecodeString(poolId); err == nil {
					// Pre-compute byte slice for direct comparison
					c.pools.bytesPoolIds[poolId] = hexBytes
					// Store as byte string for O(1) lookup without encoding
					c.pools.bytesLookup[string(hexBytes)] = struct{}{}
					if convData, err := bech32.ConvertBits(hexBytes, 8, 5, true); err == nil {
						if encoded, err := bech32.Encode("pool", convData); err == nil {
							c.pools.bech32PoolIds[encoded] = struct{}{}
							c.pools.hexToBech32[poolId] = encoded
						}
					}
				}
			}
		}
		c.hasPoolFilter = true
	}
}

// WithPolicies creates O(1) lookup map for policy IDs
func WithPolicies(policyIds []string) CardanoOptionFunc {
	return func(c *Cardano) {
		if c.policies == nil {
			c.policies = &policyFilter{
				policyIds: make(map[string]struct{}),
			}
		}
		for _, policyId := range policyIds {
			c.policies.policyIds[policyId] = struct{}{}
		}
		c.hasPolicyFilter = true
	}
}

// WithAssetFingerprints creates O(1) lookup map for asset fingerprints
func WithAssetFingerprints(fingerprints []string) CardanoOptionFunc {
	return func(c *Cardano) {
		if c.assets == nil {
			c.assets = &assetFilter{
				fingerprints: make(map[string]struct{}),
			}
		}
		for _, fp := range fingerprints {
			c.assets.fingerprints[fp] = struct{}{}
		}
		c.hasAssetFilter = true
	}
}

// WithDRepIds pre-computes both hex and bech32 representations for DRep filtering
func WithDRepIds(drepIds []string) CardanoOptionFunc {
	return func(c *Cardano) {
		if c.dreps == nil {
			c.dreps = &drepFilter{
				hexDRepIds:    make(map[string]struct{}),
				bech32DRepIds: make(map[string]struct{}),
				hexToBech32:   make(map[string]string),
				bytesDRepIds:  make(map[string][]byte),
				bytesLookup:   make(map[string]struct{}),
			}
		}

		for _, drepId := range drepIds {
			if drepId == "" {
				continue
			}

			if strings.HasPrefix(drepId, "drep") {
				// bech32 format (drep1xxx or drep_script1xxx)
				// Only store after successful decode
				_, data, err := bech32.Decode(drepId)
				if err != nil {
					continue
				}
				decoded, err := bech32.ConvertBits(data, 5, 8, false)
				if err != nil {
					continue
				}
				// CIP-0129 bech32 dRep addresses include a 1-byte header before
				// the 28-byte credential hash. Strip it so hexId matches the raw
				// hash used in voter.Hash and DRepHash event fields (28 bytes).
				if len(decoded) == 29 {
					decoded = decoded[1:]
				} else if len(decoded) != 28 {
					continue
				}
				c.dreps.bech32DRepIds[drepId] = struct{}{}
				hexId := hex.EncodeToString(decoded)
				c.dreps.hexDRepIds[hexId] = struct{}{}
				c.dreps.hexToBech32[hexId] = drepId
				c.dreps.bytesDRepIds[hexId] = decoded
				c.dreps.bytesLookup[string(decoded)] = struct{}{}
			} else {
				// Hex format - only store after successful decode
				hexBytes, err := hex.DecodeString(drepId)
				if err != nil {
					continue
				}
				c.dreps.hexDRepIds[drepId] = struct{}{}
				c.dreps.bytesDRepIds[drepId] = hexBytes
				c.dreps.bytesLookup[string(hexBytes)] = struct{}{}
				if convData, err := bech32.ConvertBits(hexBytes, 8, 5, true); err == nil {
					if encoded, err := bech32.Encode("drep", convData); err == nil {
						c.dreps.bech32DRepIds[encoded] = struct{}{}
						c.dreps.hexToBech32[drepId] = encoded
					}
					if encoded, err := bech32.Encode("drep_script", convData); err == nil {
						c.dreps.bech32DRepIds[encoded] = struct{}{}
					}
				}
			}
		}
		// Only enable filter if at least one valid ID was stored
		if len(c.dreps.hexDRepIds) > 0 ||
			len(c.dreps.bech32DRepIds) > 0 {
			c.hasDRepFilter = true
		}
	}
}

// WithMetadataLabels restricts transactions to those whose metadata contains
// at least one of the given labels.
func WithMetadataLabels(labels []uint64) CardanoOptionFunc {
	return func(c *Cardano) {
		if len(labels) == 0 {
			return
		}
		if c.metadataLabels == nil {
			c.metadataLabels = make(map[uint64]struct{}, len(labels))
		}
		for _, label := range labels {
			c.metadataLabels[label] = struct{}{}
		}
		c.hasMetadataLabelFilter = true
	}
}
