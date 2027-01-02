// Copyright 2026 Blink Labs Software
// SPDX-License-Identifier: Apache-2.0

//go:build localintegration && !windows

package integration

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/blinklabs-io/adder/plugin"
	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/require"
	"github.com/twmb/franz-go/pkg/kerr"
	"github.com/twmb/franz-go/pkg/kgo"
	"github.com/twmb/franz-go/pkg/kmsg"
)

func TestRabbitMQApplicationsIntegration(t *testing.T) {
	url := os.Getenv("ADDER_TEST_RABBITMQ_URL")
	if url == "" {
		t.Skip("set ADDER_TEST_RABBITMQ_URL to run with a local RabbitMQ broker")
	}
	conn, err := amqp.Dial(url)
	if err != nil {
		t.Fatal("could not connect to RabbitMQ test broker")
	}
	t.Cleanup(func() { _ = conn.CloseDeadline(time.Now().Add(time.Second)) })
	ch, err := conn.Channel()
	require.NoError(t, err)
	exchange := fmt.Sprintf("adder-cli-%d", time.Now().UnixNano())
	require.NoError(t, ch.ExchangeDeclare(exchange, "fanout", true, false, false, false, nil))
	t.Cleanup(func() { require.NoError(t, ch.ExchangeDelete(exchange, false, false)) })
	runApplications(t, "rabbitmq", "RABBITMQ_URL="+url, []string{"--output-rabbitmq-exchange", exchange}, func(app string) []string {
		q, err := ch.QueueDeclare(exchange+"-"+app, true, false, false, false, amqp.Table{"x-expires": int32(120000)})
		require.NoError(t, err)
		t.Cleanup(func() { _, err := ch.QueueDelete(q.Name, false, false, false); require.NoError(t, err) })
		require.NoError(t, ch.QueueBind(q.Name, "", exchange, false, nil))
		return []string{"--input-rabbitmq-queue", q.Name}
	})
}

func TestKafkaApplicationsIntegration(t *testing.T) {
	brokers := plugin.SplitAndTrim(os.Getenv("ADDER_TEST_KAFKA_BROKERS"))
	if len(brokers) == 0 {
		t.Skip("set ADDER_TEST_KAFKA_BROKERS to run with a local Kafka broker")
	}
	for _, broker := range brokers {
		if plugin.ValidateHostPort(broker) != nil || strings.Contains(broker, "@") {
			t.Fatal("Kafka test brokers must be host:port addresses")
		}
	}
	client, err := kgo.NewClient(kgo.SeedBrokers(brokers...))
	if err != nil {
		t.Fatal("invalid Kafka test broker configuration")
	}
	t.Cleanup(client.Close)
	topic := fmt.Sprintf("adder-cli-%d", time.Now().UnixNano())
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	create := kmsg.NewPtrCreateTopicsRequest()
	create.Topics = []kmsg.CreateTopicsRequestTopic{{Topic: topic, NumPartitions: 1, ReplicationFactor: 1}}
	created, err := create.RequestWith(ctx, client)
	require.NoError(t, err)
	require.Len(t, created.Topics, 1)
	require.NoError(t, kerr.ErrorForCode(created.Topics[0].ErrorCode))
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
		defer cancel()
		del := kmsg.NewPtrDeleteTopicsRequest()
		del.TopicNames = []string{topic}
		del.Topics = []kmsg.DeleteTopicsRequestTopic{{Topic: &topic}}
		deleted, err := del.RequestWith(ctx, client)
		require.NoError(t, err)
		require.Len(t, deleted.Topics, 1)
		require.NoError(t, kerr.ErrorForCode(deleted.Topics[0].ErrorCode))
	})
	runApplications(t, "kafka", "KAFKA_BROKERS="+strings.Join(brokers, ","), []string{"--output-kafka-topic", topic}, func(app string) []string {
		return []string{"--input-kafka-topic", topic, "--input-kafka-group", topic + "-" + app}
	})
}

func runApplications(t *testing.T, broker, endpoint string, output []string, input func(string) []string) {
	t.Helper()
	start := func(name, filters string) *process {
		t.Helper()
		cfg := settings{privateEnv: []string{"INPUT_" + endpoint}, yaml: fmt.Sprintf(`outputs:
  - name: %s
    plugin: log
    options: {path: events.log}
%s`, name, filters)}
		args := append([]string{"--input", broker}, input(name)...)
		p := launchCLI(t, cfg, args...)
		p.healthy(t)
		return p
	}
	reports := start("reports", "")
	alerts := start("alerts", fmt.Sprintf(`    filters:
      - type: input.transaction
        addresses: [%s]
`, walletAddresses[1]))
	f := walletFixture(t)
	args := append([]string{"--output", broker, "--output-" + broker + "-event-types", "transactions"}, output...)
	publisher := launchAdder(t, f, settings{privateEnv: []string{"OUTPUT_" + endpoint}}, args...)
	publisher.healthy(t)
	close(f.release)

	// Processing counts include valid misses. Do not infer a filtered event
	// from an empty log while a consumer is still joining its group.
	client := &http.Client{Timeout: time.Second}
	require.Eventually(t, func() bool {
		for _, p := range []*process{reports, alerts} {
			metrics, err := fetchMetrics(client, p)
			if err != nil || !strings.Contains(metrics, "adder_pipeline_processed_events_total 2\n") {
				return false
			}
		}
		return true
	}, 30*time.Second, 100*time.Millisecond)
	publisher.stop(t, syscall.SIGTERM)
	reports.stop(t, syscall.SIGTERM)
	alerts.stop(t, syscall.SIGTERM)
	require.Equal(t, int32(1), f.attempts.Load())
	first, second := "tx="+strings.Repeat("01", 32), "tx="+strings.Repeat("02", 32)
	lines := strings.Split(strings.TrimSuffix(reports.read(t, "events.log"), "\n"), "\n")
	require.Len(t, lines, 2)
	require.Contains(t, lines[0], first)
	require.Contains(t, lines[1], second)
	log := alerts.read(t, "events.log")
	require.Equal(t, 1, strings.Count(log, "\n"))
	require.Contains(t, log, second)
	require.NotContains(t, log, first)
}
