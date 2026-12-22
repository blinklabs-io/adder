# Managed customer routing

Managed mode gives one ChainSync input independent customer filter lanes and named output destinations. It is opt-in: ordinary Adder CLI and embedded pipelines retain their existing filters, output backpressure, configuration precedence and `/events` API.

Start with the [five-customer live smoke script](managed-routing-smoke.md). Select file-based routing with `--managed-config-dir`. Its other operator flags are `--managed-credentials-dir`, `--managed-log-dir`, `--managed-token-file`, `--managed-address` (default `127.0.0.1:8081`), `--managed-allow-hosts` and `--managed-allow-local-targets`. The last flag is an explicit exception for loopback test receivers. Network targets otherwise require HTTPS, an allowed hostname and public destination addresses. The configuration API binds only literal loopback addresses. Place any remote operator access behind a separately administered secure tunnel.

The normal HTTP API and `/events` observer are not started in managed mode. Global filters are rejected. Use ChainSync with `intersect-tip=true`, `auto-reconnect=true`, no `state-path` and no explicit intersect point. Dingo and a public Cardano peer use the same input and route configuration. On process restart Adder starts at the then-current tip; events between runs can be lost. In-process reconnect can replay recent events or emit rollback. Neither the router nor its enabled plugins persist a delivery queue.

## Leased workers

Set `--cloud-api-origin` to an HTTPS origin and supply `ADDER_CLOUD_WORKER_TOKEN` through the process environment. Plain HTTP is limited to literal loopback addresses for tests. Keep the default output and omit the file configuration, credential and operator token flags. Assignments select the destinations. Cloud JSON webhooks accept public HTTPS hostnames on port 443 without a host list. File-based routes still require explicit hosts. Cloud workers check every resolved address before connecting and reject redirects. Keep network egress restricted to prevent access to internal services.

Cloud JSON delivery makes one attempt per event. Public destinations require at least two seconds between attempts per origin. Five failures without a success or one HTTP 410 pause that destination for five minutes. HTTP 429 pauses the shared JSON origin for up to one minute and does not count toward the five failures. The next event after the pause tests recovery. Missed events are not replayed.

Before enabling public JSON destinations, upgrade every worker and verify the assignment was applied. Before rolling back, remove unlisted JSON destinations and verify the new generation on each worker. One incompatible destination can reject the whole assignment.

Upgrade the API in mainnet-only mode first. For existing workers and bodyless registrations, keep the original registration, heartbeat and configuration response fields. Older workers reject unknown fields. Upgrade all workers before requiring named enrollment or enabling a second network.

The CLI registers at `POST /worker/v1/register` with the resolved ChainSync network and magic, for example `{"network":"preview","network_magic":2}`. It rejects conflicting overrides. Registration and every configuration must echo the same network. Use a different enrollment credential for each network.

It uses the returned worker ID and bearer token for `POST heartbeat`, `GET configuration` and `POST applied` under `/worker/v1/{id}/`. The configuration contains the manifest plus customer and credential maps keyed by filename. These stay in memory. An empty assignment is valid. Log destinations use `--managed-log-dir` or a temporary directory removed on shutdown.

Workers advertise `X-Adder-Local-Tests: 1` at registration. A server can include
`"local_tests":{"alice":{"blocks":2}}` in the configuration to request two more
Local reports for Alice's blocks filter. Counts range from one to three.
An empty map or explicit `null` disables all tests. Servers that omit the field retain legacy
reporting until the first explicit limits on that lease.

Successful responses count toward the limit. HTTP 410 ends a limited test early.
Legacy requests still log HTTP 410 and never consume a newly enabled test.
An unchanged revision keeps its count unless the server disables the test.
On reassignment, the lower of the saved and incoming counts applies.
Advance the customer revision to restart a test. The server should persist
remaining counts with accepted reports so replacement workers resume correctly.

When registration returns `X-Adder-Local-Matches: 1`, Adder also posts the newest match per account and rule to `POST /worker/v1/{id}/matches`. This best-effort path flushes every two seconds, holds up to 256 pending keys and summarizes events over 64 KiB. A full queue or memory budget drops the new preview and increments `local_dropped`. Removing or replacing an assignment discards its queued reports and cancels any active report. Webhooks and heartbeats run independently. Set `--managed-log-dir` explicitly to keep writing the fallback `local-log` file as well.

Oversized Local transactions keep the transaction context and fee in lovelace.
When resolved inputs identify one sender and the amounts balance, the summary
shows the amount sent, receipts by address and possible change. A self-transfer
shows the amount returned. Otherwise it lists output amounts without guessing
direction. `omittedAddresses` counts details that did not fit. Totals include
all outputs.

