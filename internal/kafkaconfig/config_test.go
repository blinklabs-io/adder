// Copyright 2027 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafkaconfig

import (
	"context"
	"crypto/tls"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/sasl"
)

func TestMSKCredentials(t *testing.T) {
	provider := aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
		return aws.Credentials{
			AccessKeyID: "test-id", SecretAccessKey: "test-signing-key", SessionToken: "test-token",
		}, ctx.Err()
	})
	retrieve := mskCredentials(provider)
	auth, err := retrieve(t.Context())
	require.NoError(t, err)
	require.Equal(t, "test-id", auth.AccessKey)
	require.Equal(t, "test-signing-key", auth.SecretKey)
	require.Equal(t, "test-token", auth.SessionToken)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	auth, err = retrieve(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, auth)
}

func TestKafkaTransportWithoutIAM(t *testing.T) {
	// Invalid AWS settings must not affect clients that do not use IAM.
	t.Setenv("AWS_MAX_ATTEMPTS", "invalid")
	for _, tc := range []struct {
		name       string
		auth       Auth
		tls, plain bool
	}{
		{"plaintext", Auth{}, false, false},
		{"TLS", Auth{TLS: true}, true, false},
		{"SASL PLAIN", Auth{TLS: true, Username: "service", Password: "pass"}, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			brokers := []string{"broker:9092"}
			require.NoError(t, tc.auth.Validate(brokers, "events"))
			opts, err := tc.auth.Options(t.Context(), brokers)
			require.NoError(t, err)
			client, err := kgo.NewClient(opts...)
			require.NoError(t, err)
			defer client.Close()
			transport := client.OptValue(kgo.DialTLSConfig).(*tls.Config)
			if tc.tls {
				require.NotNil(t, transport)
				require.Equal(t, uint16(tls.VersionTLS12), transport.MinVersion)
				require.False(t, transport.InsecureSkipVerify)
			} else {
				require.Nil(t, transport)
			}
			mechanisms := client.OptValue(kgo.SASL).([]sasl.Mechanism)
			if !tc.plain {
				require.Empty(t, mechanisms)
				return
			}
			require.Len(t, mechanisms, 1)
			require.Equal(t, "PLAIN", mechanisms[0].Name())
			_, payload, err := mechanisms[0].Authenticate(t.Context(), brokers[0])
			require.NoError(t, err)
			require.Equal(t, []byte("\x00service\x00pass"), payload)
		})
	}
}
