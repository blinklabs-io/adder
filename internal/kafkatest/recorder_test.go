// Copyright 2027 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafkatest_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/input/chainsync"
	"github.com/blinklabs-io/adder/internal/plugintest"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/adder/state"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
)

func TestMSKRecorderRecovery(t *testing.T) {
	b := newMSKBroker(t)
	path := filepath.Join(t.TempDir(), "record.db")
	options := map[string]any{
		"address": plugintest.NodeWithRollback(t), "network-magic": uint(42), "ntc-tcp": true,
		"recording-brokers": strings.Join(b.ListenAddrs(), ","), "recording-topic": "feed",
		"recording-id": "chain", "state-path": path, "recording-tls": true, "recording-msk-iam": true,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	open := func() plugin.ManagedPlugin {
		t.Helper()
		source, err := plugin.GetPlugin(plugin.PluginTypeInput, "chainsync", options)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, source.Stop()) })
		return source
	}
	b.denied.Store(true)
	first := open()
	err := first.StartContext(ctx)
	require.ErrorIs(t, err, kerr.SaslAuthenticationFailed)
	require.ErrorContains(t, err, "connect MSK recording producer")
	require.NoError(t, first.Stop())

	// Read the bytes on disk before restarting. A regenerated marker would
	// have the same ID and sequence but a different timestamp.
	store, err := state.NewSqliteStore(path)
	require.NoError(t, err)
	raw, found, err := store.Get("chainsync-recording:chain")
	require.NoError(t, store.Close())
	require.NoError(t, err)
	require.True(t, found)
	var cursor []cbor.RawMessage
	_, err = cbor.DecodeExact(raw, &cursor)
	require.NoError(t, err)
	require.Len(t, cursor, 6)
	var pending []byte
	_, err = cbor.DecodeExact(cursor[5], &pending)
	require.NoError(t, err)
	require.NotEmpty(t, pending)

	b.denied.Store(false)
	resumed := open()
	require.NoError(t, resumed.StartContext(ctx))
	b.probe.AddConsumePartitions(map[string]map[int32]kgo.Offset{"feed": {0: kgo.NewOffset().AtStart()}})
	for i, kind := range []string{chainsync.RecordStart, chainsync.RecordRollback} {
		fetches := b.probe.PollRecords(ctx, 1)
		require.NoError(t, fetches.Err())
		require.Len(t, fetches.Records(), 1)
		got := fetches.Records()[0]
		require.Equal(t, int64(i), got.Offset)
		if i == 0 {
			require.Equal(t, pending, got.Value)
		}
		record, err := chainsync.DecodeRecord(got.Value)
		require.NoError(t, err)
		require.Equal(t, "chain", record.RecordingID)
		require.Equal(t, uint64(i), record.Sequence)
		require.Equal(t, kind, record.Kind)
	}
	require.NoError(t, resumed.Stop())
}
