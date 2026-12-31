# ChainSync recordings

A recording begins at the node tip when Adder first connects. Sequence zero
contains that point's slot and hash. It provides a starting point for following
subsequent changes, with no earlier blocks or initial ledger snapshot. Use a
new recording ID and an empty destination for each independent recording.

A Go application can supply a publisher to the ChainSync input.

```go
store, err := state.NewSqliteStore("chain.sqlite")
if err != nil {
    return err
}
defer store.Close()

recorder, err := chainsync.NewRecorder(store, "mainnet-1", publish)
if err != nil {
    return err
}
source := chainsync.New(chainsync.WithNetwork("mainnet"), chainsync.WithRecorder(recorder))
// Add source to a pipeline. Stop it before closing the store and publisher.
```

The application owns both resources. The callback has type
`func(context.Context, []byte) error`. It returns success only after durable
acknowledgement, respects cancellation and leaves the bytes unchanged.
Run one writer per recording. Do not combine the recorder with a separate
ChainSync cursor or an explicit intersection point.

## Record format

Use `chainsync.DecodeRecord` to read the versioned CBOR value. Version 1
encodes the fields of `chainsync.Record` in declaration order in an array.
Each occurrence has a recording ID, a strictly increasing sequence, network
magic, a timestamp in Unix nanoseconds and a point.

| Kind | Meaning |
| --- | --- |
| `start` | Initialize the recording at this point. No events are emitted. |
| `block` | Apply the full block CBOR with its era type and any resolved transaction inputs indexed by transaction position. |
| `rollback` | Undo later blocks back to the supplied slot and hash. An empty point represents chain origin. |

The recorder runs before confirmation buffering and downstream filters.
`include-cbor` controls derived event JSON only. `Record.Events()` reconstructs
the block, transactions, governance, DRep or rollback events in delivery order
without contacting a node or input resolver. Historical input resolution is
limited to the data available to the live input.

The store persists the pending bytes and resume point together. The source
waits for acknowledgement before advancing. An uncertain publication stops
the run. Restart with the same ID, store, network and destination to retry
the pending bytes before requesting more blocks. If the recorded point is no
longer on the chain, Adder reports the intersection failure and keeps the
recorded point.

The recording cursor advances before live delivery. On restart, live
outputs can miss events that were already recorded but still awaiting
delivery or confirmations. Recover those events from the recording.

## Kafka publication

Create a dedicated topic with **one partition** and compaction disabled.
Retain the start marker and every operation for as long as new workers may
need the full recording. Keep the same topic for the lifetime of a recording.

```yaml
input: chainsync
output: log
plugins:
  input:
    chainsync:
      network: mainnet
      intersect-tip: true
      state-path: /var/lib/adder/recording.sqlite
      recording-id: mainnet-1
      recording-brokers: 127.0.0.1:9092
      recording-topic: adder.chain.mainnet-1
      recording-batch-max-bytes: 16777216
```

Supply the recording ID, brokers, topic and a persistent local SQLite file.
Here the state file holds the recording cursor in place of the ordinary
event cursor. Use `recording-tls: true` for a TLS broker. A Go application can
use `chainsync.KafkaPublisher(client, topic)` as the publish callback with its
own authenticated franz-go client.

The plugin limits each uncompressed producer batch to 16 MiB by default.
Set `recording-batch-max-bytes` (512 to 104857600) to fit the full block,
resolved inputs and Kafka framing. A custom Go producer can set
`kgo.ProducerBatchMaxBytes`. Size the topic's
[`max.message.bytes`](https://kafka.apache.org/42/configuration/topic-configs/#max.message.bytes)
or its broker default `message.max.bytes` to allow the batch on the wire.
Check any configured decompressed record limit too.

If a publication exceeds a limit, the recorder stops with the exact bytes
still pending. Raise the relevant limits and restart with the same state
file, ID and topic to retry that record before reading more blocks.

Each publication uses key `adder.chainsync` and requires `acks=all`. The
publisher waits up to ten seconds for the broker. An unconfirmed publication
can reach Kafka twice. Deduplicate by recording ID and sequence, never by
block hash. A rollback and a later reapplication of the same block each have
new sequence numbers. Keep the recording separate from the ordinary
[Kafka output](kafka.md), which publishes selected JSON events.

To exercise recovery against a local Kafka broker, set
`ADDER_TEST_KAFKA_BROKERS=127.0.0.1:9092` when running
`go test -race ./input/chainsync -run TestKafkaRecordingRecovery -count=1`.
The test creates and removes a unique single-partition topic. With the
variable unset, it uses an in-process Kafka protocol broker.
