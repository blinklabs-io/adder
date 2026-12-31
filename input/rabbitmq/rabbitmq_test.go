// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package rabbitmq

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/plugin"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

func TestInputConfiguration(t *testing.T) {
	secret := t.Name()
	userInfo := url.UserPassword(secret, secret).String()
	for name, cfg := range map[string]map[string]any{
		"missing queue": nil,
		"blank queue":   {"queue": " "},
		"too long":      {"queue": strings.Repeat("x", 256)},
		"unlimited":     {"queue": "events", "prefetch": 0},
		"negative":      {"queue": "events", "prefetch": -1},
		"overflow":      {"queue": "events", "prefetch": 65536},
		"wrong scheme":  {"queue": "events", "url": "http://" + userInfo + "@example.invalid/"},
		"invalid port":  {"queue": "events", "url": "amqp://" + userInfo + "@example.invalid:65536/"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := plugin.GetPlugin(plugin.PluginTypeInput, "rabbitmq", cfg)
			require.Error(t, err)
			require.NotContains(t, err.Error(), secret)
		})
	}
	_, err := plugin.GetPlugin(plugin.PluginTypeInput, "rabbitmq", map[string]any{
		"queue": strings.Repeat("x", 255), "prefetch": 65535,
	})
	if err != nil {
		t.Fatalf("legal AMQP queue or prefetch maximum rejected: %v", err)
	}
	p, err := plugin.GetPlugin(plugin.PluginTypeInput, "rabbitmq", map[string]any{"queue": "events"})
	require.NoError(t, err)
	r := p.(*RabbitMQInput)
	require.Equal(t, plugin.PluginTypeInput, r.Role())
	require.Equal(t, 1, r.cfg.Prefetch)
	require.ErrorContains(t, r.StartContext(t.Context()), "delivery handler")
	require.NoError(t, r.Stop())
	require.NoError(t, r.Stop())
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, r.StartContext(cancelled), context.Canceled)
}

func TestStopInterruptsAMQPHandshake(t *testing.T) {
	r := &RabbitMQInput{cfg: Config{URL: "amqp://localhost/", Queue: "events", Prefetch: 1}}
	client, server := net.Pipe()
	defer server.Close()
	require.NoError(t, server.SetReadDeadline(time.Now().Add(3*time.Second)))
	started := make(chan error, 1)
	go func() {
		started <- r.StartRun(t.Context(), plugin.BaseConfig{}, func(ctx context.Context) error {
			return r.connect(ctx, func(context.Context, string, string) (net.Conn, error) { return client, nil })
		}, plugin.ShutdownHooks{})
	}()
	header := make([]byte, 8)
	_, err := io.ReadFull(server, header)
	require.NoError(t, err)
	require.Equal(t, []byte("AMQP\x00\x00\x09\x01"), header)
	stopped := make(chan error, 1)
	go func() { stopped <- r.Stop() }()
	select {
	case err := <-stopped:
		require.NoError(t, err)
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not interrupt handshake")
	}
	require.ErrorIs(t, <-started, context.Canceled)
	require.NoError(t, r.Failure())
}

type acknowledger struct {
	calls []string
	err   error
}

func (a *acknowledger) Ack(tag uint64, multiple bool) error {
	if tag != 42 || multiple {
		return errors.New("expected a single delivery tag")
	}
	a.calls = append(a.calls, "ack")
	return a.err
}

func (a *acknowledger) Reject(tag uint64, requeue bool) error {
	if tag != 42 || requeue {
		return errors.New("expected reject without requeue")
	}
	a.calls = append(a.calls, "reject")
	return a.err
}

func (a *acknowledger) Nack(uint64, bool, bool) error {
	a.calls = append(a.calls, "nack")
	return errors.New("unexpected nack")
}

func rollback(slot uint64) event.Event {
	return event.New(event.TypeRollback, time.Unix(100, 0).UTC(), nil, event.RollbackEvent{
		SlotNumber: slot, BlockHash: strings.Repeat("ab", 32),
	})
}

