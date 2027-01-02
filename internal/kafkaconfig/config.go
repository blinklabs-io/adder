// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

// Package kafkaconfig shares connection checks between Kafka plugins.
package kafkaconfig

import (
	"crypto/tls"
	"errors"
	"fmt"
	"strings"

	"github.com/blinklabs-io/adder/plugin"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/plain"
)

func validateBrokers(brokers []string) error {
	if len(brokers) == 0 {
		return errors.New("brokers must contain at least one host:port")
	}
	for i, broker := range brokers {
		if err := plugin.ValidateHostPort(broker); err != nil {
			return fmt.Errorf("brokers entry %d: %w", i+1, err)
		}
	}
	return nil
}

func validateTopic(topic string) error {
	if topic == "" || len(topic) > 249 || topic == "." || topic == ".." || strings.Trim(topic, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != "" {
		return errors.New("topic must be 1-249 ASCII letters, digits, dots, underscores, or hyphens, excluding dot-only names")
	}
	return nil
}

// Validate checks endpoints and authentication before connecting.
func Validate(brokers []string, topic, username, password string, secure bool) error {
	if err := validateBrokers(brokers); err != nil {
		return err
	}
	if err := validateTopic(topic); err != nil {
		return err
	}
	if (username == "") != (password == "") {
		return errors.New("username and password must both be set for SASL PLAIN")
	}
	if username != "" && !secure {
		return errors.New("tls must be enabled for SASL PLAIN credentials")
	}
	return nil
}

// Options configures the transport for a validated client.
func Options(brokers []string, username, password string, secure bool) []kgo.Opt {
	opts := []kgo.Opt{kgo.SeedBrokers(brokers...)}
	if secure {
		opts = append(opts, kgo.DialTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}))
	}
	if username != "" {
		opts = append(opts, kgo.SASL(plain.Auth{User: username, Pass: password}.AsMechanism()))
	}
	return opts
}
