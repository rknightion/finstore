---
description: "Read finstore data with SQL: the finstore_agent and finstore_mcp roles, the coverage view to check first, source records and the investment views."
kind: reference
reader: user
---

# Querying the data

This page covers who can read the database, which view to read first, and the views for investment accounts. The classification views are on [Insight views and corrections](insight-views.md), and the full column lists are in the [schema reference](schema-reference.md).

## Database roles

There are four database roles. Three can log in: `finstore_owner` (migrations and `renormalise`),
`finstore_app` (the service and the other commands) and `finstore_mcp` (read only, below, and only
once `FINSTORE_MCP_PASSWORD` is set). `finstore_agent` has no login.

Give a reader the role `finstore_agent`. It has no login and no password of its own: grant it to a
login role you create. It can read the `agent` schema and nothing else, so it cannot see raw
payloads, tokens or the sync tables.

```sql
CREATE ROLE reporting LOGIN PASSWORD '...' IN ROLE finstore_agent;
```

For a reader that needs more than the views, there is `finstore_mcp`: a login with SELECT on every
table and view in `agent`, `core`, `raw` and `sync`, and no right on `secret` (the bank tokens),
none to write and none to create anything in those schemas or in `secret` or `public`, in any
session. Its settings are defaults, not locks: a login as the role can change them for itself
(`SET`, and `ALTER ROLE finstore_mcp ...`, which any role may run on itself), so a direct login is
trusted with the role's reads and not with its limits. What it cannot change is `temp_file_limit`
(1 GB, superuser only). The defaults are every transaction read only, `statement_timeout` 15 s,
`lock_timeout` 2 s, `idle_in_transaction_session_timeout` 30 s, and at most four connections. The
database grants `TEMPORARY` to every role by default, which would let a direct login that turned
read-only off fill the disk with temporary tables, so `bootstrap` revokes it from `PUBLIC` and
from the app, agent and MCP roles: only `finstore_owner` holds it, and a `CREATE TEMP TABLE` as
`finstore_mcp` fails with SQLSTATE 42501. The endpoint's own reader does not rely on the defaults: it sends the four timeouts and read-only mode
as startup parameters of each connection, and runs each statement in an explicitly read-only
transaction. Running `bootstrap` again resets anything the role changed for itself, role-wide or
per database, and says so: when it finds the role's settings different from the ones above it
resets them and writes one warning line to stderr for each kind, `mcp role settings drifted and were
reset`, with `kind` (`role_setting` or `database_setting`) and `count` (how many settings
differed, whether changed, added or removed). It never names a setting or a value, because the
role chose them. A fresh role, and a run that finds nothing different, write nothing. Nothing
notices a change made between two runs of `bootstrap`, and `bootstrap` does not detect a changed
password: it sets the password again every run.
`bootstrap` creates the role and applies the settings, and gives it a login when
`FINSTORE_MCP_PASSWORD` is set; `migrate` grants it its reads, again after every `renormalise` swap,
so `bootstrap` must have run first. No view or function in those schemas depends on `secret`, and
none is `SECURITY DEFINER`; a test fails if one does. It can read `raw.api_response` bodies, which
are account data, and `agent.identity`, which is personal data: give the role only to a reader you
would trust with all of it.

## Check coverage first

Every view in `agent` carries a comment that states its rules (pence, what is not additive with the
ledger, pot transfers, ended accounts). `psql`'s `\d+ agent.transactions` shows it, and so does any
tool that lists a schema.

Start with `agent.coverage`: one row per account with the earliest and latest dates held, the
transaction count, whether the stored transactions agree with the bank's balance, and every known
gap with its reason. A reader should check it before trusting a total. Its `source` column says where the
account's data comes from: `monzo` for Monzo's own API, `truelayer:<provider>` for an account
TrueLayer feeds, `investment:<provider>` for a pension or investment account, and the file source for a statement-fed account. The status page shows the same
as its Feed column.

## Source records

Each account and transaction also carries the source's own record, for anything the named columns
leave out:

- `agent.accounts.detail` is the latest account object Monzo returned for the account (from
  `/accounts`) or the pot (from `/pots`), as JSON. It is null for a file-fed account. It is read
  from the newest successful response for each request, newest by when it was fetched, so a
  capture loaded later with older responses does not replace it. A stored body that cannot be read
  as JSON is skipped. Monzo keeps closed accounts and deleted pots in those lists. The account
  object includes Monzo's identifiers for the account (account number and sort code), its owners'
  names and Monzo user ids, so anyone given `finstore_agent` can read them. For a TrueLayer account
  or card it is the account or card object the bank listed newest (`core.account.detail`); an
  account missing from the newest listing keeps the one it was last seen with. A TrueLayer account
  object holds the account number, sort code and IBAN, and a card object the card's partial number
  and the name on it, so the same warning applies.
- `agent.identity` is the account holder's identity as each TrueLayer source holds it: one row per
  source (`source`, `fetched_at`, and `info`, the whole `/data/v1/info` response body as JSON,
  which holds the name, date of birth, addresses, phone numbers and email addresses) from the
  newest successful answer whose body is readable as JSON. A newer answer that is not readable is
  skipped. It is the only view that shows identity data, and it is personal data: a reader of
  `agent` can read it.
