// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import "github.com/blinklabs-io/adder/plugin"

func init() {
	plugin.Register(plugin.PluginEntry{
		Type: plugin.PluginTypeInput, Name: "kafka", Description: "consume published Adder events with ordered offset commits",
		NewFromOptionsFunc: func(v plugin.Options) (plugin.ManagedPlugin, error) {
			var replay *ReplayConfig
			if id, path := v.String("recording-id"), v.String("state-path"); id != "" || path != "" {
				replay = &ReplayConfig{RecordingID: id, StatePath: path}
			}
			return New(Config{
				Replay:  replay,
				Brokers: plugin.SplitAndTrim(v.String("brokers")), Topic: v.String("topic"), Group: v.String("group"),
				Username: v.String("username"), Password: v.String("password"), TLS: v.Bool("tls"),
				MSKIAM: v.Bool("msk-iam"),
			})
		},
		Options: []plugin.PluginOption{
			{Name: "brokers", Type: plugin.PluginOptionTypeString, Description: "comma-separated Kafka bootstrap addresses", DefaultValue: "127.0.0.1:9092"},
			{Name: "topic", Type: plugin.PluginOptionTypeString, Description: "Kafka topic", DefaultValue: "adder.events"},
			{Name: "group", Type: plugin.PluginOptionTypeString, Description: "consumer group for this application", DefaultValue: ""},
			{Name: "username", Type: plugin.PluginOptionTypeString, Description: "optional SASL PLAIN username", DefaultValue: ""},
			{Name: "password", Type: plugin.PluginOptionTypeString, Description: "optional SASL PLAIN password", DefaultValue: ""},
			{Name: "recording-id", Type: plugin.PluginOptionTypeString, Description: "ChainSync recording to replay instead of published events", DefaultValue: ""},
			{Name: "state-path", Type: plugin.PluginOptionTypeString, Description: "SQLite checkpoint file for this replay worker", DefaultValue: ""},
			{Name: "tls", Type: plugin.PluginOptionTypeBool, Description: "use TLS for broker connections", DefaultValue: false},
			{Name: "msk-iam", Type: plugin.PluginOptionTypeBool, Description: "use Amazon MSK IAM with the default AWS credential chain (requires TLS)", DefaultValue: false},
		},
	})
}
