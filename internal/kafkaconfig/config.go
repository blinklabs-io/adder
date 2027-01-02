// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

// Package kafkaconfig shares connection checks between Kafka plugins.
package kafkaconfig

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"

	sdk "github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl/aws"
	"github.com/twmb/franz-go/pkg/sasl/plain"
)

// Auth selects transport security and optional SASL authentication.
type Auth struct {
	Username, Password string
	TLS, MSKIAM        bool
}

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
func (a Auth) Validate(brokers []string, topic string) error {
	if err := validateBrokers(brokers); err != nil {
		return err
	}
	if err := validateTopic(topic); err != nil {
		return err
	}
	if a.MSKIAM {
		if !a.TLS {
			return errors.New("tls must be enabled for MSK IAM")
		}
		if a.Username != "" || a.Password != "" {
			return errors.New("msk-iam cannot be combined with a Kafka username or password")
		}
	}
	if (a.Username == "") != (a.Password == "") {
		return errors.New("username and password must both be set for SASL PLAIN")
	}
	if a.Username != "" && !a.TLS {
		return errors.New("tls must be enabled for SASL PLAIN credentials")
	}
	return nil
}

// Options configures the transport for a validated client.
func (a Auth) Options(ctx context.Context, brokers []string) ([]kgo.Opt, error) {
	opts := []kgo.Opt{kgo.SeedBrokers(brokers...)}
	if a.TLS {
		opts = append(opts, kgo.DialTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}))
	}
	if a.MSKIAM {
		cfg, err := awsconfig.LoadDefaultConfig(ctx)
		if err != nil {
			return nil, fmt.Errorf("load AWS configuration: %w", err)
		}
		mechanism := aws.ManagedStreamingIAM(mskCredentials(cfg.Credentials))
		opts = append(opts, kgo.SASL(mechanism))
	} else if a.Username != "" {
		opts = append(opts, kgo.SASL(plain.Auth{User: a.Username, Pass: a.Password}.AsMechanism()))
	}
	return opts, nil
}

// Retrieve on each authentication so the SDK can refresh expired sessions.
func mskCredentials(provider sdk.CredentialsProvider) func(context.Context) (aws.Auth, error) {
	return func(ctx context.Context) (aws.Auth, error) {
		creds, err := provider.Retrieve(ctx)
		if err != nil {
			return aws.Auth{}, fmt.Errorf("retrieve MSK IAM credentials: %w", err)
		}
		return aws.Auth{
			AccessKey:    creds.AccessKeyID,
			SecretKey:    creds.SecretAccessKey,
			SessionToken: creds.SessionToken,
		}, nil
	}
}
