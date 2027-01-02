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

// Package plugintest provides repository-specific node fixtures.
package plugintest

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"

	ouroboros "github.com/blinklabs-io/gouroboros"
	"github.com/blinklabs-io/gouroboros/protocol/chainsync"
	"github.com/blinklabs-io/gouroboros/protocol/common"
	"github.com/blinklabs-io/gouroboros/protocol/localtxmonitor"
	"github.com/stretchr/testify/require"
)

// Node serves local node-to-client ChainSync and LocalTxMonitor sessions.
func Node(t *testing.T) string {
	t.Helper()
	return node(t, false)
}

// NodeWithRollback serves one rollback to the origin after intersection.
func NodeWithRollback(t *testing.T) string {
	t.Helper()
	return node(t, true)
}

func node(t *testing.T, rollback bool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(context.Background())
	var clients sync.WaitGroup
	accepted := make(chan struct{})
	go func() {
		defer close(accepted)
		for {
			raw, err := listener.Accept()
			if err != nil {
				return
			}
			clients.Go(func() {
				defer raw.Close()
				stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
				defer stop()
				offerRollback := rollback
				chainSyncConfig, err := chainsync.NewConfig(
					chainsync.WithFindIntersectFunc(func(
						_ chainsync.CallbackContext, points []common.Point,
					) (common.Point, chainsync.Tip, error) {
						// A tip query offers no points the server can select.
						if len(points) == 0 {
							return common.Point{}, chainsync.Tip{}, chainsync.ErrIntersectNotFound
						}
						return common.Point{}, chainsync.Tip{}, nil
					}),
					chainsync.WithRequestNextFunc(
						func(c chainsync.CallbackContext) error {
							if offerRollback {
								offerRollback = false
								return c.Server.RollBackward(common.Point{}, chainsync.Tip{})
							}
							return c.Server.AwaitReply()
						},
					),
				)
				if err != nil {
					return
				}
				conn, err := ouroboros.New(
					ouroboros.WithConnection(raw),
					ouroboros.WithServer(true),
					ouroboros.WithNetworkMagic(42),
					ouroboros.WithChainSyncConfig(chainSyncConfig),
					ouroboros.WithLocalTxMonitorConfig(localtxmonitor.NewConfig(
						localtxmonitor.WithGetMempoolFunc(func(
							localtxmonitor.CallbackContext,
						) (uint64, uint32, []localtxmonitor.TxAndEraId, error) {
							return 0, 0, nil, nil
						}),
					)),
				)
				if err != nil {
					return
				}
				defer func() {
					closeCtx, cancel := context.WithTimeout(
						context.WithoutCancel(ctx), 10*time.Second,
					)
					defer cancel()
					_ = conn.Close(closeCtx)
				}()
				for range conn.ErrorChan() {
				}
			})
		}
	}()
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		<-accepted
		clients.Wait()
	})
	return listener.Addr().String()
}
