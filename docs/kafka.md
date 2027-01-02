# Kafka output

The `kafka` output publishes selected Adder events as JSON to one Kafka topic
using [franz-go](https://github.com/twmb/franz-go).
Create the topic before starting Adder.

```yaml
output: kafka
plugins:
  output:
    kafka:
      brokers: "127.0.0.1:9092"
      topic: "adder.events"
      event-types: "blocks,rollbacks,governance"
```

`brokers` is a comma-separated list of bootstrap `host:port` addresses.
Set `tls: true` for TLS. For SASL PLAIN, set `username` and `password` and
enable TLS; supply secrets through secret-managed configuration. The default
event types are `blocks,rollbacks,governance`; optional types are
`transactions`, `drep-registration`, `drep-update`, and `drep-retirement`.

Each record value is the complete Adder event JSON. The key is always
`adder.events`. With an unchanged topic partition count, records from one
Adder producer go to one partition and retain their sequence across event
types. Do not expand the topic's partitions while relying on that ordering.
Multiple Adder processes do not have a shared total order. The producer
requests acknowledgement from all in-sync replicas (`acks=all`) and uses
franz-go's idempotent producer for
its internal retries. See the current [Apache Kafka producer configuration](https://kafka.apache.org/44/configuration/producer-configs/)
for the acknowledgement and idempotence semantics.

Adder waits for each record's result before reading the next selected event.
A send has a ten-second deadline. Rejected or uncertain delivery is reported
on the plugin error channel. Adder does not resend a failed record at the
application level: broker receipt may have succeeded before a reply was lost,
and a new send would not share the original producer sequence number. The
client may reconnect for later events. Buffered events are not recovered
after shutdown or restart. A successful acknowledgement confirms the broker's
configured replication policy, not consumer processing.

For a live check, create a topic with at least two partitions, publish block
and rollback events, and consume from the beginning to inspect record keys,
values, and partition ordering. Then stop the broker and confirm Adder reports
an output error. The package test uses franz-go's [in-process Kafka protocol broker](https://github.com/twmb/franz-go/blob/master/docs/testing.md)
to inspect the produce request, topic ID, key, JSON value, and `acks=-1`.

See [two independent applications](broker-consumers.md) for a shared transaction and rollback feed.

## Amazon MSK IAM

For an IAM-enabled Amazon MSK cluster, use its IAM bootstrap brokers and
set `tls: true` and `msk-iam: true` on each Kafka input or output that
needs IAM. Omit `username` and `password`. TLS and IAM default to off.

| Client | CLI flags | Go configuration |
| --- | --- | --- |
| Consumer or ChainSync replay | `--input-kafka-tls --input-kafka-msk-iam` | Set `TLS` and `MSKIAM` on `input/kafka.Config`. |
| Producer | `--output-kafka-tls --output-kafka-msk-iam` | Pass `WithTLS(true)` and `WithMSKIAM(true)` to `output/kafka.New`. |

Adder uses the [AWS SDK for Go default credential chain](https://docs.aws.amazon.com/sdk-for-go/v2/developer-guide/configure-gosdk.html).
Each [franz-go IAM authentication](https://pkg.go.dev/github.com/twmb/franz-go/pkg/sasl/aws#ManagedStreamingIAM)
asks the SDK for current credentials, so a role can renew temporary sessions
on reconnect. A stopped replay worker needs the same group, recording ID
and checkpoint store to resume after access is restored.

## Consuming published events

For an independent worker, configure a Kafka input with its own consumer
group. The producer must select `transactions,rollbacks` for this JSON feed.

```yaml
input: kafka
plugins:
  input:
    kafka:
      brokers: 127.0.0.1:9092
      topic: adder.live
      group: reports
outputs:
  - name: audit
    plugin: log
    options: {format: json, path: reports.jsonl}
    filters:
      - type: input.transaction
      - type: input.rollback
```

Use the same TLS and authentication options as on the output. A group with no
prior offsets starts at the earliest retained record. An expired committed
offset, malformed record, unsupported event type or handler failure stops
consumption. Inspect the reported partition and offset before restarting.

If the broker no longer recognizes a member or its group generation,
the consumer reports the error and rejoins automatically. This can also
happen at commit time. A rejected commit may cause redelivery after the
rejoin. Authorization failures and a fenced static identity still stop
the input. Go callers can monitor `ErrorChan` for diagnostics and
`Failed` for terminal failures.

The input disables auto-commit. It processes up to 64 records in fetch
order and commits the next offsets synchronously after the batch succeeds.
A verified non-match needs no delivery. A failed batch may be redelivered,
including earlier successful work. Make handlers idempotent and bound their
runtime so the consumer can rejoin the group during a rebalance.

Each commit attempt has a two-second deadline. While the consumer owns
the batch, it reports timeouts and temporary coordinator errors and retries
the same offsets with backoff capped at one second. Retrying a commit does
not rerun handlers. A waiting rebalance interrupts retries. The group can
redeliver uncommitted work after it reassigns partitions.

Stopping cancels pending work and further retries. A fully processed batch
can finish its commit within the two-second deadline. If the commit fails
during shutdown, the consumer logs a warning and the batch may be delivered
again.

For Go applications, construct `input/kafka.New` with a `Config` and call
`SetDeliveryHandler(dispatcher.Handle)` before `StartContext`. Check
`Failed` and `Failure`, then call `Stop` to join the reader. In a pipeline,
use a [confirming output](subscriptions.md#sources-that-require-acknowledgement).

## Recorded ChainSync operations

For node-free replay, use a [ChainSync recording](chain-recording.md#replay-and-follow-with-kafka)
on a dedicated single-partition topic. Setting both `recording-id` and
`state-path` switches the input to the versioned binary format. In this
mode the worker checkpoints and commits one operation at a time.
