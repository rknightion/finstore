---
description: "Create an account for a bank that has no API, import its PDF or CSV statements, and handle gaps, ended accounts and bank references."
kind: guide
reader: operator
---

# Importing statements

This page covers accounts fed by statement files: creating the account, importing statements, accepting a gap, ending an account and bank references. Pension and investment files are on [Importing pension and investment files](investment-accounts.md).

## Create the account and import a statement

An account fed by statement files is created once:

```sh
docker exec finstore finstore account add --slug bank-joint --type joint --currency GBP \
  --name "Joint account" --expects-imports
```

`--type` is `current`, `joint`, `savings`, `mortgage` or `platform` (see
[Investment accounts](investment-accounts.md)). `--expects-imports` makes the account show "import
due" in the coverage view when its newest statement is more than 35 days old.

Then each statement is imported from standard input:

```sh
docker exec -i finstore finstore import --account bank-joint --format halifax-pdf < statement.pdf
```

| Exit code | Meaning |
|---|---|
| 0 | Imported, or "already imported" when this exact file was imported into this account before |
| 2 | Rejected, with the reason. On a live import the file is kept in `raw.import_file` and no rows were stored, and giving a rejected file again is rejected again. With `--dry-run`, nothing is stored |
| 3 | The account is unknown, or is fed by an API |

Every command exits 1 for any other failure, such as a database it cannot reach, and 64 for a
command line it cannot understand.

Add `--dry-run` to check a file and preview the transaction or row counts without storing anything
in `raw.import_file`, `sync.run` or `core`:

```sh
docker exec -i finstore finstore import --account bank-joint --format halifax-pdf --dry-run < statement.pdf
```

A dry run exits 0 with the preview counts on a valid file and exits 2 with the refusal reason on
a failing file, leaving the database unchanged so a later live import of that file is still a
first attempt.

The first PDF statement imported into an account ties the account to that statement's sort code
and account number, its bank reference. A later statement with different numbers is rejected, so a
statement cannot land in the wrong account by a slip of `--account`.

A file rejected because the reader misread it is not lost: the bytes are stored. Once the reader
is corrected, `finstore renormalise` reads every stored file again.

## Statement formats


- **`halifax-pdf`**: the PDF statement the Halifax app produces. The reader checks that the rows
  add up to the statement's totals, that each row's running balance follows from the previous one,
  that the last balance equals the statement's closing balance, that the rows are in date order,
  and that every row is dated inside the statement's printed period. A description that runs on
  to the top of the next page, under the repeated table header, is read as part of its row. A file
  that fails any check is rejected whole.
- **`manual-csv`**: for anything typed up by hand, such as a mortgage. UTF-8, with the header
  `date,type,amount,balance_after,description`. `date` is `YYYY-MM-DD`; `amount` and
  `balance_after` are decimal pounds; `amount` is signed, and each `balance_after` must equal the
  previous one plus `amount`. Rows are oldest first, and a file whose dates go backwards is
  rejected.

When statements of the same format overlap and the shared rows match, those rows keep the same
keys and are stored once. That is how a part-month statement followed by the full month works.
Statements can be imported in any order, oldest last if that is how you find them.

Include all of a day's transactions in each file that covers that day, especially when making a
CSV by hand. If two identical transactions from the same day are split across overlapping files
of the same format, finstore can store them as one even when coverage shows `reconciled`.

Overlapping statements in different formats (for example `halifax-pdf` and `manual-csv` covering
the same days), or a re-imported file where a row's description, amount or running balance changed,
produce distinct keys and leave both entries stored. Reconciliation checks every day's stored rows
against their running balances and statement bounds, so any duplicate or balance conflict fails as
a `mismatch` with `failed_on` naming the earliest failing day. Non-overlapping statements in
different formats still join normally when their balances match.

If two statements do not join up, both are still imported, and the gap between them is recorded and
shown in the coverage view until the missing statement arrives. For PDF statements a gap is a break
in the printed periods or in the balance. For `manual-csv` only the balance can show it, so a
skipped stretch in which money in equalled money out goes unnoticed.


## Accepting a gap

Some banks issue no statement for a month with no transactions, so the gap before the next one never
closes. When the statements either side of such a gap join (the earlier one's closing balance is the
later one's opening balance), accept it with the dates `coverage` prints for it:

```sh
docker exec finstore finstore account accept-gap --slug bank-joint --from 2024-01-31 --to 2024-03-01 \
  --reason "no statement for February: no transactions"
```

The entry is kept in `raw` with its reason, so a rebuild replays it. The accepted gap is no longer
a break: the account reconciles through its newest statement and `agent.coverage` leaves the gap
out. The command is refused, and records nothing, when the account has no gap with those dates or
when the balances either side of it differ: money moved in between, and only the missing statement
closes that gap. Running it again for the same gap replaces the reason. A later statement that
leaves a new gap counts as usual.

## Ending an account

When another source takes over an account from a date (for example a bank API that continues an
account until now fed by statements), end the old account at the last day it should hold:

```sh
docker exec finstore finstore account end --slug bank-joint --last-date 2024-08-21
```

The entry is kept in `raw` like any other operator entry, so a rebuild replays it. The ended
account's transactions and balances after that date stay stored, but `agent.transactions`,
`agent.balances` and `agent.coverage` leave them out, so the days the new account holds are never
shown twice. Its statements that start after the date raise no continuity gap, it is never "import
due", and `agent.accounts.ended_on` shows the date. Statements from before the date can still be
imported into it.

Running the command again with another date replaces the date. `--clear` in place of `--last-date`
removes the end. Record the end before the new source first fetches the account, so the overlap
never shows.

## Bank references

An account's bank reference is its sort code and account number, digits only, joined by a space
(`112233 12345678`). A statement import sets it as above; Monzo's own account list sets it for the
accounts Monzo gives numbers for (current, joint and business accounts). `agent.accounts.bank_ref`
shows it.

Two accounts from different sources may share a bank reference only while one of them has ended.
Any other shared reference means one bank account is held twice: both accounts are reported as a
mismatch in `agent.coverage`, with a gap naming the other account, until one of them is ended.

A credit card has no sort code or account number, so it has no bank reference. Its key is `card:`
and the last four digits of the card's partial number, and that key stands in for the reference on
every per-card call. A card whose partial number does not end in four digits is skipped with a
warning. Two cards in one list that share their last four digits are both skipped for that run, a
warning is logged and the run ends `partial` with `card_key_shared`, since merging two cards into
one account would be worse than having neither.
