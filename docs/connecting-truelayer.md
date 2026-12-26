---
description: "Connect Lloyds and Monzo standing orders and direct debits through TrueLayer Open Banking: scopes, syncs, rate limits and reconnecting."
kind: guide
reader: operator
---

# Connecting through TrueLayer

This page covers the optional TrueLayer Data API connections: what each one reads, how to enable them, how they sync and how to renew them.

TrueLayer's Data API adds two connections, each its own source with its own consent:

- **`truelayer:ob-lloyds`**: the Lloyds accounts, their transactions, balances, standing orders
  and direct debits, their [pending transactions](truelayer-cards-and-pending.md#pending-transactions), and the Lloyds credit
  cards. Its accounts are `lloyds-joint`, `lloyds-current` and so on, and are checked by running
  balance (see [How the data is checked](data-model.md#how-the-data-is-checked)). A credit card is an account
  of its own, `lloyds-card-<last four digits>`, of type `credit_card`, checked by balance movement.
- **`truelayer:ob-monzo`**: standing orders and direct debits for the Monzo accounts finstore
  already holds from Monzo's own API, and the list of Monzo's cards, which is only stored. It
  creates no account: each mandate attaches to the Monzo account with the same
  [bank reference](importing-statements.md#bank-references), so connect Monzo first. Pots are skipped. Monzo's own
  connection stays the only source of Monzo's transactions and balances.

Both connections also read `/data/v1/info` once a local day when the consent allows it. That is the
account holder's identity as each bank holds it: name, addresses, date of birth, emails and phones.
It is stored in `raw` and `agent.identity` shows it (see [Reading the data](querying.md)):
the newest readable answer for each TrueLayer source, so `finstore_agent` and the other readers can
read it. It is personal data, and it sits in the nightly dump and the backups like every other bank
body.

## Scopes and the cards reconnect

A run takes the scopes from the `/me` answer of the consent it
runs under, and calls `/data/v1/cards` and everything under it only when `cards` is among them, and
`/data/v1/info` only when `info` is. A consent made before cards were added lacks `cards` until you
reconnect it, so reconnect Lloyds and Monzo (TrueLayer) once from the status page after updating.
Pending transactions and the account detail need no reconnect. When `/me` cannot be read, a run
treats `cards` and `info` as not granted.

## Mandates and SCA

Lloyds answers the standing orders and direct debits reads (`/standing_orders` and `/direct_debits` of each account) with 403 and the error `sca_exceeded` ("SCA exemption has expired") once the window after you authenticate at the bank has passed: the connect, which runs straight after the approval, reads them, but a scheduled sync does not. A scheduled sync that gets that answer keeps the mandates already stored (they are not replaced, ended or cleared), is not marked `partial`, does not touch the consent, and counts the read on `finstore.truelayer.optional_reads` with the result `sca_required`. So **Lloyds mandates are refreshed only at a connect**: a standing order or direct debit cancelled or added at the bank shows up after you reconnect, not before. The same answer on a connect, or any other 403 or error on these reads, is handled as before: the run ends `partial`. TrueLayer's support notes that some banks answer these two reads outside the SCA window with `access_denied` instead of `sca_exceeded`. finstore reads `access_denied` on any ledger read as the loss of the consent, so such a bank would end its consent at the first scheduled sync. Lloyds has not been seen to do this; if a consent ends `lost` with `access_denied` at a scheduled sync right after a working connect, look at which endpoint was refused (`raw.api_response`) before reconnecting.

## Refused card reads

The card reads of a Lloyds run (the card list, each card's transactions and balance) are ledger reads, but a refusal of one (401, 403 or `access_denied`) never ends the consent: a `cards` scope the bank does not honour must not cost the working account feed. The run ends `partial` with `cards_refused`, makes no further card call (not even a pending read), and its account reads are unaffected. On a connect the missing card history does not make the run `history_failed`. A refused token refresh is not a refusal of the card call and still ends the consent, as it does anywhere else.

## Optional reads

The pending transactions, Monzo's card list and `/info` are optional reads. They
come after every ledger read of a run, and nothing a bank answers to one of them changes the run's
outcome or ends a consent: a refusal (401, 403, `access_denied`) is only counted, a 403 `sca_exceeded` (a bank that answers the read only shortly after you authenticate; Monzo does this for `/info`, so its identity is refreshed only at a connect) is counted `sca_required` and logged at info level, a 429 stops the
run's remaining optional reads, and a bank that says an endpoint is unsupported (501, or the codes
`endpoint_not_supported` and `not_supported`) is logged at info level. Each is counted by
`finstore.truelayer.optional_reads` (see [Telemetry](telemetry.md#metrics)).

To turn them on, create a TrueLayer Data API client with the redirect URI
`<FINSTORE_PUBLIC_URL>/callback/truelayer` and set `FINSTORE_TRUELAYER_CLIENT_ID` and
`FINSTORE_TRUELAYER_CLIENT_SECRET` (both or neither: one without the other stops the service at
start). Leave `FINSTORE_TRUELAYER_AUTH_URL` and `FINSTORE_TRUELAYER_API_URL` at their defaults
unless you use TrueLayer's sandbox. With neither credential set, the service runs Monzo only and
the status page shows no TrueLayer section.

## Connecting

Each connection has its own section on the status page. Press "Connect Lloyds
(TrueLayer)" or "Connect Monzo (TrueLayer)", approve at the bank, and the browser comes back to
`/callback/truelayer`. There is no approval wait: the consent is active as soon as you are back, and
the connect-time fetch runs at once (for Lloyds, every transaction since 2024-08-01, then the
balance). If the Lloyds history call fails, the connect run ends `partial` with `history_failed`;
reconnect to fetch it again. A Lloyds connect that loses its consent (the bank refuses a call with 401
or `access_denied`) ends `failed`, still with `history_failed`, because its history is missing too;
the consent row keeps why it was lost. A restart that finds a Lloyds consent still awaiting its
approval with no connect run recorded for it (the callback could not write one) records the run
`partial` with `history_failed` before it approves the consent, so the lost history is alerted on.
Declining at the bank changes nothing.

## A connect replaced mid-fetch

Press connect again while the first connect is still fetching and
the second callback replaces the first consent and cancels its fetch. The cancelled run ends
`partial` with `superseded` (not `cancelled`, and for Lloyds not `history_failed`: the newer connect
fetches the history), and nothing is logged as an error. A run stopped by `serve` shutting down is
`cancelled` instead, or stays `history_failed` for a Lloyds connect that had not fetched its history.

## An unreadable `/me`

A connect reads `/data/v1/me` when it approves the consent, for the expiry
and the granted scopes, and reads it once more after two seconds when the first read fails. If both
fail, the consent is approved for 90 days and the run has no scopes, so it makes no card call and no
`/info` call. A Lloyds connect that is otherwise `ok` then ends `partial` with `scopes_unknown`, so the
skipped card reads show: the card history older than a scheduled run's 35 days is lost until the next
reconnect, and `finstore.consent.history_ok` stays 0 until then. Reconnect from the status page when
the bank is answering. The retry counts as a second call to `/me` that day toward the daily limit.
A Monzo (TrueLayer) connect reads no ledger data from `cards`, so it stays `ok`.

## Syncing

Each connection syncs at 06:20 and 18:20 in `FINSTORE_TIMEZONE`, each up to five
minutes late at random: accounts and mandates (Lloyds refuses the mandate reads outside the window after a connect, so its mandates are refreshed only at a connect), and for Lloyds the last 35 days of transactions and
the balance, and the same for each credit card when the consent has the `cards` scope. The ledger
reads come first; the optional reads (pending transactions, Monzo's card list, `/info`) follow, so
a rate limit on one never costs ledger data. TrueLayer allows four calls a day to each endpoint
for each account, and each card is counted by its own key. The service counts
its own calls in `raw.api_response` and skips a fifth (the run ends `partial` with `rate_limited`);
a connect day uses three. A `raw.api_response` row with status 0 and no body records a call that got
no whole response (a transport failure): it may still have reached the bank, so it counts toward the
daily limit.

When a connection's consent is active, its section on the status page also offers a "Sync now"
button. Pressing it returns you to the status page with “Sync started” if it started a background
sync, or “A sync is already running” if the connection already had one. The notice does not report
completion. Each on-demand sync makes the same
calls as a scheduled sync and shares the same four-calls-a-day limit for each endpoint and account:
on a day that already had a connect and both scheduled syncs, "Sync now" spends the fourth call,
and a fifth ends `partial` with `rate_limited` while leaving the consent active.

## Catching up after a restart

A slot that passes while the service is down is not run late by
the schedule: the connection waits for the next one, which can be many hours, and its "no
successful sync" alert stays open until then. So at start, after the restart work above, `serve`
checks each TrueLayer connection once. A connection with an active consent whose newest successful
run is older than the most recent slot (a connect run counts, and with no successful run at all the
approval stands in for it) gets one sync, a random moment up to a minute after start. It goes
through the normal scheduled path: the writer lock, a `sync` run row and the same metrics, under the
job name of the slot it makes up. A connection that is up to date is left alone, and so is one with
no consent, one awaiting approval, or one that is `lost`, `expired` or past its expected expiry: no
run and no bank call. The schedule itself does not change, the catch-up runs once per start, and the
four calls a day to each endpoint still apply (the run is `partial` with `rate_limited` rather than
over the limit). A sync that fails does not count as a success, so the next start tries again.

## Reconnecting

finstore holds three consents, each on its own 90-day clock: Monzo's own and the
two TrueLayer ones. The status page lists them together, so renew all three in one sitting. A
reconnect is a fresh connect: the old consent becomes `replaced` and the new one active, and Lloyds
refetches its full history. A consent ends `lost` when TrueLayer refuses a token refresh or a ledger data
call (a refused card read or optional read does not); reconnect from the status page.
