// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package chainsync

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"strings"
	"time"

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
	tls             bool
	client          *kgo.Client
}

func recordingOptions(values plugin.Options) (*kafkaRecording, error) {
	id, topic, addresses := values.String("recording-id"), values.String("recording-topic"), values.String("recording-brokers")
	useTLS := values.Bool("recording-tls")
	batchBytes := values.Int("recording-batch-max-bytes")
	if id == "" && topic == "" && addresses == "" && !useTLS && batchBytes == defaultRecordingBatchBytes {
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
	if len(topic) > 249 || topic == "." || topic == ".." || strings.Trim(topic, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789._-") != "" {
		return nil, errors.New("invalid recording-topic")
	}
	for _, broker := range brokers {
		if err := plugin.ValidateHostPort(broker); err != nil {
			return nil, fmt.Errorf("recording-brokers: %w", err)
		}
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
		batchBytes: int32(batchBytes), tls: useTLS,
	}, nil
}

func (cfg *kafkaRecording) open(ctx context.Context) (*Recorder, error) {
	opts := []kgo.Opt{
		kgo.WithContext(ctx),
		kgo.SeedBrokers(cfg.brokers...),
		kgo.RequiredAcks(kgo.AllISRAcks()),
		kgo.ProducerBatchMaxBytes(cfg.batchBytes),
		kgo.RecordPartitioner(kgo.ManualPartitioner()),
		kgo.AllowIdempotentProduceCancellation(),
		kgo.RecordDeliveryTimeout(recordingTimeout),
	}
	if cfg.tls {
		opts = append(opts, kgo.DialTLSConfig(&tls.Config{MinVersion: tls.VersionTLS12}))
	}
	client, err := kgo.NewClient(opts...)
	if err != nil {
		return nil, fmt.Errorf("configure recording producer: %w", err)
	}
	store, err := state.NewSqliteStore(cfg.path)
	if err != nil {
		client.Close()
		return nil, fmt.Errorf("recording state-path: %w", err)
	}
	recorder, err := NewRecorder(store, cfg.id, KafkaPublisher(client, cfg.topic))
	if err != nil {
		client.Close()
		return nil, errors.Join(err, store.Close())
	}
	cfg.client = client
	return recorder, nil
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
