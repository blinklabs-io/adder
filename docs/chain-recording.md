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
event cursor. Use `recording-tls: true` for a TLS broker.

For [Amazon MSK IAM](kafka.md#amazon-msk-iam), supply the IAM bootstrap
brokers and enable both `recording-tls: true` and `recording-msk-iam: true`.
The CLI flags are `--input-chainsync-recording-tls` and
`--input-chainsync-recording-msk-iam`. Both default to off. If authentication
fails with a record pending, restore access and restart with the same state
file, recording ID and topic. The recorder retries the saved bytes first.

A Go application using `chainsync.KafkaPublisher(client, topic)` configures
authentication on its own franz-go client.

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

## Replay and follow with Kafka

Start the recorder first. Each independent worker needs its own group and
checkpoint file. The file must be different from the recorder's file.
The worker reads the start marker and all subsequent operations in order,
then keeps polling the same topic. It needs no Cardano node, history service
or managed configuration.

```yaml
input: kafka
plugins:
  input:
    kafka:
      brokers: 127.0.0.1:9092
      topic: adder.chain.mainnet-1
      group: audit
      recording-id: mainnet-1
      state-path: /var/lib/adder/audit.sqlite
outputs:
  - name: changes
    plugin: log
    options: {format: json, path: changes.jsonl}
    filters:
      - type: input.transaction
      - type: input.rollback
```

Use one active worker per recording and group. Preserve the topic, group,
recording ID and checkpoint when restarting. A new consumer with a fresh
group and file needs the original start marker. Without a checkpoint an
empty topic cannot start replay. A missing sequence, an inconsistent
checkpoint or an unavailable required offset stops the worker. Recover
the missing data before restarting. If a rollback
crosses the recorded starting point, the worker returns `kafka.ErrBeforeStart`
without advancing. Resume from a verified earlier recording if one exists,
or start a new recording and rebuild the application baseline explicitly.
Kafka cannot supply history from before recording began.

### Application state in Go

Set `Config.Replay` on the [Kafka input](kafka.md). Give `ReplayConfig` a
`RecordingID` and either a SQLite `StatePath` or a caller-owned `state.Store`
with atomic, durable `Set`. To checkpoint derived state, supply an `Apply`
function with the following signature.

```go
func apply(ctx context.Context, previous []byte, op chainsync.Record, events []event.Event) ([]byte, error)
```

The function receives the start marker, each block and every rollback,
including operations that match no output. Use the marker to initialize
state. For a block, keep enough undo information to restore prior values.
On rollback, restore the state at the target slot and hash. Return an error
if the target cannot be restored. Keep this computation free of external
side effects. A subsequent handler or storage failure can cause a retry.
Use the same delivery handler setup as for a JSON consumer.

After every required delivery succeeds, the worker saves the state, point,
recording sequence, record digest and Kafka position in one write. Only then
does it commit the next offset. It skips an identical retry of the last
operation, even at a new offset. A block reapplied after a rollback has a
new sequence and runs again. The CLI checkpoints progress only. External
writes such as log lines can repeat if the worker stops before saving.
Consumers that maintain their own views must also handle rollback events.

If a commit loses group membership, the worker retries the checkpointed
operation before advancing. It verifies a repeated record against the
stored digest and skips its callbacks. If retention removed only operations
already covered by the checkpoint, the worker can resume at the next
required offset. It cannot recover a missing successor from the node.

For the end-to-end recovery test, set `ADDER_TEST_KAFKA_BROKERS` and run
`go test -race -count=1 ./input/chainsync ./input/kafka -run 'TestKafka(RecordingReplay|ReplayAndFollow)'`.
The tests use temporary topics, SQLite checkpoints and a scripted peer.
