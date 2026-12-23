---
description: "Symptoms, causes and fixes for consent loss, rate limits, partial TrueLayer runs, reconciliation mismatches and rejected imports."
kind: guide
reader: operator
---

# Troubleshooting

This page lists what you may see on the status page, in a metric or in a command's output, the likely cause and the fix.

| Symptom | Cause | What to do |
|---|---|---|
| Consent `lost` | Monzo ended the consent, a token refresh was rejected, or nobody approved within a day; for a TrueLayer source, TrueLayer refused a refresh or a data call, or the token was missing at start (`token_missing`, after a database restore) | Reconnect from the status page |
| `finstore.consent.history_ok` is 0 | No `connect` (TrueLayer), `backfill` (Monzo) or `capture` (`load-capture`) run ended `ok` after the approval, so older rows are missing. The history is only offered just after approval | Reconnect from the status page |
| `finstore.connect.unanswered` is above 0 | A connect attempt expired unused in the last 24 hours | Nothing if you abandoned it; it clears after 24 hours. Otherwise try again and watch the browser console: it never reached the callback |
| A TrueLayer run ends `partial` with `rate_limited` | A fifth call of the day to one endpoint for one account was skipped, or TrueLayer answered 429 | Nothing: the next day's syncs catch up. Do not reconnect and sync by hand several times in a day |
| A Lloyds connect run ends `partial` (or `failed`, when it lost its consent) with `history_failed` | The full-history call of an account or a card failed (a refusal of a card read is `cards_refused` instead), the card list failed, the consent was lost, the service stopped before it ran, or a restart found the consent awaiting approval with no run recorded | Reconnect from the status page |
| A Lloyds connect run ends `partial` with `scopes_unknown` | `/data/v1/me` could not be read, even after one retry, so the granted scopes were unknown and the cards were not read | Reconnect from the status page once the bank answers. Accounts are unaffected |
| A connect run ends `partial` with `superseded` | A newer connect replaced its consent while it was fetching | Nothing: the newer connect fetches instead |
| A run ends `partial` with `cards_refused` | The bank refused a card read although `/me` lists `cards`. The consent is kept and the run made no further card call | Nothing breaks: accounts sync as usual. Check whether the bank offers cards on this consent; reconnecting may help. Cards stay as they were |
| A run ends `partial` with `card_key_shared` | Two cards in one list share their last four digits, so both were skipped | [Cards that share their last four](truelayer-cards-and-pending.md#cards-that-share-their-last-four) |
| `finstore.truelayer.optional_reads` has result `sca_required` for the standing orders and direct debits endpoints | The bank only answers those two reads shortly after you authenticate at the bank, so every scheduled sync is refused (403 `sca_exceeded`) and only a connect reads them. Expected for Lloyds; it applies to any TrueLayer connection whose bank answers this way. The run stays `ok`, the stored mandates are kept, and they are as old as the last connect | Nothing. To refresh the mandates, reconnect from the status page |
| `finstore.truelayer.optional_reads` has results `refused`, `failed` or `unsupported` for an endpoint | The bank does not honour a scope the consent lists, or the call keeps failing. The run is not marked partial by an optional read | Check the endpoint's results over several days: an endpoint with no `ok` for 48 hours is worth an alert, except the standing orders and direct debits endpoints, which a bank that needs recent authentication answers only at a connect (`sca_required`). A consent without `cards` makes no card call: reconnect to add it |
| `finstore.truelayer.cards_unlisted` is above 0 | A card account that has not ended is missing from the newest card list, usually a replaced card | [End the old card's account](truelayer-cards-and-pending.md#ending-a-replaced-card) |
| Coverage shows "the Monzo window closed before this range was fetched" | The five minutes ran out | Reconnect: unfinished ranges are fetched first |
| Coverage shows "no completed fetch covers this period" | The service was down or disconnected for more than 90 days | Reconnect: the full-history fetch fills it |
| A Monzo account shows `mismatch` | The stored transactions do not add up to the bank's balance | A sync usually clears it. If it lasts, compare `raw` with `core` and run `renormalise --verify`. A closed account with a difference that will never change can be accepted with `account accept-difference` |
| A credit card shows `mismatch` | Its balance moved by something other than the transactions stored since the last readings: a transaction with the wrong sign (a difference of twice its amount), or one the bank never listed | Compare the card's transactions in `agent.transactions` with the bank's app over the days since `reconciled_through`. A difference that will never change can be accepted with `account accept-difference` |
| An import exits 2 | The statement failed a check, belongs to another bank account, was given with the wrong `--format`, or its layout changed | The message says which. The file is kept in `raw.import_file` and nothing was stored. A wrong format: give it again with the right one. A changed layout: the reader needs updating, then `renormalise` |
| Coverage shows "no file covers these days" | A statement was skipped | Import the missing statement |

| `serve` stops at start with "the stored record was built by normaliser revision" | The database was built by another version of finstore | Run `finstore migrate`, then `finstore renormalise`. See [Updating](updating.md#when-the-normaliser-revision-changes) |
