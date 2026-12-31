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
	"syscall"
	"time"

	"github.com/blinklabs-io/adder/event"
	"github.com/blinklabs-io/adder/internal/kafkaconfig"
	"github.com/blinklabs-io/adder/internal/logging"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/twmb/franz-go/pkg/kerr"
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
}

// Input delivers each batch in fetch order and commits only after processing.
type Input struct {
	plugin.Base
	cfg    Config
	handle plugin.DeliveryHandler
}

// New validates configuration without starting a consumer.
func New(cfg Config) (*Input, error) {
	if err := kafkaconfig.Validate(cfg.Brokers, cfg.Topic, cfg.Username, cfg.Password, cfg.TLS); err != nil {
		return nil, err
	}
	if strings.TrimSpace(cfg.Group) == "" {
		return nil, errors.New("a Kafka consumer group is required")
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
	return i.StartRun(ctx, plugin.BaseConfig{}, i.start, plugin.ShutdownHooks{})
}

// Stop cancels pending work, leaves the consumer group and joins the reader.
func (i *Input) Stop() error { return i.Shutdown(plugin.ShutdownHooks{}) }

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
		kgo.ConsumerGroup(cfg.Group), kgo.ConsumeTopics(cfg.Topic),
		kgo.DisableAutoCommit(), kgo.BlockRebalanceOnPoll(),
		kgo.ConsumeStartOffset(kgo.NewOffset().AtStart()), kgo.ConsumeResetOffset(kgo.NoResetOffset()),
	)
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
	i.Go(func() {
		if err := i.consume(ctx, client); err != nil && ctx.Err() == nil {
			i.Fail(err)
		}
		client.AllowRebalance()
		leave, cancel := context.WithTimeout(clientCtx, time.Second)
		defer cancel()
		if err := client.LeaveGroupContext(leave); err != nil {
			i.diagnostic(fmt.Errorf("leave Kafka consumer group: %w", err))
		}
		// In-flight JoinGroup and SyncGroup use the client context even
		// after the leave deadline. Interrupt them before Close joins them.
		stopClient()
		client.Close()
	})
	return nil
}

func (i *Input) diagnostic(err error) {
	// The pipeline stops forwarding diagnostics before it joins inputs.
	// Keep shutdown failures visible even if the channel still has room.
	if i.TrySendError(err) && i.Context().Err() == nil {
		return
	}
	logger := i.Logger()
	if logger == nil {
		logger = logging.GetLogger().With("plugin", "input.kafka")
	}
	logger.Warn("Kafka consumer diagnostic", "error", err)
}

func recoverableSession(err error) bool {
	session, ok := errors.AsType[*kgo.ErrGroupSession](err)
	if !ok {
		return false
	}
	cause := session.Err
	// Retrying a stale request would fail, but franz-go rejoins the group
	// with a fresh membership. Authorization and configuration errors stay fatal.
	if brokerErr, ok := errors.AsType[*kerr.Error](cause); ok {
		switch brokerErr {
		case kerr.UnknownMemberID, kerr.IllegalGeneration, kerr.RebalanceInProgress,
			kerr.MemberIDRequired, kerr.FencedMemberEpoch, kerr.StaleMemberEpoch:
			return true
		}
		return brokerErr.Retriable
	}
	return kgo.IsRetryableBrokerErr(cause) || errors.Is(cause, syscall.ECONNREFUSED) ||
		errors.Is(cause, syscall.EHOSTUNREACH) || errors.Is(cause, syscall.ENETUNREACH)
}

func (i *Input) polledRecords(fetches kgo.Fetches) ([]*kgo.Record, error) {
	// Session notifications can share a poll with records or fatal errors.
	for _, failure := range fetches.Errors() {
		if !recoverableSession(failure.Err) {
			return nil, fmt.Errorf("fetch Kafka events: %w", failure.Err)
		}
		i.diagnostic(fmt.Errorf("rejoining Kafka consumer group: %w", failure.Err))
	}
	return fetches.Records(), nil
}

func (i *Input) consume(ctx context.Context, client *kgo.Client) error {
	for ctx.Err() == nil {
		fetches := client.PollRecords(ctx, 64)
		records, err := i.polledRecords(fetches)
		if err != nil {
			return err
		}
		for _, r := range records {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := i.process(ctx, r); err != nil {
				return fmt.Errorf("processing Kafka partition %d offset %d: %w", r.Partition, r.Offset, err)
			}
		}
		if len(records) > 0 {
			// Stop cancels polling. Only a fully processed batch gets a
			// bounded chance to commit before the client leaves the group.
			commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			err := client.CommitRecords(commit, records...)
			cancel()
			if err != nil {
				err = fmt.Errorf("commit Kafka offsets: %w", err)
				// CommitRecords returns these membership errors directly.
				// Let franz-go rejoin when AllowRebalance releases this poll.
				if ctx.Err() == nil && !errors.Is(err, kerr.UnknownMemberID) &&
					!errors.Is(err, kerr.IllegalGeneration) {
					return err
				}
				i.diagnostic(err)
			}
		}
		client.AllowRebalance()
	}
	return ctx.Err()
}

func (i *Input) process(ctx context.Context, r *kgo.Record) error {
	evt, err := event.DecodePublished(r.Value)
	if err != nil {
		return fmt.Errorf("decode published event: %w", err)
	}
	return i.handle(ctx, evt)
}

var _ plugin.AcknowledgingInput = (*Input)(nil)
