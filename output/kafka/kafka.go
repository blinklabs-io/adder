// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/kafkaconfig"
	"github.com/blinklabs-io/adder/internal/logging"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/twmb/franz-go/pkg/kgo"
)

const operationTimeout = 10 * time.Second

var eventNames = map[string]string{
	"blocks": event.TypeBlock, "transactions": event.TypeTransaction,
	"rollbacks": event.TypeRollback, "governance": event.TypeGovernance,
	"drep-registration": event.TypeDRepRegistration,
	"drep-update":       event.TypeDRepUpdate,
	"drep-retirement":   event.TypeDRepRetirement,
}

// Output publishes selected events to one Kafka topic.
type Output struct {
	plugin.Base
	brokers  []string
	topic    string
	auth     kafkaconfig.Auth
	selected map[string]bool
	client   *kgo.Client
	timeout  time.Duration
}

type Option func(*Output)

func WithBrokers(v ...string) Option {
	return func(o *Output) { o.brokers = append([]string(nil), v...) }
}
func WithTopic(v string) Option { return func(o *Output) { o.topic = v } }
func WithCredentials(username, password string) Option {
	return func(o *Output) { o.auth.Username, o.auth.Password = username, password }
}
func WithTLS(v bool) Option { return func(o *Output) { o.auth.TLS = v } }

// WithMSKIAM enables Amazon MSK IAM using the default AWS credential chain.
// Enable TLS and omit WithCredentials when using IAM.
func WithMSKIAM(v bool) Option { return func(o *Output) { o.auth.MSKIAM = v } }

func WithEventTypes(v map[string]bool) Option {
	return func(o *Output) {
		o.selected = make(map[string]bool, len(v))
		for typ, enabled := range v {
			o.selected[typ] = enabled
		}
	}
}

func New(opts ...Option) *Output {
	o := &Output{
		brokers: []string{"127.0.0.1:9092"}, topic: "adder.events",
		selected: map[string]bool{event.TypeBlock: true, event.TypeRollback: true, event.TypeGovernance: true},
		timeout:  operationTimeout,
	}
	for _, opt := range opts {
		opt(o)
	}
	return o
}

func (o *Output) Role() plugin.PluginType { return plugin.PluginTypeOutput }
func (o *Output) Start() error            { return o.StartContext(context.Background()) }
func (o *Output) StartContext(ctx context.Context) error {
	return o.StartRun(ctx, plugin.BaseConfig{HasInput: true}, o.start, o.hooks())
}

func (o *Output) hooks() plugin.ShutdownHooks {
	// Canceling the client context can stop the sender with records still
	// buffered. Close releases those promises before waiting for ProduceSync.
	return plugin.ShutdownHooks{BeforeWait: o.close}
}

func (o *Output) validate() error {
	return o.auth.Validate(o.brokers, o.topic)
}

func (o *Output) start(ctx context.Context) error {
	if err := o.validate(); err != nil {
		return err
	}
	opts, err := o.auth.Options(ctx, o.brokers)
	if err != nil {
		return err
	}
	opts = append(opts,
		kgo.WithContext(ctx),
		kgo.DefaultProduceTopic(o.topic), kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerBatchCompression(kgo.NoCompression()),
		kgo.MaxBufferedRecords(1), kgo.RecordDeliveryTimeout(o.timeout),
		kgo.AllowIdempotentProduceCancellation(),
	)
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return fmt.Errorf("configure Kafka producer: %w", err)
	}
	return o.run(ctx, client)
}

func (o *Output) run(ctx context.Context, client *kgo.Client) error {
	o.client = client
	pingCtx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	if err := client.Ping(pingCtx); err != nil {
		return fmt.Errorf("connect Kafka: %w", err)
	}
	done, in := o.Done(), o.Input()
	o.Go(func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-done:
				return
			case evt, ok := <-in:
				if !ok {
					return
				}
				if o.selected[evt.Type] {
					if err := o.publish(ctx, client, evt); err != nil && ctx.Err() == nil {
						o.reportError(err)
					}
				}
			}
		}
	})
	return nil
}

func (o *Output) publish(ctx context.Context, client *kgo.Client, evt event.Event) error {
	data, err := json.Marshal(evt)
	if err != nil {
		return fmt.Errorf("encode Kafka event: %w", err)
	}
	requestCtx, cancel := context.WithTimeout(ctx, o.timeout)
	defer cancel()
	_, err = client.ProduceSync(requestCtx, &kgo.Record{
		Key: []byte("adder.events"), Value: data,
	}).First()
	if err != nil {
		return fmt.Errorf("publish Kafka event (delivery uncertain): %w", err)
	}
	return nil
}

func (o *Output) close() error {
	if o.client != nil {
		o.client.Close()
		o.client = nil
	}
	return nil
}

func (o *Output) Stop() error { return o.Shutdown(o.hooks()) }

func (o *Output) reportError(err error) {
	logger := o.Logger()
	if logger == nil {
		logger = logging.GetLoggerForComponent("output.kafka")
	}
	logger.Error(err.Error())
	o.TrySendError(err)
}

var _ plugin.ManagedPlugin = (*Output)(nil)
