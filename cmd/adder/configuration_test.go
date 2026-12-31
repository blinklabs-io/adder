// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/blinklabs-io/adder/internal/config"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/adder/tray/setup"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestRegisteredFactories(t *testing.T) {
	credentials := filepath.Join(t.TempDir(), "service.json")
	require.NoError(
		t,
		os.WriteFile(
			credentials,
			[]byte(`{"project_id":"test-project"}`),
			0o600,
		),
	)
	notification := filepath.Join(t.TempDir(), "notifications.json")
	notificationConfig := setup.DefaultNotificationConfig()
	notificationConfig.Monitor.Everything = true
	data, err := json.Marshal(notificationConfig)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(notification, data, 0o600))
	overrides := map[string]map[string]any{
		"mempool":       {"socket-path": "/tmp/not-opened.sock"},
		"utxorpc":       {"url": "https://example.invalid"},
		"push":          {"serviceAccountFilePath": credentials},
		"telegram":      {"bot-token": "123:test-secret", "chat-id": "-123"},
		"discord":       {"bot-token": "test-secret", "application-id": "123", "guild-id": "456", "channel-id": "789"},
		"slack":         {"webhook-urls": "https://hooks.slack.com/services/test"},
		"signal":        {"recipients": "+15557654321"},
		"matrix":        {"homeserver-url": "https://matrix.example.org", "access-token": "test-secret", "room-ids": "!room:example.org"},
		"nats":          {"servers": "nats://127.0.0.1:4222"},
		"sqs":           {"region": "us-east-1", "queue-url": "https://sqs.us-east-1.amazonaws.com/123456789012/adder"},
		"sns":           {"region": "us-east-1", "topic-arn": "arn:aws:sns:us-east-1:123456789012:adder"},
		"s3":            {"region": "us-east-1", "bucket": "adder-test"},
		"postgres":      {"database-url": "postgres://adder:secret@localhost:5432/adder?sslmode=require"},
		"pubsub":        {"project-id": "test-project", "topic-id": "adder-events"},
		"redis":         {"address": "127.0.0.1:6379", "stream": "adder.events"},
		"clickhouse":    {"url": "http://127.0.0.1:8123"},
		"elasticsearch": {"url": "http://127.0.0.1:9200"},
		"kafka":         {"brokers": "127.0.0.1:9092", "topic": "adder.events"},
		"notify-json":   {"config": notification},
	}
	for _, kind := range []plugin.PluginType{plugin.PluginTypeInput, plugin.PluginTypeFilter, plugin.PluginTypeOutput} {
		for _, entry := range plugin.GetPlugins(kind) {
			t.Run(
				plugin.PluginTypeName(kind)+"/"+entry.Name,
				func(t *testing.T) {
					values := overrides[entry.Name]
					if kind == plugin.PluginTypeInput && entry.Name == "kafka" {
						values = map[string]any{"group": "test"}
					}
					if kind == plugin.PluginTypeInput && entry.Name == "rabbitmq" {
						values = map[string]any{"queue": "test"}
					}
					p, err := entry.New(values)
					require.NoError(t, err)
					require.NotNil(t, p)
					require.Equal(t, kind, p.Role())
					require.Nil(t, p.InputChan())
					require.Nil(t, p.OutputChan())
					other, err := entry.New(values)
					require.NoError(t, err)
					require.NotSame(t, p, other)
				},
			)
		}
	}
}

func TestRegisteredBrokerInputs(t *testing.T) {
	for name, options := range map[string]map[string]any{
		"kafka":    {"group": "reports"},
		"rabbitmq": {"queue": "reports"},
	} {
		source, err := plugin.GetPlugin(plugin.PluginTypeInput, name, options)
		if err != nil {
			t.Fatalf("CLI cannot construct %s input: %v", name, err)
		}
		require.Implements(t, (*plugin.AcknowledgingInput)(nil), source)
	}
}

