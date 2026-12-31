// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/blinklabs-io/adder/internal/config"
	"github.com/blinklabs-io/adder/pipeline"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/require"
)

func TestNamedTelegramOutputs(t *testing.T) {
	const token = "123:fake-secret"
	telegram := func(name, chat, token string) config.NamedOutput {
		return config.NamedOutput{
			Name:    name,
			Plugin:  "telegram",
			Options: map[string]any{"bot-token": token, "chat-id": chat},
		}
	}
	configure := func(secondToken string) error {
		return configureNamedOutputs(pipeline.New(), []config.NamedOutput{
			telegram("reports", "100", token),
			telegram("alerts", "200", secondToken),
		}, "chainsync", nil)
	}
	require.NoError(t, configure("456:other-secret"))
	err := configure(token)
	require.ErrorContains(t, err, "duplicate Telegram bot-token")
	require.NotContains(t, err.Error(), "fake-secret")
}

func TestNamedOutputValidation(t *testing.T) {
	credentials := filepath.Join(t.TempDir(), "test.json")
	require.NoError(t, os.WriteFile(credentials, []byte(`{"project_id":"test"}`), 0o600))
	const outputs = "outputs: [{name: a, plugin: log}]\n"
	invalidCriterion := func(key string) string {
		return "outputs: [{name: a, plugin: log, filters: [{type: input.transaction, " + key + ": [typo]}]}]"
	}
	for _, tc := range []struct{ name, yaml, env, flag, want string }{
		{"empty", "outputs: []", "", "", "at least one"},
		{"null filters", "outputs: [{name: a, plugin: log, filters: null}]", "", "", "filters"},
		{"blank filters", "outputs:\n - name: a\n   plugin: log\n   filters:\n", "", "", "filters"},
		{"empty filters", "outputs: [{name: a, plugin: log, filters: []}]", "", "", "filters"},
		{"empty addresses", "outputs: [{name: a, plugin: log, filters: [{type: input.transaction, addresses: []}]}]", "", "", "addresses"},
		{"duplicate", "outputs: [{name: a, plugin: log}, {name: a, plugin: log}]", "", "", "duplicate"},
		{"missing", "outputs: [{plugin: log}]", "", "", "invalid"},
		{"unknown", "outputs: [{name: a, plugin: typo}]", "", "", "unknown output"},
		{"options", "outputs: [{name: a, plugin: log, options: {pathh: a}}]", "", "", "unknown option"},
		{"type", "outputs: [{name: a, plugin: log, filters: [{type: typo}]}]", "", "", "unsupported event type"},
		{"address", invalidCriterion("addresses"), "", "", "invalid address"},
		{"policy", invalidCriterion("policies"), "", "", "invalid policy"},
		{"asset", invalidCriterion("asset-fingerprints"), "", "", "invalid asset"},
		{"pool", invalidCriterion("pool-ids"), "", "", "invalid pool"},
		{"drep", invalidCriterion("drep-ids"), "", "", "invalid drep"},
		{"routes", fmt.Sprintf("outputs: [{name: a, plugin: push, options: {serviceAccountFilePath: %q}}, {name: b, plugin: push, options: {serviceAccountFilePath: %q}}]", credentials, credentials), "", "", "duplicate API"},
		{"yaml", outputs + "output: log", "", "", "conflicts"},
		{"output options", outputs + "plugins: {output: {log: {level: info}}}", "", "", "conflicts"},
		{"legacy logging", outputs + "logging: {level: info}", "", "", "conflicts"},
		{"global filter", outputs + "plugins: {filter: {event: {}}}", "", "", "conflicts"},
		{"env", outputs, "OUTPUT", "", "conflicts"},
		{"option env", outputs, "OUTPUT_LOG_LEVEL", "", "conflicts"},
		{"output flag", outputs, "", "--output=log", "conflicts"},
		{"filter flag", outputs, "", "--filter-type=input.block", "conflicts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.env != "" {
				t.Setenv(tc.env, "log")
			}
			f := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(f, []byte(tc.yaml), 0o600))
			c := config.New()
			fs := pflag.NewFlagSet("adder", pflag.ContinueOnError)
			require.NoError(t, c.BindFlags(fs))
			if tc.flag != "" {
				require.NoError(t, fs.Parse([]string{tc.flag}))
			}
			err := c.LoadWithFlags(f, fs)
			if err == nil {
				resolved, resErr := c.ResolvePlugins(fs)
				require.NoError(t, resErr)
				err = configureNamedOutputs(pipeline.New(), c.Outputs, c.Input, resolved)
			}
			require.ErrorContains(t, err, tc.want)
		})
	}
}
