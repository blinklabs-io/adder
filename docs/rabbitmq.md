# RabbitMQ

## RabbitMQ output

The `rabbitmq` output publishes selected Adder events as JSON through the
[official Go AMQP 0-9-1 client](https://github.com/rabbitmq/amqp091-go/releases/tag/v1.15.0).
Configure `plugins.output.rabbitmq.url`, `exchange`, and `routing-key`. The
default exchange (`exchange: ""`) routes by queue name; the target queue must
already exist. A named exchange and its bindings must also exist. The plugin
does not create broker topology. Use `amqps://` when connecting outside a
trusted network.

The default event selection is `blocks,rollbacks,governance`; optional types
are `transactions`, `drep-registration`, `drep-update`, and `drep-retirement`.
`persistent` defaults to true. Persistence requires a durable destination
queue and suitable broker configuration; a persistent message by itself is
not a durability guarantee.

The publisher enables [publisher confirms](https://www.rabbitmq.com/docs/confirms)
and mandatory routing. An unroutable message is reported as a failure even if
the broker also acknowledges the publish. A broker confirmation means the
broker accepted the message, not that a consumer processed it. A negative
confirmation, closed connection, or ten-second timeout is reported on the
plugin error channel. The next event reconnects. Ambiguous failures are not
automatically retried because republishing can duplicate delivery. Adder has
no persistent output queue, so pending events may be lost on restart. See the
[RabbitMQ publisher guide](https://www.rabbitmq.com/docs/publishers).

For a live test, declare a durable queue, configure the default exchange and
its name as `routing-key`, publish a selected event, and consume its JSON.
Then use an unbound routing key and verify the mandatory return is reported.

See [two independent applications](broker-consumers.md) for a shared transaction and rollback feed.

## RabbitMQ input

The `rabbitmq` input consumes an existing queue without a Cardano node.
Set the publisher's `event-types` to `transactions,rollbacks` for this input.
The published JSON decoder supports these two types. The publisher's default
selection also includes unsupported events.

Configure `plugins.input.rabbitmq.queue` with the queue name, `url` with the
broker URL (default `amqp://127.0.0.1:5672/`) and `prefetch` with the maximum
number of unacknowledged messages per consumer (1–65535, default 1).
Use separate queues for independent applications. Replicas sharing one queue
divide the work, which can change processing order. For ordered processing,
keep one active consumer and a prefetch of one.

In Go, import `github.com/blinklabs-io/adder/input/rabbitmq` and use a
handler that observes cancellation. For example, given a context `ctx`,
a broker URL and a `handle` function of type `plugin.DeliveryHandler`:

```go
source, err := rabbitmq.New(rabbitmq.Config{
    URL: brokerURL, Queue: "alerts", Prefetch: 1,
})
if err != nil {
    return err
}
source.SetDeliveryHandler(handle)
if err := source.StartContext(ctx); err != nil {
    return err
}
select {
case <-ctx.Done():
case <-source.Failed():
}
return errors.Join(source.Stop(), source.Failure())
```

When using a pipeline, add this input as its only source. The pipeline installs
the handler. Use per-output rules with outputs that confirm completion, such
as an embedded callback. The input calls the handler serially and acknowledges
only after all matching outputs succeed. A valid event with no matches is
also acknowledged. Channel-only outputs and shared filter plugins cannot
confirm completion.

Handler failure stops the consumer. RabbitMQ can redeliver unacknowledged
messages when the channel closes, including on shutdown. Stop the failed run
before restarting it. Make handlers idempotent because a previous attempt
may have completed some or all side effects before losing the acknowledgement.

Malformed JSON and unsupported events are rejected **without requeue**.
Configure a dead-letter exchange on the source queue to inspect rejected
messages. Without one RabbitMQ discards them. The input reports a best-effort
diagnostic on `ErrorChan` without including message data.

For live tests, set `ADDER_TEST_RABBITMQ_URL` to a disposable local broker and
run `go test -race -count=1 -v ./input/rabbitmq`. The tests declare and delete
temporary queues and check the existing publisher, filtering, dead-lettering
and redelivery after failure and shutdown.
