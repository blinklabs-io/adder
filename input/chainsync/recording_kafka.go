// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/blinklabs-io/adder/internal/kafkaconfig"
	"github.com/blinklabs-io/adder/plugin"
	"github.com/blinklabs-io/adder/state"
	"github.com/twmb/franz-go/pkg/kgo"
)

const (
	recordingTimeout           = 10 * time.Second
	defaultRecordingBatchBytes = 16 << 20
)

// KafkaPublisher returns an acknowledged publisher for NewRecorder. Use
// a dedicated single-partition topic, a non-transactional client and all
// in-sync replica acknowledgements. The caller owns the client and must
// close it before replacing a failed writer.
func KafkaPublisher(client *kgo.Client, topic string) func(context.Context, []byte) error {
	return func(ctx context.Context, data []byte) error {
		if client == nil || topic == "" {
			return errors.New("recording in Kafka requires a client and topic")
		}
		if client.OptValue(kgo.RequiredAcks) != kgo.AllISRAcks() || client.OptValue(kgo.TransactionalID) != "" {
			return errors.New("recording in Kafka requires a non-transactional producer with acks=all")
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		ctx, cancel := context.WithTimeout(ctx, recordingTimeout)
		defer cancel()

		// Even an idempotent client may continue awaiting a broker response
		// after cancellation. Such writes remain pending for the next run.
		result := make(chan error, 1)
		client.TryProduce(ctx, &kgo.Record{Topic: topic, Key: []byte("adder.chainsync"), Value: data}, func(_ *kgo.Record, err error) { result <- err })
		select {
		case err := <-result:
			return err
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

type kafkaRecording struct {
	brokers         []string
	topic, id, path string
	batchBytes      int32
	auth            kafkaconfig.Auth
	client          *kgo.Client
}

func recordingOptions(values plugin.Options) (*kafkaRecording, error) {
	id, topic, addresses := values.String("recording-id"), values.String("recording-topic"), values.String("recording-brokers")
	auth := kafkaconfig.Auth{
		TLS:    values.Bool("recording-tls"),
		MSKIAM: values.Bool("recording-msk-iam"),
	}
	batchBytes := values.Int("recording-batch-max-bytes")
	if id == "" && topic == "" && addresses == "" && !auth.TLS && !auth.MSKIAM && batchBytes == defaultRecordingBatchBytes {
		return nil, nil
	}
	// Respect franz-go's minimum batch and default broker write limits.
	if batchBytes < 512 || batchBytes > 100<<20 {
		return nil, errors.New("recording-batch-max-bytes must be between 512 and 104857600")
	}
	brokers := plugin.SplitAndTrim(addresses)
	if strings.TrimSpace(id) == "" || len(brokers) == 0 || topic == "" {
		return nil, errors.New("recording-id, recording-topic and recording-brokers must be set together")
	}
	if err := auth.Validate(brokers, topic); err != nil {
		return nil, fmt.Errorf("recording-%w", err)
	}
	path := values.String("state-path")
	if strings.TrimSpace(path) == "" || path == ":memory:" || strings.HasPrefix(path, "file:") || strings.Contains(path, "?") {
		return nil, errors.New("recording requires a persistent SQLite file in state-path")
	}
	if !values.Bool("intersect-tip") || values.String("intersect-point") != "" {
		return nil, errors.New("recording requires intersect-tip and no explicit intersect-point")
	}
	return &kafkaRecording{
		brokers: brokers, topic: topic, id: id, path: path,
		batchBytes: int32(batchBytes), auth: auth,
	}, nil
}

func (cfg *kafkaRecording) open(ctx context.Context) (*Recorder, error) {
	opts, err := cfg.auth.Options(ctx, cfg.brokers)
	if err != nil {
		return nil, fmt.Errorf("configure recording producer: %w", err)
	}
	opts = append(opts,
		kgo.WithContext(ctx),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerBatchMaxBytes(cfg.batchBytes),
		kgo.RecordPartitioner(kgo.ManualPartitioner()),
		kgo.AllowIdempotentProduceCancellation(),
		kgo.RecordDeliveryTimeout(recordingTimeout),
	)
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("configure recording producer: %w", err)
	}
	store, err := state.NewSqliteStore(cfg.path)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("recording state-path: %w", err)
	}
	recorder, err := NewRecorder(store, cfg.id, cfg.publisher(client))
	if err != nil {
		client.Close()
		return nil, errors.Join(err, store.Close())
	}
	cfg.client = client
	return recorder, nil
}

func (cfg *kafkaRecording) publisher(client *kgo.Client) func(context.Context, []byte) error {
	send := KafkaPublisher(client, cfg.topic)
	if !cfg.auth.MSKIAM {
		return send
	}
	// The recorder serializes writes and saves the pending bytes before this
	// first call. Ping here so a denied handshake surfaces before metadata
	// retries can turn it into a generic delivery timeout.
	connected := false
	return func(ctx context.Context, raw []byte) error {
		if !connected {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, recordingTimeout)
			defer cancel()
			if err := client.Ping(ctx); err != nil {
				return fmt.Errorf("connect MSK recording producer: %w", err)
			}
			connected = true
		}
		return send(ctx, raw)
	}
}

func (c *ChainSync) closeRecording() error {
	if c.kafkaRecording == nil || c.recorder == nil {
		return nil
	}
	c.kafkaRecording.client.Close()
	c.kafkaRecording.client = nil
	store := c.recorder.store
	c.recorder = nil
	return store.Close()
}
