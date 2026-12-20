// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package webhook

import (
	"testing"

	"github.com/blinklabs-io/adder/plugin"
	"github.com/stretchr/testify/require"
)

func mustConfiguredPlugin(
	t *testing.T,
	values map[string]any,
) plugin.ManagedPlugin {
	t.Helper()
	p, err := plugin.GetPlugin(plugin.PluginTypeOutput, "webhook", values)
	require.NoError(t, err)
	return p
}

func TestTelegramConfiguration(t *testing.T) {
	const endpoint = "https://api.telegram.org/botfixture/sendMessage?chat_id=42"
	mustConfiguredPlugin(t, map[string]any{"format": "telegram", "url": endpoint})
	for key, value := range map[string]any{"url": "https://example.com", "tls-skip-verify": true, "username": "user", "password": "secret", "format": "unknown"} {
		values := map[string]any{"format": "telegram", "url": endpoint}
		values[key] = value
		_, err := plugin.GetPlugin(plugin.PluginTypeOutput, "webhook", values)
		require.Error(t, err, key)
	}
}