Heartbeats run independently of reloads, every five seconds or halfway through the remaining lease if sooner. The worker discards superseded assignments before switching routes. A failed reload retains the previous configuration. A missed renewal retries while the lease is valid. When the lease expires, the worker stops new attempts, cancels in-flight deliveries and exits. A receiver may already have processed a canceled request, so its outcome is uncertain. A supervisor must restart the worker to register again.

## Files and publication

The operator is the sole writer. Adder never writes configuration or credential files. Publish complete files by atomic replacement, write credentials first, customer files second, and `manifest.json` last. Increment its generation and each changed customer's revision. File references are basenames confined to their respective directories. A valid initial bundle with at least one customer is required before the source starts.

```json
{"generation":1,"customers":[{"id":"u1","revision":1,"file":"u1.json"}]}
```

A customer file repeats its identity and revision. Customer IDs retain their spelling but must be unique ignoring ASCII letter case, including identities removed earlier in the same run. Manifest configuration filenames must also be unique ignoring letter case, preventing aliases on case-insensitive filesystems. Every rule names one canonical input event type and chooses `all` or one destination ID in that customer file.

```json
{
  "id":"u1","revision":1,
  "destinations":[{"id":"local","plugin":"log","options":{"path":"u1.jsonl","format":"json"}}],
  "filters":[
    {"id":"blocks","event_type":"input.block","destination":"all"},
    {"id":"transactions","event_type":"input.transaction","destination":"local"},
    {"id":"rollbacks","event_type":"input.rollback","destination":"all"}
  ]
}
```

Optional rule `criteria` contains arrays named `addresses`, `policies`, `asset_fingerprints`, `pool_ids`, and `drep_ids`. Criteria retain Adder's existing semantics: address, policy and asset criteria combine with AND; pool and DRep identities combine with OR when both are present. Unsupported event/criterion pairs are rejected. Block rules accept pool criteria; transaction rules accept all criteria; governance rules accept address, pool and DRep criteria; DRep certificate rules accept DRep criteria; rollback has no Cardano criteria. All seven canonical input event types are supported by the matcher.

A webhook destination uses versioned credential references for its URL and any basic authentication values:

```json
{
  "id":"alerts","plugin":"webhook","options":{"format":"adder"},
  "credentials":{"url":{"file":"u1-alert-url-v1.json","version":1}},
  "limit_group":"alerts.example.com","interval_ms":1000
}
```

The referenced restricted file contains `{"customer_id":"u1","version":1,"value":"https://alerts.example.com/incoming/SECRET"}`. On Unix, credential and operator-token files must have mode 0600 or stricter. On Windows, ownership is restricted to the running account, LocalSystem or Administrators, and the DACL may grant access only to those identities. Windows can assign Administrators as the default file owner even when the running account has its own explicit access grant. Use private operator-owned directories. Credential contents cannot change under an existing applied reference version, even when the customer revision advances. Publish a new version to rotate a credential. References cannot be shared across customers. Keep a protected known-good bundle outside the live publication directory; after a rejected update, restore it or publish a corrected revision above the applied revision. Last-good configuration exists only in memory: invalid published files prevent a fresh process from starting.

## Configuration API

All routes, including status, health and metrics, require `Authorization: Bearer <operator token>`. The token file must be restricted to its owner and contain at least 32 characters. Never put the token on a URL. API requests read files; they do not accept replacement configuration bodies.

| Request | Body | Meaning |
| --- | --- | --- |
| `POST /v1/config/reload` | `{"generation":2}` | Validate and prepare the entire manifest, then switch it together. Required for customer additions/removals. |
| `POST /v1/config/customers/u1/reload` | `{"revision":2}` | Reload an existing customer with an unchanged manifest roster. Other customers keep their applied revisions. |
| `GET /v1/config/status` | none | Observed manifest generation, last fully applied reload-all generation, per-customer revisions/cutovers, validation error, destination state, counters and capabilities. |
| `GET /healthcheck` | none | Router readiness; source connectivity and destination degradation are separate status signals. |
| `GET /metrics` | none | Aggregate managed counters with no customer or credential labels. |

Reloads are serialized and have a preparation deadline. A failure leaves the existing configuration active and cleans up staged plugins. Failed preparation cancels and joins staged instances, allowing up to five seconds for cleanup; any unfinished cleanup stays charged to the work budget. Repeating identical content at an applied revision is idempotent; changed content at that revision and stale revisions are errors. Status may deliberately show mixed customer revisions after targeted reloads. The latest applied customer and credential-binding revisions are retained after removal for the lifetime of the run. The customer and destination identity limits therefore also bound distinct identities used during that run; re-adding an identity cannot roll its revision back. Restart clears this in-memory history.

