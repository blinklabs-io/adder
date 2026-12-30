// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

// Package kafka consumes Adder events in partition order.
package kafka

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/kafkaconfig"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/twmb/franz-go/pkg/kgo"
)

// Config selects one topic and a consumer group with independent progress.
type Config struct {
	Brokers  []string
	Topic    string
	Group    string
	Username string
	Password string
	TLS      bool
	Replay   *ReplayConfig
}

// Input delivers each batch in fetch order and commits only after processing.
type Input struct {
	plugin.Base
	cfg    Config
	handle plugin.DeliveryHandler
	worker *replayWorker
}

// New validates configuration without starting a consumer.
func New(cfg Config) (*Input, error) {
	if err := kafkaconfig.Validate(cfg.Brokers, cfg.Topic, cfg.Username, cfg.Password, cfg.TLS); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Group) == "" {
		return nil, errors.New("a Kafka consumer group is required")
	}
	if cfg.Replay != nil {
		r := *cfg.Replay
		if err := r.validate(); err != nil {
			return nil, err
		}
		cfg.Replay = &r
	}
	cfg.Brokers = slices.Clone(cfg.Brokers)
	return &Input{cfg: cfg}, nil
}

// Role identifies a pipeline input.
func (*Input) Role() plugin.PluginType { return plugin.PluginTypeInput }

// SetDeliveryHandler installs an ordered handler before startup. A pipeline
// supplies this automatically. A standalone owner may use Dispatcher.Handle.
func (i *Input) SetDeliveryHandler(handle plugin.DeliveryHandler) { i.handle = handle }

// StartContext opens a client and begins group consumption.
func (i *Input) StartContext(ctx context.Context) error {
	return i.StartRun(ctx, plugin.BaseConfig{}, i.start, i.hooks())
}

// Stop cancels pending work, leaves the consumer group and joins the reader.
func (i *Input) Stop() error { return i.Shutdown(i.hooks()) }

func (i *Input) hooks() plugin.ShutdownHooks {
	return plugin.ShutdownHooks{AfterWait: func() error {
		if i.worker == nil {
			return nil
		}
		w := i.worker
		i.worker = nil
		return w.close()
	}}
}

func (i *Input) start(ctx context.Context) error {
	if i.handle == nil {
		return errors.New("a Kafka input requires a delivery handler")
	}
	// Keep the client alive briefly after poll cancellation so a healthy
	// coordinator can reassign partitions without waiting for session expiry.
	clientCtx, stopClient := context.WithCancel(context.WithoutCancel(ctx))
	cfg := i.cfg
	opts := kafkaconfig.Options(cfg.Brokers, cfg.Username, cfg.Password, cfg.TLS)
	opts = append(opts,
		kgo.WithContext(clientCtx),
		kgo.ConsumerGroup(cfg.Group),
		kgo.DisableAutoCommit(), kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeStartOffset(kgo.NewOffset().AtStart()), kgo.ConsumeResetOffset(kgo.NoResetOffset()),
	)
	if cfg.Replay != nil {
		worker, err := openReplay(cfg)
		if err != nil {
			stopClient()
			return err
		}
		i.worker = worker
		opts = append(opts, kgo.AdjustFetchOffsetsFn(i.replayOffset))
	}
	client, err := kgo.NewClient(opts...)
	if err != nil {
		stopClient()
		return fmt.Errorf("configure Kafka consumer: %w", err)
	}
	check, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if err := client.Ping(check); err != nil {
		stopClient()
		client.Close()
		return fmt.Errorf("connect Kafka consumer: %w", err)
	}
	if i.worker != nil {
		if err := i.worker.checkTopic(check, client, cfg.Topic); err != nil {
			stopClient()
			client.Close()
			return err
		}
	}
	// Subscribing initiates a group join immediately. A failed startup
	// must never leave a member holding the partition until session expiry.
	client.AddConsumeTopics(cfg.Topic)
	i.Go(func() {
		if err := i.consume(ctx, client); err != nil && ctx.Err() == nil {
			i.Fail(err)
		}
		client.AllowRebalance()
		leave, cancel := context.WithTimeout(clientCtx, time.Second)
		defer cancel()
		if err := client.LeaveGroupContext(leave); err != nil {
			i.TrySendError(fmt.Errorf("leave Kafka consumer group: %w", err))
		}
		// In-flight JoinGroup and SyncGroup use the client context even
		// after the leave deadline. Interrupt them before Close joins them.
		stopClient()
		client.Close()
	})
	return nil
}

func (i *Input) consume(ctx context.Context, client *kgo.Client) error {
	limit := 64
	if i.worker != nil {
		// Keep the durable checkpoint at most one operation ahead of Kafka.
		limit = 1
	}
	for ctx.Err() == nil {
		fetches := client.PollRecords(ctx, limit)
		if err := fetches.Err(); err != nil {
			return fmt.Errorf("fetch Kafka events: %w", err)
		}
		records := fetches.Records()
		for _, r := range records {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := i.process(ctx, r); err != nil {
				return fmt.Errorf("processing Kafka partition %d offset %d: %w", r.Partition, r.Offset, err)
			}
		}
		// One synchronous commit per bounded batch. If anything failed, replay
		// the uncommitted prefix rather than skipping an unfinished occurrence.
		if len(records) > 0 {
			commit, cancel := context.WithTimeout(ctx, 10*time.Second)
			err := client.CommitRecords(commit, records...)
			cancel()
			if err != nil {
				return fmt.Errorf("commit Kafka offsets: %w", err)
			}
		}
		client.AllowRebalance()
	}
	return ctx.Err()
}

func (i *Input) process(ctx context.Context, r *kgo.Record) error {
	if i.worker != nil {
		return i.worker.process(ctx, r, i.handle)
	}
	evt, err := event.DecodePublished(r.Value)
	if err != nil {
		return fmt.Errorf("decode published event: %w", err)
	}
	return i.handle(ctx, evt)
}

var _ plugin.AcknowledgingInput = (*Input)(nil)
