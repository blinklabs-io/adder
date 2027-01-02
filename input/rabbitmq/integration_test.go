// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package rabbitmq_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/event"
	eventfilter "github.com/blinklabs-io/adder/filter/event"
	"github.com/blinklabs-io/adder/input/rabbitmq"
	"github.com/blinklabs-io/adder/output/embedded"
	publisher "github.com/blinklabs-io/adder/output/rabbitmq"
	"github.com/blinklabs-io/adder/pipeline"
	"github.com/blinklabs-io/adder/plugin"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
)

func broker(t *testing.T) (string, *amqp.Channel) {
	t.Helper()
	url := os.Getenv("ADDER_TEST_RABBITMQ_URL")
	if url == "" {
		t.Skip("set ADDER_TEST_RABBITMQ_URL to run against a local broker")
	}
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal("RabbitMQ test connection failed")
	}
	t.Cleanup(func() { _ = conn.CloseDeadline(time.Now().Add(time.Second)) })
	ch, err := conn.Channel()
	require.NoError(t, err)
	return url, ch
}

func queue(t *testing.T, ch *amqp.Channel, dead string) string {
	t.Helper()
	args := amqp.Table{"x-expires": int32(120000)}
	if dead != "" {
		args["x-dead-letter-exchange"] = ""
		args["x-dead-letter-routing-key"] = dead
	}
	q, err := ch.QueueDeclare("adder-input-"+rand.Text(), true, false, false, false, args)
	require.NoError(t, err)
	t.Cleanup(func() {
		if _, err := ch.QueueDelete(q.Name, false, false, false); err != nil {
			t.Errorf("delete test queue: %v", err)
		}
	})
	return q.Name
}

func inspectQueue(ch *amqp.Channel, name string) (amqp.Queue, error) {
	return ch.QueueDeclarePassive(name, true, false, false, false, nil)
}

func publish(t *testing.T, ch *amqp.Channel, name string, body []byte) {
	t.Helper()
	require.NoError(t, ch.PublishWithContext(t.Context(), "", name, false, false, amqp.Publishing{
		ContentType: "application/json", Body: body,
	}))
}

func receive[T any](t *testing.T, messages <-chan T) T {
	t.Helper()
	select {
	case value, ok := <-messages:
		require.True(t, ok, "channel closed before delivery")
		return value
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for RabbitMQ")
		var zero T
		return zero
	}
}