A successful response includes `cutover_occurrence_id`, the last source occurrence assigned before the switch. It is returned even if no event arrives afterward. Repeating the same applied revision or reload-all generation returns its original cutover. It is not a drain acknowledgment, an assertion that the revision handled an event, or evidence of external delivery. Events already admitted to a customer retain their configuration revision. Removing a customer/destination or rotating credentials revokes the old destination generation even for old-revision events waiting in a customer queue. Already submitted work can have an uncertain outcome.

## Concurrency, limits and delivery evidence

The dispatcher assigns monotonically increasing run-local occurrence IDs, including for rollback and repeated identical events. It performs bounded admission accounting, then offers independently to each customer queue. It never runs a customer's matcher or sends to an output plugin. Each customer has one filter worker, preserving its input order. Overlapping rules coalesce into one submission per occurrence and named destination, with sorted matching rule IDs. Destination workers are independent. A match is offered immediately; there is no periodic flush timer.

Defaults allow 32 customers, 32 rules per customer, eight destinations per customer and 512 active/staged/retiring plugin instances, subject to the total work budget. Input and destination queues each hold at most 256 items. An event's JSON representation is capped at 1 MiB. Each queue has up to 16 MiB of accounted retained data, with a conservative charge of eight times encoded event size plus fixed overhead. Queue capacity is reserved before a configuration switch; one slow lane cannot consume another's allowance. The process-wide managed reservation limit is 512 MiB. Configuration preparation is charged before decoding retained values; repeated credential references share one decoded value per customer. Configuration objects, matched-rule metadata and plugin channel slots also consume this budget, and retired configurations remain charged while queued events reference them. These are routing-work bounds, not a promise about total process RSS, Go runtime overhead, input-plugin buffers or transient encoder allocations. Operators embedding the router can set explicit limits through `managed.Options`.

A full queue rejects its new item and increments that lane's drop counters. Reloads that cannot reserve resources are rejected. HTTP attempts have a five-second deadline; managed destination processing has a fifteen-second active-work budget, excluding time waiting for its shared quota. The existing webhook retry count remains bounded. Quota waits remain cancelable during revocation and shutdown and do not stop a destination permanently. `429` and `Retry-After` delay every destination in that canonical target authority's shared limit group; another origin progresses independently. The configured interval is a minimum spacing between attempts, including retries. Choose it to meet the provider's documented quota. `format=discord` requires at least two seconds, and server-provided waits remain authoritative. Authority names are lowercase and omit the scheme's default port, so case or an explicit `:443` cannot split a shared quota. All destinations for one authority must use the same interval. Removing the last route to an authority retains its pending provider delay; re-adding a route cannot reset that delay. Active and retained quota groups together are limited by `MaxInstances` and charged to the managed memory budget. Expired unused groups are reclaimed during route preparation or release, and all groups are cleared after shutdown. An interval change applies at configuration cutover and preserves pending provider delays; reload all affected customers together if they share that authority. The pilot supports authority-scoped quotas; outputs requiring quotas shared across distinct authorities need an adapter before enablement.

Counters separate `input_dropped`, `matched` (per rule), `destination_dropped`, `submitted_to_plugin`, `plugin_errors`, `unknown_outcomes` and `canceled`. Customer counters cover admission and matching; destination counters cover submissions and outcomes. Process totals also retain counts from removed destinations. Plugin-channel acceptance is never called external delivery. The completion observer sequences one outstanding plugin event at a time; it only observes processing completion. External outcomes remain unknown, including accept-then-disconnect failures that may cause duplicate sends during retry. HTTP or log write errors remain distinct diagnostics. A destination revoked after a plugin failure or an exhausted active-work budget remains degraded. Repeating an unchanged configuration does not restart it; change that destination configuration in a new customer revision or restart the worker to recreate it. There is no durable deduplication or exactly-once delivery.

Metadata diagnostics use `component=managed.router`: `filter_configured` once per applied rule, debug-level `filter_matched`, submission/drop/cancellation actions, and shutdown totals. They contain opaque customer/rule IDs, revision and occurrence ID, never credential values or event payloads. The `log` output is a deliberate payload destination for trusted local operators. All routing diagnostics share an asynchronous metadata queue of at most 1,024 entries, reduced for smaller process budgets. Its reserved storage remains charged to the same process budget until cleanup completes. A slow sink does not hold the dispatch lock or customer workers; `diagnostic_dropped` counts diagnostic queue overflow separately from event loss. If a sink remains blocked at shutdown, its one worker may finish the finite queue later; the same router cannot restart until that cleanup finishes.