- `agent.transactions.detail` is the latest version of the transaction's source record: the whole
  Monzo transaction object, or the parsed statement row for an imported one. Earlier versions are
  in `agent.transaction_history`.
- `agent.transactions.pot_slug` names the pot a Monzo pot transfer moved money to or from (the pot
  id in the transaction's metadata, when it is a pot finstore holds), whatever the transaction's
  status. It is null for every other transaction.

`agent.accounts` ends with `bank_ref` (see [Bank references](importing-statements.md#bank-references)), `ended_on`
(see [Ending an account](importing-statements.md#ending-an-account)) and `pending_as_of`: when the newest pending
response for the account was fetched, null when no pending read has succeeded. It tells a reader
how fresh the pending list is even when that list is empty.

## Investment views

Five views read the investment tables. None is additive with `agent.transactions`, and investment
rows never reach spending. Each leaves out an ended account's rows after its end date, and each
carries a comment with its rules.

| View | One row per | Rules |
|---|---|---|
| `agent.holdings` | Instrument per account, at the newest capture | Units, price and value are as reported on `as_of`. `expected_units` and `unit_difference` (reported minus expected) come from the last checked snapshot, dated `checked_as_of`, which can be older than `as_of`. A position missing from either side appears, with the other side null |
| `agent.investment_events` | Current provider ledger row | Only `cash_minor` sums to cash and only `flow_minor` sums to external flows, both always in the account's currency. `gross_minor` is the printed amount, in `currency`, and includes a dealing fee on a buy. `effective_date` is `settle_date`, else `order_date`. Trade note columns are null when no note matches; `isin` comes from the note, or from the instrument's provider key when it is an ISIN |
| `agent.valuations` | Account and date, from that date's latest capture | Values are not cash balances. A value of 0 is real |
| `agent.pension_statements` | Winning statement | Figures are as printed, and a statement that lost to an overlapping reissue is left out. A null `charges_minor` is unknown, never zero |
| `agent.investment_returns` | Account and measured interval | See below |

`agent.investment_returns` measures each interval `(opening_date, closing_date]`, the opening day
excluded:

```text
return = closing value - opening value - external flows with an effective date in the interval
```

It never uses a statement's growth figure, because one provider prints growth before charges and
another prints performance after them. `interval_kind` is `statement` (a winning statement's period,
opening the day before its first day), `since_statement` (the newest winning statement's closing to
the newest capture) or `no_statement`. No opening value is assumed before the first statement.

`return_minor` and `net_flow_minor` are null together, and `null_reason` says why. The reasons are
tested in this order:

| `null_reason` | Meaning |
|---|---|
| `statement_missing` | The account has no statement |
| `flows_unverified` | A ledger account is not reconciled through the closing date, or a statement-only interval is not exactly one winning statement that passed its contribution and continuity check |
| `flow_unsettled` | An external flow has `order_date <= boundary < settle_date` at either end of the interval |

`value_change_minor` is shown whenever both values are known. `tax_year` (such as `2025-26`) is set
only on an interval of exactly one tax year, 6 April to 5 April. Sibling transfers count as flows of
each account, so they cancel when a platform's children are added up.


## Pots

Two views follow the money into and out of pots:

- `agent.pot_transactions` has one row per Monzo transaction that moved money into or out of a pot
  finstore holds: the pot, the account the transfer was made on (which can be a joint account, not
  the pot's parent), the date and time, `amount_minor` from the pot's side (positive into the pot),
  the currency, the description, Monzo's `trigger` (such as `coin_jar` for round-ups, `user` or
  `scheduled_payment`; null when Monzo gives none), the status and the full record in `detail`.
  Declined transfers are left out, and so are transactions Monzo stopped returning. Pending
  transfers are kept, because they already move the pot's balance. Some transfers carry the
  trigger `interest_payout`; they are listed and counted like any other transfer. What Monzo does
  not list is the interest it credits inside a savings pot.
- `agent.pot_reconciliation` has one row per pot: its parent account, the pot type Monzo reports
  (`default` is a plain pot), whether it is closed, its latest balance and when that was read, the
  net and count of its transfers as at that reading (the transfers in `agent.pot_transactions`
  made at or before it, so one made since is not counted until the next reading; all of them for a
  pot with no reading), the difference (balance minus transfers) and a `reason`:

  | `reason` | Means |
  |---|---|
  | `matches` | The transfers sum to the balance |
  | `interest_not_listed` | A savings pot whose balance is above its transfers. Monzo pays the interest inside the pot and does not list it. Only the types `instant_access` and `flexible_savings` count as savings pots; a pot of any other type falls to `unexplained` |
  | `unexplained` | Anything else, including a pot with no balance reading (its balance and difference are null) |

  A pot that shows `unexplained` for a single run next to a transfer made at about the same time is
  a timing effect of the balance reading, not a fault. The view compares the pot's balance, which
  Monzo reports as it stood when finstore read it, with the transfers whose Monzo `created` time is at
  or before the time of that read, which is finstore's clock. A transfer made a few seconds either
  side of the reading, or a small difference between the two clocks, can fall on the wrong side for
  one run. The next reading counts it on the right side, and the pot shows `matches` again with
  nothing changed. Look again after the next sync before treating it as a gap; a pot that stays
  `unexplained` over several readings is a different matter.
