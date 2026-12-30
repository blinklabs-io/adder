// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package rabbitmq

import "github.com/blinklabs-io/adder/plugin"

func init() {
	plugin.Register(plugin.PluginEntry{
		Type:               plugin.PluginTypeInput,
		Name:               "rabbitmq",
		Description:        "consume a queue with manual acknowledgements",
		NewFromOptionsFunc: newFromOptions,
		Options: []plugin.PluginOption{
			{Name: "url", Type: plugin.PluginOptionTypeString, Description: "AMQP broker URL", DefaultValue: "amqp://127.0.0.1:5672/"},
			{Name: "queue", Type: plugin.PluginOptionTypeString, Description: "existing queue name", DefaultValue: ""},
			{Name: "prefetch", Type: plugin.PluginOptionTypeInt, Description: "maximum unacknowledged deliveries (1–65535)", DefaultValue: 1},
		},
	})
}

func newFromOptions(v plugin.Options) (plugin.ManagedPlugin, error) {
	return New(Config{URL: v.String("url"), Queue: v.String("queue"), Prefetch: v.Int("prefetch")})
}