func TestRabbitMQRoundTrip(t *testing.T) {
	url, ch := broker(t)
	dead := queue(t, ch, "")
	name := queue(t, ch, dead)
	rejected, err := ch.Consume(dead, "", true, false, false, false, nil)
	require.NoError(t, err)
	source, err := rabbitmq.New(rabbitmq.Config{URL: url, Queue: name, Prefetch: 1})
	require.NoError(t, err)
	match, err := eventfilter.Compile([]string{event.TypeRollback})
	require.NoError(t, err)
	seen := make(chan event.Event, 2)
	p := pipeline.New()
	processed := make(chan event.Event, 2)
	p.RegisterObserver(processed)
	p.AddInput(source)
	p.AddFilteredOutput(embedded.New(embedded.WithContextCallbackFunc(func(ctx context.Context, e event.Event) error {
		select {
		case seen <- e:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	})), match)
	require.NoError(t, p.StartContext(t.Context()))
	t.Cleanup(func() { require.NoError(t, p.Stop()) })
	require.Nil(t, source.OutputChan())
	out := publisher.New(
		publisher.WithURL(url),
		publisher.WithRoutingKey(name),
		publisher.WithEventTypes(map[string]bool{event.TypeRollback: true, event.TypeTransaction: true}),
	)
	if err := out.StartContext(t.Context()); err != nil {
		t.Fatal("start RabbitMQ test publisher failed")
	}
	t.Cleanup(func() { require.NoError(t, out.Stop()) })

	publish(t, ch, name, []byte("malformed"))
	require.Equal(t, "malformed", string(receive(t, rejected).Body))

	// A single credit means this miss must be settled before the rollback
	// can reach the output. A rejection would appear in the dead-letter queue.
	now := time.Now().UTC()
	out.InputChan() <- event.New(event.TypeTransaction, now, nil, event.TransactionEvent{Fee: 1})
	point := event.RollbackEvent{SlotNumber: 42, BlockHash: strings.Repeat("ab", 32)}
	out.InputChan() <- event.New(event.TypeRollback, now, nil, point)
	require.Equal(t, event.TypeTransaction, receive(t, processed).Type)
	got := receive(t, seen)
	require.Equal(t, event.TypeRollback, got.Type)
	require.Equal(t, point, got.Payload)
	require.Equal(t, now, got.Timestamp)
	require.Equal(t, event.TypeRollback, receive(t, processed).Type)

	// Wait for a further disposition to prove the rollback was acknowledged.
	publish(t, ch, name, []byte("marker"))
	require.Equal(t, "marker", string(receive(t, rejected).Body))
	require.NoError(t, p.Stop())
	require.NoError(t, p.Failure())
	state, err := inspectQueue(ch, name)
	require.NoError(t, err)
	require.Zero(t, state.Messages)
	require.Empty(t, seen)
}

func TestRabbitMQConfiguredPrefetch(t *testing.T) {
	url, ch := broker(t)
	name := queue(t, ch, "")
	// Wait for every publish to reach the queue before measuring how much
	// credit the consumer uses while its first handler is blocked.
	for range 3 {
		publish(t, ch, name, []byte(`{"type":"input.rollback","timestamp":"2026-01-01T00:00:00Z","payload":{"slotNumber":0,"blockHash":""}}`))
	}
	require.Eventually(t, func() bool {
		state, err := inspectQueue(ch, name)
		return err == nil && state.Messages == 3
	}, 5*time.Second, 20*time.Millisecond, "fixture messages did not reach the queue")
	source, err := plugin.GetPlugin(plugin.PluginTypeInput, "rabbitmq", map[string]any{
		"url": url, "queue": name, "prefetch": 2,
	})
	require.NoError(t, err)
	entered := make(chan struct{}, 1)
	source.(plugin.AcknowledgingInput).SetDeliveryHandler(func(ctx context.Context, _ event.Event) error {
		select {
		case entered <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		<-ctx.Done()
		return ctx.Err()
	})
	require.NoError(t, source.StartContext(t.Context()))
	t.Cleanup(func() { require.NoError(t, source.Stop()) })
	receive(t, entered)
	state, err := inspectQueue(ch, name)
	require.NoError(t, err)
	if state.Messages != 1 {
		t.Fatalf("prefetch 2 with a blocked handler left %d of 3 messages ready, want 1", state.Messages)
	}
}

func TestRabbitMQRedelivery(t *testing.T) {
	for _, stop := range []bool{false, true} {
		name := "handler failure"
		if stop {
			name = "stop before acknowledgement"
		}
		t.Run(name, func(t *testing.T) {
			url, ch := broker(t)
			q := queue(t, ch, "")
			source, err := rabbitmq.New(rabbitmq.Config{URL: url, Queue: q, Prefetch: 1})
			require.NoError(t, err)
			entered := make(chan event.Event, 1)
			release := make(chan struct{})
			failure := errors.New("downstream unavailable")
			source.SetDeliveryHandler(func(ctx context.Context, e event.Event) error {
				entered <- e
				select {
				case <-release:
					return failure
				case <-ctx.Done():
					return nil
				}
			})
			require.NoError(t, source.StartContext(t.Context()))
			t.Cleanup(func() { require.NoError(t, source.Stop()) })
			evt := event.New(event.TypeRollback, time.Now().UTC(), nil, event.RollbackEvent{})
			body, err := json.Marshal(evt)
			require.NoError(t, err)
			publish(t, ch, q, body)
			require.Equal(t, evt, receive(t, entered))
			publish(t, ch, q, []byte("next"))
			require.Eventually(t, func() bool {
				state, err := inspectQueue(ch, q)
				return err == nil && state.Messages == 1
			}, 10*time.Second, 20*time.Millisecond, "second message must remain ready while handler holds the only credit")
			if !stop {
				close(release)
				select {
				case <-source.Failed():
					require.ErrorIs(t, source.Failure(), failure)
				case <-time.After(10 * time.Second):
					t.Fatal("handler failure not reported")
				}
			}
			require.NoError(t, source.Stop())
			if stop {
				require.NoError(t, source.Failure())
			}
			require.Eventually(t, func() bool {
				state, err := inspectQueue(ch, q)
				return err == nil && state.Consumers == 0 && state.Messages == 2
			}, 10*time.Second, 20*time.Millisecond)
			deliveries, err := ch.Consume(q, "", false, false, false, false, nil)
			require.NoError(t, err)
			type message struct {
				body        string
				redelivered bool
			}
			var got []message
			for range 2 {
				d := receive(t, deliveries)
				got = append(got, message{string(d.Body), d.Redelivered})
				require.NoError(t, d.Ack(false))
			}
			require.ElementsMatch(t, []message{{string(body), true}, {"next", false}}, got)
		})
	}
}
