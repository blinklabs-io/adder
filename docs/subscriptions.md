# Subscribing to events in Go

A host that already has an `event.Event` can use `subscription` directly.
Construct the dispatcher once and call `Dispatch` for each occurrence.
Handlers receive immutable events. They may run concurrently across
subscriptions and run in submission order within one subscription.

```go
tx, err := eventfilter.Compile([]string{event.TypeTransaction})
if err != nil {
    return err
}
d, err := subscription.New(
    subscription.Subscription{Name: "reports", Handler: report},
    subscription.Subscription{
        Name: "alerts", Rules: subscription.Rules{tx},
        Handler: alert, Capacity: 64, Optional: true, DropNewest: true,
    },
)
if err != nil {
    return err
}
```

Here `eventfilter` is `github.com/blinklabs-io/adder/filter/event`.
A handler has the signature of `embedded.ContextCallbackFunc`. Use
`subscription.Filter(matcher, handler)` for a single reusable callback.
Nested wrappers require every predicate. A subscription's rules are
alternatives. An event matching two rules reaches the same subscription
once. Submitting the same block after a rollback creates a fresh occurrence.

`Dispatch(ctx, evt)` returns a receipt after queue admission. A canceled
submission can return a partial receipt. Each delivery's `Wait` reports the
callback result or a drop. `receipt.Wait(ctx)` waits for the required
callbacks. `d.Handle(ctx, evt)` combines admission and that wait. A wait
interrupted while processing is uncertain returns `ErrUnknown`. Do not
acknowledge uncertain work. A verified miss completes immediately.

Full queues apply backpressure to the shared sender unless the subscription
is optional and enables `DropNewest`. Check `d.Dropped()` for rejected
matches. An optional handler failure is available on its delivery.
Keep the submission context alive until callbacks should stop.

At shutdown, call `d.Shutdown(ctx)` with a deadline before canceling
the context used for submissions. The dispatcher stops admission and drains
accepted work. On timeout, inspect `DrainError.Unfinished`. Go cannot stop
a callback that ignores cancellation. Release such callbacks before reusing
their resources. The host retains ownership of its event source.

## Sources that require acknowledgement

To use the dispatcher directly, provide your own broker input and pass
`dispatcher.Handle` as its delivery handler. Acknowledge the event only
when the handler returns nil.

To use a broker input in a pipeline, implement `plugin.AcknowledgingInput`
on the source. The delivery handler takes the place of the input channel.
The pipeline requires one such source and at least one confirming sink.
Use per-output rules. An asynchronous shared filter cannot report a verified
miss back to the source.

Outputs implementing `plugin.ConfirmingOutput` provide a synchronous
handler. The pipeline calls matching handlers in configuration order.
The embedded output confirms the callback result. The log output confirms
a successful file or standard output write, without guaranteeing a disk
flush. A channel, disabled logger or unsupported plugin is rejected before
startup. An observer is best effort and never counts as a required handler.

If a handler fails after another has succeeded, a retry can repeat the
earlier handler's side effects. Make these operations idempotent.