func TestDeliveryDisposition(t *testing.T) {
	valid := []byte(`{
		"type":"input.rollback","timestamp":"1970-01-01T00:01:40Z",
		"payload":{"slotNumber":42,"blockHash":"` + strings.Repeat("ab", 32) + `"}
	}`)
	retry := errors.New("handler failed")
	lost := errors.New("channel closed")
	for _, tc := range []struct {
		name                  string
		body                  []byte
		handlerErr, brokerErr error
		cancelDuringHandling  bool
		want                  []string
		wantErr               error
	}{
		{name: "processed", body: valid, want: []string{"handle", "ack"}},
		{name: "recoverable failure", body: valid, handlerErr: retry, want: []string{"handle"}, wantErr: retry},
		{name: "cancellation before ack", body: valid, cancelDuringHandling: true, want: []string{"handle"}, wantErr: context.Canceled},
		{name: "ack failed", body: valid, brokerErr: lost, want: []string{"handle", "ack"}, wantErr: lost},
		{name: "malformed", body: []byte("sensitive"), want: []string{"reject"}},
		{name: "reject failed", brokerErr: lost, want: []string{"reject"}, wantErr: lost},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			r := &RabbitMQInput{}
			a := &acknowledger{err: tc.brokerErr}
			r.SetDeliveryHandler(func(_ context.Context, e event.Event) error {
				require.Equal(t, rollback(42), e)
				a.calls = append(a.calls, "handle")
				if tc.cancelDuringHandling {
					cancel()
				}
				return tc.handlerErr
			})
			require.NoError(t, r.StartRun(ctx, plugin.BaseConfig{}, func(context.Context) error { return nil }, plugin.ShutdownHooks{}))
			defer func() { require.NoError(t, r.Stop()) }()
			err := r.handle(ctx, amqp.Delivery{Acknowledger: a, DeliveryTag: 42, Body: tc.body})
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("%s: delivery returned %v, want %v", tc.name, err, tc.wantErr)
			}
			if !slices.Equal(a.calls, tc.want) {
				t.Fatalf("%s: delivery actions %v, want %v", tc.name, a.calls, tc.want)
			}
			if tc.name == "malformed" {
				select {
				case err := <-r.ErrorChan():
					require.ErrorContains(t, err, "without requeue")
					require.NotContains(t, err.Error(), "sensitive")
				default:
					t.Fatal("missing rejection diagnostic")
				}
			}
		})
	}
}

func TestConsumerTerminatesOnFailure(t *testing.T) {
	body, err := json.Marshal(rollback(42))
	require.NoError(t, err)
	for _, tc := range []struct {
		closed     bool
		body       []byte
		handlerErr error
		want       string
	}{
		{closed: true, want: "deliveries closed"},
		{body: body, handlerErr: errors.New("handler failed"), want: "handler failed"},
		{body: body, want: "acknowledge RabbitMQ delivery"},
		{body: nil, want: "reject RabbitMQ delivery"},
	} {
		t.Run(tc.want, func(t *testing.T) {
			r := &RabbitMQInput{}
			r.SetDeliveryHandler(func(context.Context, event.Event) error { return tc.handlerErr })
			deliveries := make(chan amqp.Delivery, 1)
			require.NoError(t, r.StartRun(t.Context(), plugin.BaseConfig{}, func(ctx context.Context) error {
				r.Go(func() { r.consume(ctx, deliveries) })
				return nil
			}, plugin.ShutdownHooks{}))
			defer func() { require.NoError(t, r.Stop()) }()
			if tc.closed {
				close(deliveries)
			} else {
				deliveries <- amqp.Delivery{
					DeliveryTag: 42, Body: tc.body,
					Acknowledger: &acknowledger{err: errors.New("channel closed")},
				}
			}
			select {
			case <-r.Failed():
				require.ErrorContains(t, r.Failure(), tc.want)
			case <-time.After(2 * time.Second):
				t.Fatal("missing terminal error")
			}
		})
	}
}