Shutdown first stops source admission, drains admitted routing work for up to twenty seconds, then cancels remaining work. After cancellation, joining allows at most five additional seconds (or the shorter configured shutdown timeout). An unfinished plugin returns a cleanup-pending error, retains its resource reservations and prevents restarting the same router until its worker finishes. Log files close only after their writer joins. Submitted operations may remain uncertain even when plugin processing finishes. Readiness is false during startup/shutdown; one degraded destination does not terminate another customer's route or reconnect the input.

## Output capability inventory

The registry currently contains 22 output names: the `aws` package registers both `sns` and `sqs`. The status API returns a disposition for every registered output.

| Output | Managed disposition |
| --- | --- |
| `log` | Enabled for trusted local JSON append files whose basename starts with the owning customer ID followed by a dot (for example, `u1.events.jsonl`). The actual file open is confined and verifies regular-file identity. No arbitrary output paths or stdout payload destinations. |
| `webhook` | Enabled for one target, `adder`, `discord`, `slack` or `telegram` format, instance-owned credentials, confined transport, authority quota and bounded retries. Slack requires at least 1000 ms between requests and uses the Slack output’s Cardano event text. Redirects, environment proxies, private/reserved destinations and DNS changes into denied addresses are rejected. `state-path`, TLS verification bypass and undeclared options are rejected. |
| `slack`, `telegram`, `discord`, `matrix`, `signal`, `push` | Standalone plugins rejected: bot/server lifecycle, multi-target sending or provider-account quota needs a dedicated adapter. |
| `sns`, `sqs`, `pubsub`, `s3`, `kafka`, `nats`, `mqtt`, `rabbitmq`, `redis`, `postgres`, `clickhouse`, `elasticsearch` | Rejected: SDK/broker buffers, retries, endpoint discovery, credentials and quota boundaries need a dedicated adapter. |
| `notify`, `notify-json` | Rejected: desktop and file side effects are not customer-isolated. |

Future output adapters must establish lifecycle, allowed events, fanout, retained buffers, rate limits, credentials, target restrictions and observable outcomes. The registry alone is not a hot-reload capability claim.

## Telegram delivery

Use the `webhook` plugin with `format: telegram`. Allow `api.telegram.org` and
store the [sendMessage](https://core.telegram.org/bots/api#sendmessage)
URL ending in `/bot<TOKEN>/sendMessage?chat_id=<CHAT_ID>` as a credential.
Adder posts plain text to one chat, spaces managed requests at least three
seconds apart per host and honors Telegram's `retry_after`. No bot polling runs.

## Transaction alerts

Allow each messaging provider host on the API and every
assigned worker. Customers save their own incoming webhook. Alerts use the
matching filter names, falling back to rule IDs. Each destination gets one
notification per matching event. Local keeps the latest match per filter.

For a simple ADA transfer between two watched addresses, the alert shows
the amount, any return to the sender and the fee. Up to five filter names
appear. All matching address filters count when determining direction.

For direction and change, set `--input-chainsync-blockfrost-url` to a trusted
Dingo HTTPS base ending in `/api/v0` on the worker’s network. HTTP is allowed
on literal loopback addresses. Set ChainSync’s `kupo-url` to `""` if `KUPO_URL`
is set globally. Adder looks up each distinct previous transaction once
and selects the outputs spent by the new transaction. This works before the
indexer sees the new transaction. Up to four requests run concurrently with a
shared three-second deadline and a 4 MiB limit per response. Measure sync lag
before enabling this on busy networks. If a parent is unavailable, Adder emits
the event without resolved inputs. Spend-only filters may miss it and payment
direction may be unknown.

## Shai alerts

Set `--shai-origin` or `ADDER_SHAI_ORIGIN` on any worker that receives market
rules. Use a trusted HTTPS origin or loopback HTTP for tests. Registration advertises a configured feed with the optional
`X-Adder-Shai: 1` header. This flag does not indicate feed health. Market data comes
from Shai independently of the worker’s ChainSync network. Preview and Preprod
workers can follow the same mainnet prices and pools. Workers without a feed
reject market assignments.

One WebSocket at `/ws/prices` triggers shared lookups. HTTP polling continues
every 15 seconds even when the socket is down. Each pair starts a new baseline
after 45 seconds without a valid observation. A crossing triggers an alert. Spread
estimates include both pool fees and a fixed 5.28 ADA execution and network
cost. They are estimates for the specified trade size.

Mainnet transaction alerts can include an estimated USD value using the
shared Shai feed. Missing or stale quotes, historical events and testnet
transfers omit the estimate. Raw transaction JSON stays unchanged.
