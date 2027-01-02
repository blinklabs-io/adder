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
	MSKIAM   bool // Use Amazon MSK IAM with TLS and the default AWS credential chain.
	Replay   *ReplayConfig
}

func (cfg Config) auth() kafkaconfig.Auth {
	return kafkaconfig.Auth{
		Username: cfg.Username, Password: cfg.Password,
		TLS: cfg.TLS, MSKIAM: cfg.MSKIAM,
	}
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
	if err := cfg.auth().Validate(cfg.Brokers, cfg.Topic); err != nil {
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
	cfg := i.cfg
	opts, err := cfg.auth().Options(ctx, cfg.Brokers)
	if err != nil {
		return err
	}
	// Keep the client alive briefly after poll cancellation so a healthy
	// coordinator can reassign partitions without waiting for session expiry.
	clientCtx, stopClient := context.WithCancel(context.WithoutCancel(ctx))
	rebalance := make(chan struct{}, 1)
	opts = append(opts,
		kgo.WithContext(clientCtx),
		kgo.ConsumerGroup(cfg.Group),
		kgo.DisableAutoCommit(), kgo.BlockRebalanceOnPoll(),
		kgo.OnPartitionsCallbackBlocked(func(context.Context, *kgo.Client) {
			select {
			case rebalance <- struct{}{}:
			default:
			}
		}),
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
	i.Go(func() {
		// Register the worker that closes the client before subscribing.
		// An assignment callback can fail the run as soon as we join.
		client.AddConsumeTopics(cfg.Topic)
		if err := i.consume(ctx, client, rebalance); err != nil && ctx.Err() == nil {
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
	return ok && (needsRejoin(session.Err) || retryableGroupError(session.Err))
}

// Let franz-go rejoin with a fresh membership instead of retrying a stale request.
func needsRejoin(err error) bool {
	brokerErr, _ := errors.AsType[*kerr.Error](err)
	switch brokerErr {
	case kerr.UnknownMemberID, kerr.IllegalGeneration, kerr.RebalanceInProgress,
		kerr.MemberIDRequired, kerr.FencedMemberEpoch, kerr.StaleMemberEpoch:
		return true
	}
	return false
}

func retryableGroupError(cause error) bool {
	if brokerErr, ok := errors.AsType[*kerr.Error](cause); ok {
		return brokerErr.Retriable
	}
	return errors.Is(cause, context.DeadlineExceeded) || kgo.IsRetryableBrokerErr(cause) ||
		errors.Is(cause, syscall.ECONNREFUSED) ||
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

func (i *Input) consume(ctx context.Context, client *kgo.Client, rebalance <-chan struct{}) error {
	limit := 64
	if i.worker != nil {
		// Keep the durable checkpoint at most one operation ahead of Kafka.
		limit = 1
	}
	for ctx.Err() == nil {
		// Discard a notification left over from the previous poll.
		select {
		case <-rebalance:
		default:
		}
		fetches := client.PollRecords(ctx, limit)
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
			if err := i.commitBatch(ctx, client, records, rebalance); err != nil {
				return err
			}
		}
		client.AllowRebalance()
	}
	return ctx.Err()
}

// Retry only while this poll holds the partitions. A queued rebalance
// must be allowed to proceed before we accept another batch.
func (i *Input) commitBatch(ctx context.Context, client *kgo.Client, records []*kgo.Record, rebalance <-chan struct{}) error {
	for delay := 100 * time.Millisecond; ; delay = min(delay*2, time.Second) {
		// Stop cancels polling but gives a completed batch one bounded attempt.
		commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		err := client.CommitRecords(commit, records...)
		cancel()
		if err == nil {
			return nil
		}
		// franz-go refuses offsets fetched from a deleted and recreated topic.
		retry := !errors.Is(err, kerr.UnknownTopicID) && retryableGroupError(err)
		err = fmt.Errorf("commit Kafka offsets: %w", err)
		if ctx.Err() == nil && !retry && !needsRejoin(err) {
			return err
		}
		i.diagnostic(err)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if retry {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-rebalance:
			case <-time.After(delay):
				continue
			}
		}
		if i.worker != nil {
			// A rejoin can retain buffered records. Re-read the durable
			// operation before advancing the checkpoint past a lost commit.
			r := records[0]
			client.SetOffsets(map[string]map[int32]kgo.EpochOffset{
				r.Topic: {r.Partition: {Epoch: r.LeaderEpoch, Offset: r.Offset}},
			})
		}
		return nil
	}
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
