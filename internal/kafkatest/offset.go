// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

// Package kafkatest inspects broker state independently of the consumer under test.
package kafkatest

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

// Committed returns the next offset stored for partition zero.
func Committed(ctx context.Context, c *kgo.Client, topic, groupID string) (int64, error) {
	req := kmsg.NewPtrOffsetFetchRequest()
	group := kmsg.NewOffsetFetchRequestGroup()
	group.Group = groupID
	group.Topics = []kmsg.OffsetFetchRequestGroupTopic{{Topic: topic, Partitions: []int32{0}}}
	req.Groups = []kmsg.OffsetFetchRequestGroup{group}
	resp, err := req.RequestWith(ctx, c)
	if err != nil {
		return 0, err
	}
	if len(resp.Groups) != 1 || len(resp.Groups[0].Topics) != 1 || len(resp.Groups[0].Topics[0].Partitions) != 1 {
		return 0, fmt.Errorf("missing group offset: %+v", resp.Groups)
	}
	part := resp.Groups[0].Topics[0].Partitions[0]
	return part.Offset, errors.Join(kerr.ErrorForCode(resp.Groups[0].ErrorCode), kerr.ErrorForCode(part.ErrorCode))
}

// WaitForOffset waits for Kafka to confirm a consumer group's progress.
func WaitForOffset(t *testing.T, c *kgo.Client, topic, groupID string, offset int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	require.EventuallyWithT(t, func(cT *assert.CollectT) {
		got, err := Committed(ctx, c, topic, groupID)
		require.NoError(cT, err)
		require.Equal(cT, offset, got)
	}, 15*time.Second, 50*time.Millisecond)
}
