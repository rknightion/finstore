---
description: "The metrics, spans and logs finstore exports over OTLP, what each attribute means, and the alerts worth setting on them."
kind: reference
reader: operator
---

# Telemetry

This page lists the metrics, traces and logs finstore exports. Export is off until `FINSTORE_OTLP_ENDPOINT` is set: see [Configuration](configuration.md).

## Metrics

Metrics carry counts, timestamps and states only. No amount, payee or account number is ever a
metric value, a label or a log field; the log handler drops any field that is not on its list.

| Metric | Attributes | Meaning |
|---|---|---|
| `finstore.sync.last_success.time` | `source` | Unix time of the last successful scheduled sync |
| `finstore.sync.runs` (counter) | `source`, `kind`, `outcome`, and `error_category` on a run that recorded one | Runs finished. `error_category` is the fixed word the run's `sync.run` row carries (`rate_limited`, `timeout`, `history_failed` and so on), on Monzo runs as well as TrueLayer's, so one rule can count runs that ended for one reason |
| `finstore.sync.run.duration` (histogram, seconds) | `source`, `kind`, `outcome` | How long a run took, with buckets from 1 s to 1 hour. A connect run that a restart ended (the process stopped before its fetch) was not timed and has no point |
| `finstore.sync.last_run.ok` | `source`, `kind` | 1 when the newest finished run of that source and kind ended `ok`, 0 when it ended `partial` or `failed`. Kinds `hourly`, `nightly`, `sync`, `connect` and `backfill` only: an `import` or `capture` run is never published, failed or not. A run recorded with `error_category` `cancelled` is skipped, so a deploy never reads as a failure and the run before it stands. `cancelled` means the run's context was cancelled: `serve` stopping under it (whatever call it was in when it stopped; only a category a stop can itself produce is rewritten to `cancelled`, so a `server_error`, `rate_limited`, `cards_refused` or `card_key_shared` the run had already recorded is kept), or a newer connect replacing a Monzo full-history fetch. A TrueLayer connect replaced mid-fetch is `partial` with `superseded` instead. Only the configured sources are read: Monzo, and the two TrueLayer connections when TrueLayer is configured, so a connection removed from the configuration stops alerting on the rows it left. A run that passed its own deadline is `timeout` and is a failure like any other: it reads 0 here. Published by the `status` job from the database, so it follows the next minute's run |
| `finstore.sync.last_run.time` | `source`, `kind` | Unix time that run finished |
| `finstore.sync.last_rate_limited.time` | `source` | Unix time the source's newest run that ended with `error_category` `rate_limited` finished. A source that never had one publishes nothing |
| `finstore.truelayer.mandates.last_read.time` | `source` | Unix time of the newest stored successful (2xx) read of that TrueLayer connection's standing orders or direct debits. A scheduled sync that the bank refuses with 403 `sca_exceeded` (counted as `optional_reads{sca_required}`) does not count, so on Lloyds the value moves only at a connect; `time()` minus it is how stale the stored mandates are. Published by the `status` job from `raw.api_response`, so it has a value after a restart. A connection with no successful read publishes nothing; only the configured sources are read |
| `finstore.consent.history_ok` | `source` | For a source whose current consent is `active`: 1 when a `connect` run (TrueLayer), `backfill` run (Monzo) or `capture` run (`load-capture`, which loads a captured full history; one that stored at least one response) ended `ok` at or after the consent's approval, 0 when none has, so older rows may be missing. It stays 0 after a `partial` fetch until a reconnect fetches the history. The series is dropped, not set to a value, when the source has no active current consent (lost, expired, replaced, or one still awaiting approval): a 0 left behind would keep History Missing firing beside Consent Lost, which already reports it, and the series returns with the next active consent |
| `finstore.connect.unanswered` | `source` | Connect attempts of that source that started in the last 24 hours and expired unused (the browser never reached the callback, or you abandoned the connect). A source that has had an attempt reads 0 once they are all older, or answered. Only the configured sources are read, as for `last_run.ok` |
| `finstore.bank.requests` (counter) | `source`, `endpoint`, `status_class` | Bank requests made. `status_class` is `2xx`, `4xx` and so on, or `none` for a request with no usable response. `none` here and `no_response` on `finstore.bank.request.duration` below mean the same thing; the two names differ because the counter's value is older and its published values do not change |
| `finstore.bank.request.duration` (histogram, seconds) | `source`, `endpoint`, `status_class` | Duration of each bank attempt, retries included, with buckets from 50 ms to 30 s. An attempt with no usable HTTP response has `status_class` `no_response`: none arrived (a transport failure or a timeout), its body could not be read (it was cut off or over the 64 MiB limit) even though a status arrived, or the status was outside 100 to 599. When none arrived or the body could not be read, the call fails with the category `network` or `timeout`, as it does for the counter's `none`; a status outside the range keeps the category its status gives (600 to 999 read `server_error`, below 100 `unexpected_status`) |
| `finstore.bank.retries` (counter) | `source`, `endpoint`, `reason` | Bank calls repeated, by `reason`: `rate_limited`, `server_error`, `timeout` or `network`. A token call is never repeated after a transport failure or a 5xx, so it never counts here for those |
| `finstore.truelayer.optional_reads` (counter) | `source`, `endpoint`, `result` | TrueLayer reads whose answer never reaches the ledger (pending transactions, Monzo's card list, `/info`), by result: `ok`, `unsupported`, `refused`, `rate_limited`, `failed` or `sca_required`. `sca_required` is a read the bank refused with 403 `sca_exceeded` because it answers only shortly after you authenticate: any optional read, and on the standing orders and direct debits endpoints a scheduled sync's read (see [Mandates and SCA](connecting-truelayer.md#mandates-and-sca)) |
| `finstore.truelayer.cards_unlisted` | `source` | How many card accounts that have not ended the newest card list left out. Set when a card list is applied, and seeded at start from the newest stored one (Lloyds only) |
| `finstore.consent.state` | `source`, `state` | 1 for the current state, 0 for the others |
| `finstore.consent.expiry.time` | `source` | Unix time the consent is expected to end |
| `finstore.reconciliation.mismatch` | `account` | 1 while the account's last check failed or it has a statement gap |
| `finstore.reconciliation.overdue` | `account` | 1 while the account's mismatch should raise the alert, 0 otherwise. It is the mismatch gauge, except for an account checked by running balance (Lloyds) whose days all add up, with no gap, and whose only fault is a difference from the bank's balance: that stays 0 until the end of the first working day after the account's last passing check, in `FINSTORE_TIMEZONE`. Lloyds adds a payment to the balance when it arrives but lists it on the day it posts it, the next working day for one that arrives at a weekend or on a bank holiday. Working days skip weekends and the England and Wales bank holidays that follow a rule; a one-off holiday counts as a working day, so the alert can come a day early after one |
| `finstore.import.last.time` | `account` | Unix time of the newest statement date imported |
| `finstore.import.due` | `account` | For investment child accounts only: 1 while the account has an `import due` gap (no valuation in 70 days), 0 otherwise |
| `finstore.dump.last_success.time` | none | Unix time from the dump status file |
| `finstore.up` | none | 1, sent every minute |
| `finstore.process.start.time` | none | Unix time `serve` started. The value changes at each start, so `changes()` over it counts restarts |
| `finstore.scheduler.job.runs` (counter) | `finstore.job`, `outcome` | Scheduler job runs, by the job's registered name (the attribute is `finstore.job`, queried as `finstore_job`: Grafana Cloud's OTLP gateway sets the Prometheus `job` label from the service, so a metric attribute named `job` would be overwritten and every job would read as one series) and outcome: `ok`, `error`, `panic` or `cancelled`. `cancelled` is a job that returned an error after `serve` was told to stop, such as a deploy interrupting a running sync; it is not a failure |
| `finstore.scheduler.job.duration` (histogram) | `finstore.job` | Seconds one job run took, with buckets from 1 s to 1 hour |
| `finstore.scheduler.job.last_ok` | `finstore.job` | 1 when the job's last run ended `ok`, 0 for `error` or `panic`. A `cancelled` run does not change it. It is held in the `serve` process, not read from the database, so after a restart it is absent until each job has run once. The `status` job runs every minute, so a failing `status` shows within a minute and every other finstore gauge is stale until it recovers |
| `finstore.mcp.tool.calls` (counter) | `tool`, `outcome`, `client` | MCP tool calls, by tool (`overview`, `search_transactions`, `spending_summary`, `describe_schema`, `query_sql`, `portfolio`, `pension_summary`, `recurring_payments`, `payees`, `cash_flow`, `finance_profile`, or `unknown` for a name the server does not have), outcome (`ok`, `invalid`, `busy`, `timeout`, `refused`, `error`) and client (the grant group of the caller). Latency is `http.server.request.duration` for the route `/mcp`, one tool call per request |
| `finstore.telemetry.export.failures` (counter) | `signal` | Exports that failed, by `traces`, `metrics` or `logs` |
| `finstore.telemetry.span_attributes.dropped` (counter) | `key` | Span attributes the exporter allow-list removed, by key. A key here is a library that added an attribute; nothing leaked. The Postgres driver's own attributes (`pgx.rows_affected`, a count, and `pgx.prepare_stmt.name`, a hash of constant SQL) are on the list, so a plain query drops nothing: any key here is new |
| `finstore.store.writer_lock.held` (gauge) | `holder` | Seconds the writer lock has been held so far, by who holds it (`monzo.sync`, `monzo.backfill`, `monzo.approval`, `truelayer.sync`, `truelayer.connect`, `truelayer.approve`, `renormalise`, `load-capture`, `account`, `import`). Absent while the lock is free. Every process that can hold the lock reports it: `serve` and the commands that write |
| `db.client.operation.duration` (histogram) | `db.operation.name`, `pgx.operation.type` | Duration of each database operation, in seconds, by the statement's first word (`SELECT`, `INSERT`) and the kind of operation (`query`, `prepare`, `connect`, `acquire`, `batch`, `copy`), with buckets from 1 ms to 10 s |
| `db.client.operation.errors` (counter) | `db.operation.name`, `pgx.operation.type` | Database operations that failed |
| `pgxpool.acquired_connections`, `pgxpool.idle_connections`, `pgxpool.total_connections`, `pgxpool.max_connections` and the other `pgxpool.*` gauges and counters | `db.system.name`, `db.client.connection.pool.name` | The connection pool's statistics. The pool name is the host, port and database of the connection, never the user or a password |
| `http.server.request.duration` | OpenTelemetry HTTP server attributes, including `http.route` | Duration of every request except `GET /healthz`, in seconds, with buckets from 5 ms to 90 s |
| `go.goroutine.count`, `go.memory.used`, `go.memory.allocated`, `go.memory.gc.goal`, `go.processor.limit`, `go.config.gogc` | none | Go runtime metrics |

## Identity

Every process exports one resource: `service.name` `finstore`, `service.version` (the image tag,
such as `main-659f3b6`, or `dev` for an unlabelled build), `deployment.environment.name` and
`finstore.process.role`.

| Process | `service.instance.id` | `finstore.command` |
|---|---|---|
| `serve` | the fixed word `serve`, so its series keep their labels across restarts | absent |
| A command (`migrate`, `renormalise`, `account add`, `account list`, `account accept-difference`, `account accept-gap`, `account end`, `account scope`, `payee <subcommand>`, `category <subcommand>`, `import`, `load-capture`, `coverage`) | a new UUID for each run, so a command never writes `serve`'s series | the command's name |

`bootstrap`, `healthcheck`, `version` and `help` export nothing. `bootstrap` executes `CREATE ROLE`
with a password, and the health check runs every 30 seconds.

## Traces

`serve` makes a server span for every request except `GET /healthz`, named for the route that
answered (`GET /{$}`) and carrying `http.route`, the method, the status and the path, never the
query string or a header. A `traceparent` header on an incoming request becomes a link, never the
parent; finstore sends none to a bank. Each command makes a root span named `finstore <command>`
with `process.exit.code`; a non-zero exit marks it as an error.

Besides the server span, `serve` makes these spans. None carries a code, a state, a query string or
error text: only fixed words.

| Span | When | Attributes |
|---|---|---|
| `connect` | A connect post (`POST /connect/...`) that passed the sign-in; a request answered 404 has its server span only | `finstore.source`, `finstore.connect.outcome` |
| `callback` | A request to a callback route that reached its handler, for Monzo's route and for the TrueLayer route they share | `finstore.source`, `finstore.connect.outcome`, and `error.type` when the outcome is `failed` |
| `scheduler.job` | Each scheduled job run: a new root span, never a child of anything | `finstore.job` (the job's registered name: `status`, `hourly`, `nightly` and one per TrueLayer connection and time of day; a catch-up sync at start runs under the name of the slot it makes up), `finstore.job.outcome` (`ok`, `error`, `panic` or `cancelled`; only `error` and `panic` mark the span failed) |
| `sync.run` | One run of a source: a scheduled sync, an on-demand "Sync now" sync, a connect-time fetch or a Monzo full-history fetch. Under a scheduled job it is a child of that job's span; background work a callback, a "Sync now" post or a restart started is a new root (see below) | `finstore.source`, `finstore.run.kind` (`hourly`, `nightly`, `sync`, `connect`, `backfill`), `finstore.run.id` (the `sync.run` row), `finstore.run.outcome` (`ok`, `partial` or `failed`), `error.type` (the run's error category), `finstore.run.rows` and, for Monzo, `finstore.run.pages`. A run that did not end `ok` is marked failed with its category. Its bank calls and queries are its children |
| `monzo.fetch_range` | Each range of a Monzo full-history fetch that was attempted: a new root span in its own trace, linked to the `sync.run` span, because a fetch of years of history makes tens of thousands of spans | `finstore.source`, `finstore.range.start` and `finstore.range.end` (dates) |
| `resume` | Each worker's start-up recovery (`serve` runs it for Monzo and for each TrueLayer connection after it has bound its address and before it serves a request): a new root span | `finstore.source`, `finstore.run.outcome` (`ok`, or `failed` with `error.type`, such as `consent_lost` for a consent whose token is missing) |

**Links.** Work that outlives the span that started it gets its own trace with a link back, never a
child span. The history fetch (Monzo) or connect-time fetch (TrueLayer) that a callback starts is a
`sync.run` root linked to that `callback` span; an on-demand sync (`POST /sync/...`) links to that
request's server span; the same work that `resume` starts after a restart links to the `resume` span. The link is one way, from the run to what started it. TrueLayer's start-up approval of a consent that was awaiting it has no run span to carry a link, so its queries, lock and bank call are their own traces and `resume` links to nothing. The wait for the
writer lock is inside the run's trace for these runs. A Monzo approval wait has no span of its own: each poll is its own trace
until the approval arrives, and the history fetch that follows carries the link.

`finstore.connect.outcome` says how the request ended:

| Outcome | HTTP status | Meaning |
|---|---|---|
| `started` | 200 | A connect post served the page that moves the browser on to the bank |
| `cross_site` | 400 | A connect post that did not come from the status page |
| `start_failed` | 500 | The attempt could not be started, or gave no usable bank link. The span is marked failed |
| `exchanged` | 303 | The callback was accepted and the bank's code exchanged |
| `invalid_link` | 400 | The callback had no `state` or no `code` |
| `bank_declined` | 400 | The callback came back with the bank's `error` parameter |
| `refused` | 400 | The `state` was unknown, expired, already used or issued for a source that does not use this callback |
| `failed` | 502 or 503 | `error.type` is `exchange` (502, the exchange failed) or `attempt_read` (503, the attempt could not be read). The span is marked failed |

`finstore.source` is the source the route belongs to. On the TrueLayer callback, which both
TrueLayer connections share, it is `unknown` until the attempt the `state` belongs to has been
read, and stays `unknown` when the request ends before that (a missing parameter, the bank's error,
an unusable or unreadable attempt). A `state` issued for another source, such as Monzo's, shows
that source with the outcome `refused`.

Every call to a bank is two levels of span. A call is one `bank {METHOD} {template}` span (for
example `bank GET /accounts`) with `finstore.source`, `url.template`, the method and, when the call
fails, `error.type` (the failure category) and `finstore.bank.code` (the bank's error code, only
when it is a well-formed code string). Each attempt, including the first, is a `{METHOD}
{template}` child span with `server.address`, `server.port`, `http.response.status_code` (absent
when no response came), `error.type` on a failed attempt and `url.full`, which is the scheme, host,
base path and the allow-list's path template with no query. From the second attempt of a call
`http.request.resend_count` is the number of attempts before it, so a 429 then a 200 reads as one
call span, two attempt spans, and one `finstore.bank.retries` count with `reason` `rate_limited`. A
template such as `/data/v1/accounts/{id}/transactions` names the endpoint: a concrete path holds an
id from a bank response, so it never appears in a span, and neither does a query, a header or a
body. finstore sends no trace header to a bank, and a bank sees the same request with telemetry on
or off.

**Postgres.** `serve` and the commands that read or write through the app role (`account add`,
`account list`, `account accept-difference`, `account accept-gap`, `account end`, `account scope`, `payee`, `category`, `import`, `coverage`) and `migrate` open
their database connection with tracing. A query, a prepare, a connect or a pool acquire made while a
span is recording becomes a client span beneath it, named for the statement's first word (`SELECT`)
and carrying `db.query.text` with placeholders only (`$1`), `db.operation.name`, `db.namespace`,
`server.address`, `server.port` and `user.name`. The parameter values are never recorded, and the
database URL, password included, is never a span attribute. `migrate` traces goose's statements too,
since goose connects with the same settings. Queries outside any span make no span. A failed
statement's span carries its SQLSTATE (`pgx.sql_state`) and the status `error`: the error's own text
can quote a value, and the exporter removes it. `bootstrap` never traces: it executes `CREATE ROLE`
with a password. `renormalise` and `load-capture` open their database connection without tracing,
because they run hundreds of thousands of statements; they export their root span and the batch
steps below, and `finstore.store.writer_lock.held` still shows who holds the lock.

**Writer lock.** Where the connection is traced, each hold of the writer lock is a
`store.writer_lock` span from the request to the release, with `finstore.lock.holder` (who asked)
and `finstore.lock.wait_ms` (how long the request waited for the lock). A request that gives up
before it gets the lock, or a hold whose release fails, ends its span with the status
`database_error` (a request that gave up also has no wait). The work done
under the lock is not a child of this span: it stays a child of the span that asked.

**Batch steps.** The ledger makes one span for a catch-up (`ledger.catch_up`, with
`finstore.count` rows applied), one for each step of `renormalise` (`ledger.renormalise.create`,
`.catch_up`, `.diff` with the number of differences, `.swap`) and `load-capture` makes one for each
directory (`capture.directory`) and each transactions fetch (`capture.fetch`), each with the number
of responses. There is never a span for a row. A failed step reads `error`.

One allow-list at the exporter is the only redaction layer for spans. A span attribute whose key is
not on it is dropped and counted (`finstore.telemetry.span_attributes.dropped`); `url.full` is kept
only without a query, fragment or credentials; no span event leaves the process, so an exception
message never does; and a failed span's status text is kept only when it is one of finstore's fixed
category words or a five-character SQLSTATE, otherwise it reads `error`. The list is in
`internal/semconv`.

## Logs and trace ids

Logs go to OTLP and to stderr, from `serve` and from every command that sets telemetry up. A record
written inside a span carries that span's `trace_id` and `span_id`: OTLP records as their trace
fields, and the JSON lines on stderr (what `docker logs` shows) as `trace_id` and `span_id` keys.

## Alerts

The run gauges exist for alerts. The newest run of each scheduled kind not `ok`
(`finstore.sync.last_run.ok` below 1 for `hourly`, `nightly` or `sync`); a source rate limited in the
last 6 hours (`time()` minus `finstore.sync.last_rate_limited.time`); a current consent with no
complete history (`finstore.consent.history_ok` below 1); a connect that never came back
(`finstore.connect.unanswered` above 0); and a scheduled job whose last run failed
(`finstore.scheduler.job.last_ok` below 1). All of them except the last come from the `status` job,
so if that job is failing they all go stale.

Alerts worth having: no successful sync for 3 hours (13 hours for a `truelayer:` source, which syncs
twice a day); consent ending within 14 days; consent `lost`
or `expired`; `finstore.reconciliation.overdue` at 1 for 90 minutes; newest import older than 35 days;
`finstore.import.due` at 1 for an investment account; dump
older than 14 hours; `finstore.up` absent for an hour; `finstore.store.writer_lock.held` above an
hour for any holder (every scheduled sync waits behind it; a `serve` holder past its run deadline
means the release stuck, and a command holder is a long command).
