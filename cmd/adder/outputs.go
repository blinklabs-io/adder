// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"errors"
	"fmt"
	"strings"

	"github.com/blinklabs-io/adder/api"
	"github.com/blinklabs-io/adder/filter/cardano"
	"github.com/blinklabs-io/adder/internal/config"
	"github.com/blinklabs-io/adder/pipeline"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/adder/subscription"
)

func configureNamedOutputs(pipe *pipeline.Pipeline, outputs []config.NamedOutput, inputName string, resolved *plugin.Configuration) error {
	type destination struct {
		sink  plugin.ManagedPlugin
		rules subscription.Rules
	}
	names := make(map[string]bool, len(outputs))
	routes := make(map[string]bool)
	telegramTokens := make(map[string]bool)
	destinations := make([]destination, len(outputs))
	for i, out := range outputs {
		if strings.TrimSpace(out.Name) == "" || strings.TrimSpace(out.Name) != out.Name || names[out.Name] {
			return fmt.Errorf("outputs[%d]: invalid or duplicate name %q", i, out.Name)
		}
		names[out.Name] = true
		if out.Plugin == "notify-json" {
			path, _ := out.Options["config"].(string)
			if err := validateNotificationConfig(resolved, inputName, path); err != nil {
				return fmt.Errorf("output %q: %w", out.Name, err)
			}
		}
		sink, err := plugin.GetPlugin(plugin.PluginTypeOutput, out.Plugin, out.Options)
		if err != nil {
			return fmt.Errorf("output %q: %w", out.Name, err)
		}
		// Each poller consumes updates for the whole bot, even across chats.
		if out.Plugin == "telegram" {
			token, _ := out.Options["bot-token"].(string)
			if telegramTokens[token] {
				return fmt.Errorf("output %q: duplicate Telegram bot-token", out.Name)
			}
			telegramTokens[token] = true
		}
		if _, ok := sink.(api.APIRouteRegistrar); ok {
			if routes[out.Plugin] {
				return fmt.Errorf("output %q: duplicate API routes for %q", out.Name, out.Plugin)
			}
			routes[out.Plugin] = true
		}
		rules, err := compileRules(out.Filters)
		if err != nil {
			return fmt.Errorf("output %q: %w", out.Name, err)
		}
		destinations[i] = destination{sink, rules}
	}
	// Registering API routes mutates the server. Validate every destination first.
	for _, dest := range destinations {
		prepareOutput(pipe, dest.sink)
		pipe.AddFilteredOutput(dest.sink, dest.rules...)
	}
	return nil
}

func compileRules(filters []config.OutputFilter) (subscription.Rules, error) {
	if filters != nil && len(filters) == 0 {
		return nil, errors.New("empty filters list")
	}
	rules := make(subscription.Rules, 0, len(filters))
	for i, f := range filters {
		rule, err := cardano.Compile(f.Type, cardano.Criteria{
			Addresses: f.Addresses, Policies: f.Policies, AssetFingerprints: f.AssetFingerprints,
			PoolIDs: f.PoolIDs, DRepIDs: f.DRepIDs,
		})
		if err != nil {
			return nil, fmt.Errorf("filters[%d]: %w", i, err)
		}
		rules = append(rules, rule)
	}
	return rules, nil
}
