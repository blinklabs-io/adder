// Copyright 2027 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafkatest_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/input/chainsync"
	"github.com/blinklabs-io/adder/input/kafka"
	"github.com/blinklabs-io/adder/internal/kafkatest"
	producer "github.com/blinklabs-io/adder/output/kafka"
	"github.com/blinklabs-io/gouroboros/cbor"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kfake"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
	"github.com/twmb/franz-go/pkg/kversion"
)

// Only this test binary trusts the loopback certificate. The clients still
// verify the certificate and host using their normal TLS configuration.
var trustBroker sync.Once

type mskBroker struct {
	*kfake.Cluster
	probe     *kgo.Client
	denied    atomic.Bool
	rotated   atomic.Bool
	refreshed atomic.Bool
	expires   atomic.Int64
	stale     chan struct{}
}

func newMSKBroker(t *testing.T) *mskBroker {
	t.Helper()
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	t.Setenv("GODEBUG", os.Getenv("GODEBUG")+",x509usefallbackroots=1")
	trustBroker.Do(func() {
		roots := x509.NewCertPool()
		roots.AddCert(cert.Certificate())
		x509.SetFallbackRoots(roots)
	})
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1), kfake.SeedTopics(1, "feed"),
		kfake.TLS(&tls.Config{Certificates: cert.TLS.Certificates, MinVersion: tls.VersionTLS12}))
	require.NoError(t, err)
	t.Cleanup(cluster.Close)
	probe, err := kgo.NewClient(kgo.SeedBrokers(cluster.ListenAddrs()...), kgo.DialTLS(),
		kgo.MaxVersions(kversion.V3_7_0()), kgo.DefaultProduceTopic("feed"))
	require.NoError(t, err)
	t.Cleanup(probe.Close)
	b := &mskBroker{Cluster: cluster, probe: probe, stale: make(chan struct{}, 1)}

	// Only the local container credential endpoint can supply an identity.
	for _, key := range []string{
		"AWS_ACCESS_KEY_ID", "AWS_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY", "AWS_SECRET_KEY",
		"AWS_SESSION_TOKEN", "AWS_PROFILE", "AWS_DEFAULT_PROFILE", "AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_ROLE_ARN", "AWS_CONTAINER_CREDENTIALS_RELATIVE_URI", "AWS_CONTAINER_AUTHORIZATION_TOKEN",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE",
	} {
		t.Setenv(key, "")
	}
	t.Setenv("AWS_CONFIG_FILE", filepath.Join(t.TempDir(), "config"))
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "credentials"))
	t.Setenv("AWS_EC2_METADATA_DISABLED", "true")
	t.Setenv("AWS_REGION", "us-east-1")
	endpoint := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		token := "first"
		expiry := time.Now().Add(time.Second)
		if b.rotated.Load() {
			token = "second"
			expiry = time.Now().Add(time.Hour)
		} else {
			b.expires.Store(expiry.UnixNano())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"AccessKeyId":"key-%s","SecretAccessKey":"test-only","Token":"%s","Expiration":%q}`, token, token, expiry.UTC().Format(time.RFC3339Nano))
	}))
	t.Cleanup(endpoint.Close)
	t.Setenv("AWS_CONTAINER_CREDENTIALS_FULL_URI", endpoint.URL)

	// kfake has no IAM verifier. Check the actual SASL frames reaching the
	// broker, leaving signature generation to franz-go.
	cluster.ControlKey(int16(kmsg.SASLHandshake), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		resp := req.ResponseKind().(*kmsg.SASLHandshakeResponse)
		resp.SupportedMechanisms = []string{"AWS_MSK_IAM"}
		if req.(*kmsg.SASLHandshakeRequest).Mechanism != "AWS_MSK_IAM" {
			resp.ErrorCode = kerr.UnsupportedSaslMechanism.Code
		}
		return resp, nil, true
	})
	cluster.ControlKey(int16(kmsg.SASLAuthenticate), func(req kmsg.Request) (kmsg.Response, error, bool) {
		cluster.KeepControl()
		resp := req.ResponseKind().(*kmsg.SASLAuthenticateResponse)
		token := "first"
		if b.rotated.Load() {
			token = "second"
		}
		var fields map[string]string
		err := json.Unmarshal(req.(*kmsg.SASLAuthenticateRequest).SASLAuthBytes, &fields)
		if token == "second" && fields["x-amz-security-token"] == "first" {
			select {
			case b.stale <- struct{}{}:
			default:
			}
		}
		if err != nil || fields["action"] != "kafka-cluster:Connect" || fields["x-amz-security-token"] != token ||
			!strings.HasPrefix(fields["x-amz-credential"], "key-"+token+"/") || fields["x-amz-signature"] == "" || b.denied.Load() {
			resp.ErrorCode = kerr.SaslAuthenticationFailed.Code
		} else {
			if token == "second" {
				b.refreshed.Store(true)
			}
			resp.SASLAuthBytes = []byte(`{"version":"2020_10_22"}`)
		}
		return resp, nil, true
	})
	return b
}

func TestMSKReconnect(t *testing.T) {
	b := newMSKBroker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cfg := kafka.Config{Brokers: b.ListenAddrs(), Group: "reports", Topic: "feed", TLS: true, MSKIAM: true}
	out := producer.New(producer.WithBrokers(cfg.Brokers...), producer.WithTopic(cfg.Topic),
		producer.WithTLS(true), producer.WithMSKIAM(true), producer.WithEventTypes(map[string]bool{event.TypeTransaction: true}))
	b.denied.Store(true)
	require.ErrorIs(t, out.StartContext(ctx), kerr.SaslAuthenticationFailed)
	require.NoError(t, out.Stop())
	b.denied.Store(false)
	in, err := kafka.New(cfg)
	require.NoError(t, err)
	fees := make(chan uint64, 3)
	in.SetDeliveryHandler(func(ctx context.Context, e event.Event) error {
		select {
		case fees <- e.Payload.(event.TransactionEvent).Fee:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})
	require.NoError(t, in.StartContext(ctx))
	defer func() { require.NoError(t, in.Stop()) }()
	require.NoError(t, out.StartContext(ctx))
	defer func() { require.NoError(t, out.Stop()) }()
	send := func(fee uint64) {
		t.Helper()
		select {
		case out.InputChan() <- event.New(event.TypeTransaction, time.Now(), nil, event.TransactionEvent{Fee: fee}):
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
		select {
		case got := <-fees:
			require.Equal(t, fee, got)
		case <-b.stale:
			t.Fatal("broker received the expired session token on reconnect")
		case err := <-out.ErrorChan():
			t.Fatal(err)
		case <-in.Failed():
			t.Fatal(in.Failure())
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
	send(41)
	kafkatest.WaitForOffset(t, b.probe, cfg.Topic, cfg.Group, 1)
	require.Positive(t, b.expires.Load())
	<-time.After(time.Until(time.Unix(0, b.expires.Load())))
	b.rotated.Store(true)
	// Cut both connections before publishing again. The broker now refuses
	// any client still presenting the first session.
	disconnected := make(chan struct{})
	b.ControlKey(int16(kmsg.Fetch), func(kmsg.Request) (kmsg.Response, error, bool) {
		close(disconnected)
		return nil, io.EOF, true
	})
	select {
	case <-disconnected:
	case <-ctx.Done():
		t.Fatal("no fetch after the first transaction")
	}
	b.ControlKey(int16(kmsg.Produce), func(kmsg.Request) (kmsg.Response, error, bool) { return nil, io.EOF, true })
	send(42)
	require.True(t, b.refreshed.Load(), "broker did not observe the replacement session")
	kafkatest.WaitForOffset(t, b.probe, cfg.Topic, cfg.Group, 2)
}

func TestMSKReplayDenied(t *testing.T) {
	b := newMSKBroker(t)
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	cfg := kafka.Config{
		Brokers: b.ListenAddrs(), Group: "worker", Topic: "feed", TLS: true, MSKIAM: true,
		Replay: &kafka.ReplayConfig{RecordingID: "chain", StatePath: filepath.Join(t.TempDir(), "worker.db")},
	}
	var applied []uint64
	var restored string
	cfg.Replay.Apply = func(_ context.Context, previous []byte, r chainsync.Record, _ []event.Event) ([]byte, error) {
		applied = append(applied, r.Sequence)
		if r.Kind == chainsync.RecordRollback {
			restored = string(previous)
		}
		return []byte("applied start"), nil
	}
	start := func() (*kafka.Input, error) {
		t.Helper()
		in, err := kafka.New(cfg)
		require.NoError(t, err)
		in.SetDeliveryHandler(func(context.Context, event.Event) error { return nil })
		t.Cleanup(func() { require.NoError(t, in.Stop()) })
		return in, in.StartContext(ctx)
	}
	publish := func(seq uint64, kind string) {
		t.Helper()
		raw, err := cbor.Encode(&chainsync.Record{
			Version: chainsync.RecordVersion, RecordingID: "chain", NetworkMagic: 42,
			Sequence: seq, Kind: kind, UnixNano: 123,
		})
		require.NoError(t, err)
		require.NoError(t, b.probe.ProduceSync(ctx, &kgo.Record{Value: raw}).FirstErr())
	}
	publish(0, chainsync.RecordStart)
	first, err := start()
	require.NoError(t, err)
	kafkatest.WaitForOffset(t, b.probe, cfg.Topic, cfg.Group, 1)
	require.NoError(t, first.Stop())
	require.Equal(t, []uint64{0}, applied)
	publish(1, chainsync.RecordRollback)
	b.denied.Store(true)
	_, err = start()
	require.ErrorIs(t, err, kerr.SaslAuthenticationFailed)
	offset, err := kafkatest.Committed(ctx, b.probe, cfg.Topic, cfg.Group)
	require.NoError(t, err)
	require.Equal(t, int64(1), offset)
	b.denied.Store(false)
	resumed, err := start()
	require.NoError(t, err)
	kafkatest.WaitForOffset(t, b.probe, cfg.Topic, cfg.Group, 2)
	require.NoError(t, resumed.Stop())
	require.Equal(t, []uint64{0, 1}, applied)
	require.Equal(t, "applied start", restored)
}
