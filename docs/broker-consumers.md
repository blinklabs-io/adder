# Two applications on one broker feed

Run a single Adder with ChainSync and publish transactions and rollbacks.
Keep application-specific address filters off the shared feed. For example,
given transactions A (watched wallet) and B (other wallet), reports must
receive A and B. Alerts should evaluate both locally and act only on A.
Include rollbacks in both subscriptions so each application can correct
its own state if the block containing A is rolled back.

## RabbitMQ

Provision a fanout exchange named `adder.live`. Bind one queue per application,
`reports` and `alerts`, before starting the publisher. Use durable queues and
exchange if they should survive a broker restart. Configure the publisher:

```yaml
input: chainsync
output: rabbitmq
plugins:
  output:
    rabbitmq:
      url: amqp://127.0.0.1:5672/
      exchange: adder.live
      routing-key: adder.events
      event-types: transactions,rollbacks
```

The fanout exchange ignores the routing key. The output requires a non-empty
value. Replicas reading one queue divide deliveries among themselves. If the
two applications share a queue, each sees only part of the feed.

## Kafka

Create a topic named `adder.live`. Configure the publisher:

```yaml
input: chainsync
output: kafka
plugins:
  output:
    kafka:
      brokers: 127.0.0.1:9092
      topic: adder.live
      event-types: transactions,rollbacks
```

Use consumer group `reports` for reporting and `alerts` for wallet alerts.
Both groups read the same records and advance offsets independently.
Replicas within a group divide partitions. Only one replica per group can
consume a given partition at a time. Keep a single ordered sequence for
transactions and rollbacks that affect the same state. See the [Kafka output
ordering and retry behavior](kafka.md).

These examples publish selected JSON events. Acknowledgement from the broker
confirms publication only. A separate consumer must finish its own processing
before acknowledging delivery. Retaining these selected events cannot recover
omitted blocks or rollbacks.
