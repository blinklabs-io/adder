// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

// Package rabbitmq consumes Adder events with manual AMQP acknowledgements.
package rabbitmq

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/plugin"
	amqp "github.com/rabbitmq/amqp091-go"
)

// Config selects an existing queue. Prefetch limits outstanding deliveries
// per consumer and must be between 1 and 65535, inclusive.
type Config struct {
	URL      string
	Queue    string
	Prefetch int
}

// RabbitMQInput serializes deliveries to a synchronous handler.
type RabbitMQInput struct {
	plugin.Base
	cfg     Config
	handler plugin.DeliveryHandler
}

var _ plugin.AcknowledgingInput = (*RabbitMQInput)(nil)

// New validates the configuration without opening a connection.
func New(cfg Config) (*RabbitMQInput, error) {
	u, err := url.Parse(cfg.URL)
	if err != nil || u.Hostname() == "" || (u.Scheme != "amqp" && u.Scheme != "amqps") || u.Fragment != "" {
		return nil, errors.New("RabbitMQ requires an amqp:// or amqps:// broker URL")
	}
	uri, err := amqp.ParseURI(cfg.URL)
	if err != nil || uri.Port < 1 || uri.Port > math.MaxUint16 {
		return nil, errors.New("invalid RabbitMQ port or URI parameters")
	}
	if strings.TrimSpace(cfg.Queue) == "" || len(cfg.Queue) > 255 {
		return nil, errors.New("RabbitMQ queue must contain 1 to 255 bytes")
	}
	// AMQP encodes the count as a short; zero requests unlimited credit.
	if cfg.Prefetch < 1 || cfg.Prefetch > math.MaxUint16 {
		return nil, errors.New("RabbitMQ prefetch must be between 1 and 65535")
	}
	return &RabbitMQInput{cfg: cfg}, nil
}

// Role identifies the plugin as an input.
func (r *RabbitMQInput) Role() plugin.PluginType { return plugin.PluginTypeInput }

// SetDeliveryHandler sets the handler before startup. The handler must respect
// cancellation and return nil only when the delivery can be acknowledged.
func (r *RabbitMQInput) SetDeliveryHandler(handler plugin.DeliveryHandler) {
	r.handler = handler
}

// StartContext starts a single consumer for the lifetime of ctx.
func (r *RabbitMQInput) StartContext(ctx context.Context) error {
	return r.StartRun(ctx, plugin.BaseConfig{}, r.start, plugin.ShutdownHooks{})
}

// Stop cancels the active handler and waits for it to exit.
func (r *RabbitMQInput) Stop() error { return r.Shutdown(plugin.ShutdownHooks{}) }

func (r *RabbitMQInput) start(ctx context.Context) error {
	if r.handler == nil {
		return errors.New("RabbitMQ input requires a delivery handler")
	}
	return r.connect(ctx, (&net.Dialer{Timeout: 5 * time.Second}).DialContext)
}

type boundedConn struct{ net.Conn }

func (c boundedConn) Write(p []byte) (int, error) {
	if err := c.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return 0, err
	}
	return c.Conn.Write(p)
}

func (r *RabbitMQInput) connect(ctx context.Context, dial func(context.Context, string, string) (net.Conn, error)) error {
	// The client clears handshake deadlines before channel.open, basic.qos
	// and basic.consume. Bound all setup RPCs and let Stop interrupt each one.
	setup, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var raw net.Conn
	var stopSetup func() bool
	ready := false
	defer func() {
		if !ready && raw != nil {
			stopSetup()
			_ = raw.Close()
		}
	}()
	conn, err := amqp.DialConfig(r.cfg.URL, amqp.Config{Dial: func(network, addr string) (net.Conn, error) {
		c, err := dial(setup, network, addr)
		if err != nil {
			return nil, err
		}
		raw = c
		stopSetup = context.AfterFunc(setup, func() { _ = c.Close() })
		return boundedConn{c}, nil
	}})
	if err != nil {
		// Never echo URI parser errors or credentials to the caller.
		if setup.Err() != nil {
			return setup.Err()
		}
		if errors.Is(err, amqp.ErrCredentials) || errors.Is(err, amqp.ErrVhost) || errors.Is(err, amqp.ErrSASL) {
			return fmt.Errorf("authenticate RabbitMQ: %w", err)
		}
		return errors.New("could not connect to RabbitMQ")
	}
	ch, err := conn.Channel()
	if err != nil {
		return fmt.Errorf("open RabbitMQ channel: %w", err)
	}
	if err = ch.Qos(r.cfg.Prefetch, 0, false); err != nil {
		return fmt.Errorf("set RabbitMQ prefetch: %w", err)
	}
	closed := ch.NotifyClose(make(chan *amqp.Error, 1))
	cancelled := ch.NotifyCancel(make(chan string, 1))
	deliveries, err := ch.Consume(r.cfg.Queue, "", false, false, false, false, nil)
	if err != nil {
		return fmt.Errorf("consume RabbitMQ queue: %w", err)
	}
	if !stopSetup() {
		return setup.Err()
	}
	ready = true
	// A handler may be waiting on its context when the broker cancels the
	// consumer. Watch independently and interrupt pending writes on Stop.
	r.Go(func() {
		select {
		case <-ctx.Done():
		case err := <-closed:
			if err != nil {
				r.Fail(fmt.Errorf("RabbitMQ channel closed: %w", err))
			} else {
				r.Fail(errors.New("RabbitMQ channel closed"))
			}
		case <-cancelled:
			r.Fail(errors.New("RabbitMQ consumer cancelled"))
		}
		// Force the transport closed if a blocked write delays connection.close.
		force := time.AfterFunc(time.Second, func() { _ = raw.Close() })
		_ = conn.CloseDeadline(time.Now().Add(time.Second))
		force.Stop()
	})
	r.Go(func() { r.consume(ctx, deliveries) })
	return nil
}

func (r *RabbitMQInput) consume(ctx context.Context, deliveries <-chan amqp.Delivery) {
	for {
		select {
		case <-ctx.Done():
			return
		case d, ok := <-deliveries:
			if !ok {
				r.Fail(errors.New("RabbitMQ deliveries closed"))
				return
			}
			if err := r.handle(ctx, d); err != nil {
				r.Fail(err)
				return
			}
		}
	}
}

func (r *RabbitMQInput) handle(ctx context.Context, d amqp.Delivery) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e, decodeErr := event.DecodePublished(d.Body)
	if err := ctx.Err(); err != nil {
		return err
	}
	if decodeErr != nil {
		if err := d.Reject(false); err != nil {
			return fmt.Errorf("reject RabbitMQ delivery: %w", err)
		}
		r.TrySendError(errors.New("RabbitMQ rejected malformed or unsupported event without requeue"))
		return nil
	}
	if err := r.handler(ctx, e); err != nil {
		return fmt.Errorf("handle RabbitMQ delivery: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := d.Ack(false); err != nil {
		return fmt.Errorf("acknowledge RabbitMQ delivery: %w", err)
	}
	return nil
}
