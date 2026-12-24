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
	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/gouroboros/ledger/common"
)

// matchMetadataLabelFilter reports whether the transaction metadata carries
// at least one configured label. A transaction without metadata never matches.
func (c *filterSet) matchMetadataLabelFilter(te event.TransactionEvent) bool {
	metadata, ok := te.Metadata.(common.MetaMap)
	if !ok {
		return false
	}
	for _, pair := range metadata.Pairs {
		key, ok := pair.Key.(common.MetaInt)
		if !ok || key.Value == nil || !key.Value.IsUint64() {
			continue
		}
		if _, exists := c.metadataLabels[key.Value.Uint64()]; exists {
			return true
		}
	}
	return false
}
