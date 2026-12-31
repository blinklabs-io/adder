// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

package kafka

import (
	"context"
	"fmt"

	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// Empty recordings have no marker to consume. Check the retained range
// before polling so an empty or truncated topic cannot look like a live tail.
func (w *replayWorker) checkTopic(ctx context.Context, client *kgo.Client, topic string) error {
	req := kmsg.NewPtrMetadataRequest()
	req.Topics = []kmsg.MetadataRequestTopic{{Topic: &topic}}
	meta, err := req.RequestWith(ctx, client)
	if err != nil {
		return fmt.Errorf("inspect recording topic: %w", err)
	}
	if len(meta.Topics) != 1 {
		return fmt.Errorf("%w: missing recording topic", ErrReplayGap)
	}
	if err := kerr.ErrorForCode(meta.Topics[0].ErrorCode); err != nil {
		return fmt.Errorf("inspect recording topic: %w", err)
	}
	if len(meta.Topics[0].Partitions) != 1 {
		return fmt.Errorf("%w: recording requires one partition", ErrReplayGap)
	}
	first, err := recordingBound(ctx, client, topic, -2)
	if err != nil {
		return err
	}
	end, err := recordingBound(ctx, client, topic, -1)
	if err != nil {
		return err
	}
	w.first = first
	if w.saved == nil {
		if first >= end {
			return fmt.Errorf("%w: missing start marker", ErrReplayGap)
		}
	} else if next := w.saved.Offset + 1; next < first || next > end {
		return fmt.Errorf("%w: next offset %d outside [%d,%d]", ErrReplayGap, next, first, end)
	}
	return nil
}

func recordingBound(ctx context.Context, client *kgo.Client, topic string, at int64) (int64, error) {
	req := kmsg.NewPtrListOffsetsRequest()
	partition := kmsg.NewListOffsetsRequestTopicPartition()
	partition.Timestamp = at
	req.Topics = []kmsg.ListOffsetsRequestTopic{{Topic: topic, Partitions: []kmsg.ListOffsetsRequestTopicPartition{partition}}}
	resp, err := req.RequestWith(ctx, client)
	if err != nil {
		return 0, fmt.Errorf("read recording offsets: %w", err)
	}
	if len(resp.Topics) != 1 || len(resp.Topics[0].Partitions) != 1 {
		return 0, fmt.Errorf("%w: missing recording partition", ErrReplayGap)
	}
	part := resp.Topics[0].Partitions[0]
	if err := kerr.ErrorForCode(part.ErrorCode); err != nil {
		return 0, fmt.Errorf("read recording offsets: %w", err)
	}
	return part.Offset, nil
}

// Re-read durable progress on assignment. A lost commit can repeat the
// checkpointed offset. An expired group can resume from the saved successor.
// A group ahead of local state cannot safely skip those operations.
func (i *Input) replayOffset(ctx context.Context, assigned map[string]map[int32]kgo.Offset) (map[string]map[int32]kgo.Offset, error) {
	parts := assigned[i.cfg.Topic]
	position, ok := parts[0]
	if !ok {
		return assigned, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	w := &replayWorker{config: i.worker.config, key: i.worker.key, store: i.worker.store}
	if err := w.restore(); err != nil {
		i.Fail(err)
		return nil, err
	}
	offset := position.EpochOffset().Offset
	if w.saved == nil && offset < 0 {
		return assigned, nil
	}
	if w.saved != nil {
		if offset < 0 {
			parts[0] = kgo.NewOffset().At(w.saved.Offset + 1)
			return assigned, nil
		}
		// The group can still point at an expired record after a second
		// lost commit. Only advance over records covered by this checkpoint.
		if offset >= w.saved.StartOffset && offset < i.worker.first && i.worker.first <= w.saved.Offset+1 {
			parts[0] = kgo.NewOffset().At(max(i.worker.first, w.saved.Offset))
			return assigned, nil
		}
		if offset == w.saved.Offset || offset == w.saved.Offset+1 {
			return assigned, nil
		}
	}
	err := fmt.Errorf("%w: group offset %d does not match worker checkpoint", ErrReplayGap, offset)
	i.Fail(err)
	return nil, err
}