func TestFactoryErrorsAreDescriptive(t *testing.T) {
	for _, tt := range []struct {
		kind    plugin.PluginType
		name    string
		values  map[string]any
		message string
	}{
		{plugin.PluginTypeInput, "chainsync", map[string]any{"network": "typo"}, "network"},
		{plugin.PluginTypeInput, "chainsync", map[string]any{"address": ":3001"}, "address"},
		{plugin.PluginTypeInput, "chainsync", map[string]any{"network-magic": uint64(1) << 32}, "network-magic"},
		{plugin.PluginTypeInput, "chainsync", map[string]any{"intersect-point": "1.ab"}, "hash"},
		{plugin.PluginTypeInput, "mempool", map[string]any{"socket-path": "/tmp/not-opened.sock", "poll-interval": "0s"}, "poll-interval"},
		{plugin.PluginTypeInput, "mempool", map[string]any{"address": "node:", "ntc-tcp": true}, "address"},
		{plugin.PluginTypeInput, "utxorpc", map[string]any{"url": "https://example.invalid", "mode": "typo"}, "mode"},
		{plugin.PluginTypeInput, "utxorpc", map[string]any{"url": "https://example.invalid", "intersect-point": "typo"}, "intersect-point"},
		{plugin.PluginTypeOutput, "log", map[string]any{"format": "typo"}, "format"},
		{plugin.PluginTypeOutput, "webhook", map[string]any{"url": "https://secret:password@%"}, "url"},
		{plugin.PluginTypeOutput, "telegram", map[string]any{"chat-id": "typo"}, "chat-id"},
		{plugin.PluginTypeOutput, "discord", map[string]any{"bot-token": "test-secret", "application-id": "typo", "guild-id": "456", "channel-id": "789"}, "application-id"},
		{plugin.PluginTypeOutput, "discord", map[string]any{"bot-token": "test-secret", "application-id": "123", "guild-id": "456", "channel-id": "789", "event-types": "unknown"}, "event-types"},
		{plugin.PluginTypeOutput, "discord", map[string]any{"bot-token": "test-secret", "application-id": "123", "guild-id": "456", "channel-id": "789", "event-types": ""}, "event-types"},
		{plugin.PluginTypeOutput, "slack", nil, "webhook-urls"},
		{plugin.PluginTypeOutput, "signal", nil, "recipients"},
		{plugin.PluginTypeOutput, "matrix", nil, "homeserver-url"},
		{plugin.PluginTypeOutput, "nats", map[string]any{"subject-prefix": "bad.*"}, "subject-prefix"},
		{plugin.PluginTypeOutput, "push", nil, "service account"},
		{plugin.PluginTypeOutput, "notify-json", nil, "config"},
	} {
		t.Run(tt.name+"/"+tt.message, func(t *testing.T) {
			p, err := plugin.GetPlugin(tt.kind, tt.name, tt.values)
			require.ErrorContains(t, err, tt.message)
			require.Nil(t, p)
			require.NotContains(t, err.Error(), "password")
		})
	}
}

func TestChainSyncFactoryAcceptsBracketedIPv6(t *testing.T) {
	p, err := plugin.GetPlugin(
		plugin.PluginTypeInput,
		"chainsync",
		map[string]any{"address": "[::1]:3001"},
	)
	require.NoError(t, err)
	require.NotNil(t, p)
}

func TestCLIPluginPrecedenceAndKupoEmpty(t *testing.T) {
	t.Setenv("FILTER_EVENT_TYPE", "input.rollback")
	t.Setenv("KUPO_URL", "https://example.invalid")
	c := config.New()
	c.Plugin = map[string]map[string]map[string]any{
		"filter": {"event": {"type": "input.transaction"}},
	}
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	require.NoError(t, c.BindFlags(fs))
	require.NoError(
		t,
		fs.Parse(
			[]string{"--filter-type=input.block", "--input-mempool-kupo-url="},
		),
	)
	resolved, err := c.ResolvePlugins(fs)
	require.NoError(t, err)
	filterOptions, err := resolved.Options(plugin.PluginTypeFilter, "event")
	require.NoError(t, err)
	require.Equal(t, "input.block", filterOptions.String("type"))
	p, err := resolved.New(plugin.PluginTypeFilter, "event")
	require.NoError(t, err)
	require.NotNil(t, p)
	// An invalid ambient endpoint would fail factory validation if explicit empty lost.
	t.Setenv("KUPO_URL", "invalid-url")
	require.NoError(
		t,
		fs.Set("input-mempool-socket-path", "/tmp/not-opened.sock"),
	)
	resolved, err = c.ResolvePlugins(fs)
	require.NoError(t, err)
	p, err = resolved.New(plugin.PluginTypeInput, "mempool")
	require.NoError(t, err)
	require.NotNil(t, p)
	require.Nil(t, c.Plugin["input"], "resolution must not mutate caller maps")
}

func TestLoggingLevelUsesOutputOptionAndMigratesLegacyYAML(t *testing.T) {
	fs := pflag.NewFlagSet("test", pflag.ContinueOnError)
	c := config.New()
	require.NoError(t, c.BindFlags(fs))
	require.NotNil(t, fs.Lookup("output-log-level"))
	require.Nil(t, fs.Lookup("logging-level"))
	require.ErrorContains(
		t,
		fs.Parse([]string{"--logging-level=debug"}),
		"unknown flag",
	)
	path := filepath.Join(t.TempDir(), "old.yaml")
	require.NoError(
		t,
		os.WriteFile(path, []byte("logging:\n  level: debug\n"), 0o600),
	)
	require.NoError(t, c.Load(path))
	resolved, err := c.ResolvePlugins(fs)
	require.NoError(t, err)
	options, err := resolved.Options(plugin.PluginTypeOutput, "log")
	require.NoError(t, err)
	require.Equal(t, "debug", options.String("level"))
}
