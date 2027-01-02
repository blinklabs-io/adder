// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/blinklabs-io/adder/internal/config"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/stretchr/testify/require"
)

func TestManagedRejectsGlobalFiltersAndDurableOrHistoricalSource(t *testing.T) {
	previous := cfg
	cfg = config.New()
	t.Cleanup(func() { cfg = previous })
	for _, tc := range []struct {
		name, kind, plugin, option string
		value                      any
	}{
		{"event filter", "filter", "event", "type", "input.block"},
		{"cardano filter", "filter", "cardano", "pool", "sentinel"},
		{"durable cursor", "input", "chainsync", "state-path", "cursor.sqlite"},
		{"from genesis", "input", "chainsync", "intersect-tip", false},
		{"no reconnect", "input", "chainsync", "auto-reconnect", false},
		{"explicit cursor", "input", "chainsync", "intersect-point", "123.hash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolved, err := plugin.ResolveConfig(map[string]map[string]map[string]any{tc.kind: {tc.plugin: {tc.option: tc.value}}}, nil, func(string) (string, bool) { return "", false })
			require.NoError(t, err)
			require.Error(t, validateManagedInput(resolved))
		})
	}
	resolved, err := plugin.ResolveConfig(nil, nil, func(string) (string, bool) { return "", false })
	require.NoError(t, err)
	require.NoError(t, validateManagedInput(resolved))
	cfg.Input = "utxorpc"
	require.Error(t, validateManagedInput(resolved))
}

func TestManagedTokenRequiresRestrictedRegularFile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("chmod tests Unix file modes; Windows ACLs are tested in restrictedfile")
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "operator.token")
	require.NoError(t, os.WriteFile(path, []byte("0123456789abcdef0123456789abcdef\n"), 0o600))
	token, err := managedToken(path)
	require.NoError(t, err)
	require.Equal(t, "0123456789abcdef0123456789abcdef", token)
	require.NoError(t, os.Chmod(path, 0o644))
	_, err = managedToken(path)
	require.Error(t, err)
	_, err = managedToken(dir)
	require.Error(t, err)
}

func TestCloudRejectsLocalConfigurationBeforeEnrollment(t *testing.T) {
	previous := cfg
	cfg = config.New()
	t.Cleanup(func() { cfg = previous })
	resolved, err := plugin.ResolveConfig(map[string]map[string]map[string]any{
		"input": {"chainsync": {"network": "", "address": "", "socket-path": ""}},
	}, nil, func(string) (string, bool) { return "", false })
	require.NoError(t, err)
	require.ErrorContains(t, runCloudManaged(resolved), "network, address, or socket-path is required")
	resolved, err = plugin.ResolveConfig(map[string]map[string]map[string]any{
		"input": {"chainsync": {"network": "", "address": "127.0.0.1:3001"}},
	}, nil, func(string) (string, bool) { return "", false })
	require.NoError(t, err)
	require.ErrorContains(t, runCloudManaged(resolved), "cloud workers require a named ChainSync network")
	for _, output := range []string{"notify-json", "webhook"} {
		cfg.Output = output
		require.ErrorContains(t, runCloudManaged(resolved), "assignments select destinations")
	}
}

func TestShaiOriginIndependentOfChainSyncNetwork(t *testing.T) {
	previous, origin := cfg, managedOptions.ShaiOrigin
	cfg = config.New()
	managedOptions.ShaiOrigin = "https://prices.example"
	t.Cleanup(func() { cfg = previous; managedOptions.ShaiOrigin = origin })
	for _, options := range []map[string]any{nil, {"network": "preview"}, {"network": "preprod"}, {"network-magic": uint(2)}} {
		resolved, err := plugin.ResolveConfig(map[string]map[string]map[string]any{"input": {"chainsync": options}}, nil, func(string) (string, bool) { return "", false })
		require.NoError(t, err)
		require.NoError(t, validateManagedInput(resolved))
	}
}
