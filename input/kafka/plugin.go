// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import "github.com/blinklabs-io/adder/plugin"

func init() {
	plugin.Register(plugin.PluginEntry{
		Type: plugin.PluginTypeInput, Name: "kafka", Description: "consume published Adder events with ordered offset commits",
		NewFromOptionsFunc: func(v plugin.Options) (plugin.ManagedPlugin, error) {
			return New(Config{
				Brokers: plugin.SplitAndTrim(v.String("brokers")), Topic: v.String("topic"), Group: v.String("group"),
				Username: v.String("username"), Password: v.String("password"), TLS: v.Bool("tls"),
			})
		},
		Options: []plugin.PluginOption{
			{Name: "brokers", Type: plugin.PluginOptionTypeString, Description: "comma-separated Kafka bootstrap addresses", DefaultValue: "127.0.0.1:9092"},
			{Name: "topic", Type: plugin.PluginOptionTypeString, Description: "Kafka topic", DefaultValue: "adder.events"},
			{Name: "group", Type: plugin.PluginOptionTypeString, Description: "consumer group for this application", DefaultValue: ""},
			{Name: "username", Type: plugin.PluginOptionTypeString, Description: "optional SASL PLAIN username", DefaultValue: ""},
			{Name: "password", Type: plugin.PluginOptionTypeString, Description: "optional SASL PLAIN password", DefaultValue: ""},
			{Name: "tls", Type: plugin.PluginOptionTypeBool, Description: "use TLS for broker connections", DefaultValue: false},
		},
	})
}
