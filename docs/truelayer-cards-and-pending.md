---
description: "How finstore stores TrueLayer pending transactions, Lloyds credit cards, standing orders and direct debits, and what to do about card clashes."
kind: explanation
reader: operator
---

# TrueLayer pending transactions, cards and mandates

This page covers the data the TrueLayer connections add beyond the ledger: pending transactions, credit cards, and standing orders and direct debits (mandates). It also covers the two card problems that need you to act.

## Pending transactions

`agent.pending_transactions` lists the pending transactions the bank gave for each Lloyds account
and card in its newest pending response: `account_slug`, `source`, `as_of` (when that response was
fetched), the transaction id, date, `amount_minor`, currency, description, merchant name and the
whole row in `detail`. An ended account has none. Amounts are signed as the account's settled rows
are: an account's as the bank gave them, a card's from its `transaction_type` (a purchase is
negative).

**These rows are not additive with the ledger.** TrueLayer gives a settled transaction another id
than the pending row it was, so a payment is in this view until the bank stops listing it as
pending and in `agent.transactions` once it settles; a sum over both counts it twice. Monzo is the
other way round: its pending rows are already in `agent.transactions` with status `pending` and in
its sums, because Monzo keeps one id from pending to settled, so this view has none of them and the
Monzo connection through TrueLayer reads no pending transactions.

An account that has had no successful pending read has no rows and a null `pending_as_of`; one
whose last read found nothing pending has no rows and a `pending_as_of` that says when.


## Credit cards

A Lloyds credit card is an account of type `credit_card`, `lloyds-card-<last four digits>`, in
`agent.accounts`, `agent.transactions` and `agent.balances`, with its card object as `detail` and
no bank reference. In the ledger a card is a liability: a purchase is negative, a repayment is
positive, and the balance is minus what is owed. The sign comes from the transaction's
`transaction_type`, not from the sign the bank wrote, and a card transaction whose type is neither
`DEBIT` nor `CREDIT` is rejected as an unexpected body. A card is reconciled `balance_movement`
(see [How the data is checked](data-model.md#how-the-data-is-checked)): its balance must move by exactly the
transactions stored between two readings, so a transaction with the wrong sign shows as a
`mismatch` of twice its amount. Like any checked account, a card has gaps in `agent.coverage`
for days no completed fetch covers. A connect fetches a card's history from 2021-01-01, and a
scheduled run the last 35 days.

A card transaction's `running_balance` in `agent.transactions.detail` is the bank's own record and
keeps the bank's sign. It is not flipped to the ledger's: the sign change that makes a purchase
negative applies to `amount_minor` and to `agent.balances` (minus what is owed), never to
`detail`. So do not compare a card's `detail` running balance with `agent.balances` without
allowing for that, and never sum it with ledger amounts.


## Standing orders and direct debits

Standing orders and direct debits ("mandates") have a view each, with one row per mandate per account:

- `agent.standing_orders`: the account, the source that reported it, its bank reference and key,
  the payee, reference, frequency and status, the first, next and final payment dates and amounts
  as the bank gives them, when it was first and last seen, `disappeared_at`, and the full source
  record in `detail`.
- `agent.direct_debits`: the same for a direct debit, with its name, status and the date and
  amount of the previous payment.

A mandate is keyed by the bank's mandate id where it gives one, otherwise by its name (a direct
debit) or its payee, reference and frequency (a standing order), with `#2`, `#3` added to the key of
identical ones (a `#` or `\` in the bank's own text is stored as `\#` or `\\`, so the two never clash). Editing a standing order's reference therefore shows as one mandate ending and
another starting. A mandate the bank's latest complete list leaves out gets `disappeared_at` (it was
cancelled), cleared if it comes back. A Lloyds sync that is refused the read (403 `sca_exceeded`, see [Mandates and SCA](connecting-truelayer.md#mandates-and-sca)) leaves the list untouched, so a cancellation shows only after a reconnect. A mandate whose bank reference no account holds yet has a null
`account_slug` until a later fetch or a `renormalise` attaches it.


## Cards that share their last four

Two cards in one list that end in the same four digits cannot be told apart, so finstore keys
neither: every run while the clash lasts ends `partial` with `card_key_shared` (a warning with a
count, no card detail), the two cards get no account and no rows, and the accounts keep syncing as
usual. Because a `partial` run does not count as a successful sync, `finstore.sync.last_run.ok`
reads 0 for the source and its last-success time stops moving, so the Sync Run Not OK and the
no-successful-sync alerts fire until the clash ends. finstore has no setting that keeps one of the
two. What to do:

1. **Find the two cards.** The newest stored card list is in `raw`. It holds card numbers and names,
   so read it where the data is allowed to be seen:

   ```sql
   SELECT fetched_at, raw.json_body(body) -> 'results' AS cards
   FROM raw.api_response
   WHERE source = 'truelayer:ob-lloyds' AND endpoint = '/data/v1/cards' AND status = 200
   ORDER BY seq DESC LIMIT 1;
   ```

   Two entries have `partial_card_number` ending in the same four digits.
2. **End the clash at the bank.** Have the bank replace one of the two (a replacement has a new
   number) or close the one you no longer use, so that the list no longer holds both. The next
   scheduled sync then reads both or the remaining card, the run ends `ok` again and the alerts
   clear. A replaced card follows [Ending a replaced card](#ending-a-replaced-card).
3. **Meanwhile.** Neither card is tracked while they clash, and their history is fetched when the
   clash ends (a connect asks from 2021-01-01, a scheduled run for 35 days, so reconnect once it
   has ended if the clash lasted longer than that). If you need the alerts quiet for the duration,
   silence them in Grafana; do not reconnect, which does nothing for this.

## Ending a replaced card

A new card number is a new key and so a new account. The old account stops being listed but stays
open with its last balance, so a sum of card balances would count the debt twice (and if TrueLayer's
card resource is the account rather than the plastic, the new key's history repeats the old rows).
finstore warns when a card account that has not ended is missing from a successful card list, and
sets `finstore.truelayer.cards_unlisted` to how many. The gauge has a value from start: `serve`
seeds it from the newest stored card list and the card accounts the ledger holds, so a card
that was already missing is visible after a restart and not only after the next card list. The
warning carries the source and a count
only, since nothing from a bank response goes in a log. Find the card in the data: the open card
accounts that stopped getting new rows are the ones, for example

```sql
SELECT a.slug, c.latest_date
FROM agent.accounts a JOIN agent.coverage c ON c.account_slug = a.slug
WHERE a.type = 'credit_card' AND a.ended_on IS NULL
ORDER BY c.latest_date NULLS FIRST;
```

(`agent.accounts.detail` holds the card object, with its partial number and name). End the old
account the day before the new card's first row:

```sh
docker exec finstore finstore account end --slug lloyds-card-1234 --last-date 2026-11-30
```

The old account's later rows are then left out of the agent views and its balance out of the
current balances.
