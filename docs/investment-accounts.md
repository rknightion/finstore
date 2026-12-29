---
description: "Import pension and investment files: platform and child accounts, Aviva captures, Fidelity CSVs, Freetrade activity statements and annual statement PDFs."
kind: reference
reader: operator
---

# Importing pension and investment files

This page covers pension and investment accounts: how a provider becomes a platform account, the files each provider's reader accepts, and how each file is checked and stored. Bank statements are on [Importing statements](importing-statements.md), and the routine that takes files from a provider is on [Capturing pension and investment data](capturing-investment-data.md).


A pension or investment provider is one **platform** account, created once. `--provider` is
required for this type, is `fidelity`, `aviva` or `freetrade`, and is refused for every other type:

```sh
docker exec finstore finstore account add --slug <slug> --type platform --provider <fidelity|aviva|freetrade> \
  --currency GBP --name "<name>" --expects-imports
```

Files are imported against the platform with `--account <slug>`, because one file can span several
provider accounts. The first file naming a provider account creates a **child** account under the
platform. Its `source_key` is the provider's account number and its slug ends in that number's last
four alphanumeric characters. A trade confirmation is matched by its account number alone, so it
never creates a child: it is stored against the platform and that number, and joins the child once one
exists. A Freetrade file names no account number, so its child is keyed by the product and its slug
has no last four (see [Freetrade activity statements](#freetrade-activity-statements)).

| Product | `type` | Slug |
|---|---|---|
| Fidelity SIPP | `pension` | `<platform>-sipp-<last four>` |
| Fidelity Investment ISA | `isa` | `<platform>-isa-<last four>` |
| Fidelity Cash Management Account | `investment_cash` | `<platform>-cash-<last four>` |
| Aviva pension plan | `pension` | `<platform>-pension-<last four>` |
| Freetrade SIPP | `pension` | `<platform>-sipp` |

`--format` also accepts each provider's formats, described after this section's tables.

A rejected investment file exits 2 with one of these reasons, and its bytes stay in `raw`:

| Category | Meaning |
|---|---|
| `account_mismatch` | The file's provider is not the platform's, the account is not a platform, a bank format was given for an investment account, or a provider account in the file is held under another platform |
| `child_key_shared` | A child's slug is already taken by another account |
| `check_failed` | The file could not be read as this format, or failed one of its own checks |
| `bad_result` | The reader produced a result that breaks the ledger's contract |

A byte-identical file reports "already imported" and stores nothing. A platform has no reconciliation
state, is left out of `agent.coverage`, and cannot be ended: end each child on its own with `account
end`, which stops it being import due and judges it on data up to that date. `account accept-gap`
refuses these accounts. `account accept-difference` refuses them too, except for a Freetrade child
that has ended (see [Checking the cash](#freetrade-activity-statements)). Any other permanent difference
stays an honest `mismatch`.

Finstore assumes that overlapping exports print identical content for an event or trade note with
the same key. If the content differs, a later import can replace the stored content even if the
file itself is older. Dates printed in the file do not decide which content is current.

A child is **import due** when its newest valuation is more than 70 days old, or it has none, so a
two-month routine does not raise it. The bank statement threshold stays 35 days.

## The `aviva-capture-json` format

`aviva-capture-json` is a capture of an Aviva pension plan: its funds, what they are worth, and the
contributions paid in. A capture session reads it from the provider's pages, and it imports against
an Aviva platform:

```sh
docker exec -i finstore finstore import --account <platform> --format aviva-capture-json < capture.json
```

The file is one JSON object, schema version 1. Every amount, unit and price is a decimal string.
This example has made-up values:

```json
{
  "schema_version": 1,
  "captured_at": "2026-01-31T12:00:00Z",
  "as_of": "2026-01-31",
  "plan_ref": "PLAN00001234",
  "total_value": "1234.50",
  "funds": [{"name": "Example Growth Fund", "units": "1000.0000", "price": "1.2345", "value": "1234.50", "allocation_percent": "100"}],
  "contributions_complete": true,
  "contributions_total": "1000.00",
  "contributions": [{"date": "2026-01-05", "type": "Regular", "payer": "employer", "gross": "1000.00"}],
  "value_history": [{"date": "2026-01-05", "contributions_to_date": "1000.00", "value": "1100.00"}]
}
```

| Field | Meaning |
|---|---|
| `schema_version` | The number `1`. Another version is rejected |
| `captured_at` | When the page was read, as RFC 3339 with its offset or `Z`. Captures are ordered by this, then by the order they were imported |
| `as_of` | The day the figures are for, `YYYY-MM-DD` |
| `plan_ref` | The plan's reference. It becomes the child account's `source_key`, and it must hold at least four letters or digits, because the last four end the slug (`<platform>-pension-<last four>`) |
| `total_value` | The plan's printed total value, in pounds |
| `funds` | One entry for each fund held: `name`, `units`, `price` (in pounds), `value` (in pounds) and `allocation_percent`. May be empty. Two names that differ only in spacing are the same fund, so the file is rejected |
| `contributions_complete` | `true` when `contributions` is the plan's whole contribution history (the Full history view), `false` for a partial view |
| `contributions_total` | The total printed with the contribution list, in pounds |
| `contributions` | One entry for each payment in: `date`, `type` (as printed, for example `Regular`), `payer` (`employer` or `member`) and `gross` (in pounds, above zero). May be empty |
| `value_history` | The provider's past-value table: `date`, `contributions_to_date` and `value` for each row. May be empty |

Every key is required and appears once, at the top level and in each entry. An unknown, missing or
repeated key rejects the file, and so does a key in another letter case. Money has exactly two
decimals and no sign, space or thousands separator. Units, prices and percentages are plain unsigned
decimals with at most ten decimals. A number where a string belongs is rejected.

A file is rejected with exit 2, and nothing is stored from it, when it is not exactly this shape or
fails one of three checks:

- **Value.** For each fund, units times price equals the printed value, within what rounding of the
  printed units and price allows, plus half a penny. A price printed to fewer decimals allows a wider
  gap.
- **Total.** The funds' values add up to `total_value`, to within one penny for each fund.
- **Contributions.** The contributions add up to `contributions_total`, exactly. This holds whether
  or not the list is declared complete: for a partial view, `contributions_total` is the total of that
  view.

The reason is `check_failed`, and the reader never repeats anything from the file in an error. The
bytes stay in `raw`.

An accepted capture creates the plan's child account the first time it is seen, then stores:

- one holding for each fund, as of `as_of`, with units and price kept exactly as printed;
- one valuation of the plan, the printed total, with no cash (a plan holds none);
- one `contribution` event for each contribution. It has no effect on cash, and its flow is its gross
  amount.

`value_history` stays in `raw` and produces no `core` rows. The file is still checked for its shape.
The run's row count is the funds, contributions and value history rows together.

An Aviva contribution has no reference, so its key is the SHA-256 of its date, type, payer and
amount, followed by `#` and its position among identical rows. A key holds no plaintext amount or
payer, but the hash is unkeyed, so anyone holding a key can test a guessed date, type, payer and
amount against it. The same payment in two captures has the same key, wherever it sits in the list,
so captures overlap safely.

Captures are ordered by `captured_at`, then by when they were imported. The latest capture for a date
supplies that date's holdings and valuation. A capture with `contributions_complete` set to `true`
marks a stored contribution as disappeared when the contribution is dated on or before the capture's
`as_of` and the capture does not list it. A later capture that lists it again clears the mark. A
capture with `contributions_complete` set to `false` never marks anything. An older capture imported
late never overrides a newer one: the newest complete capture decides, whatever the order the files
arrive in. A mistaken capture is corrected by a new capture for the same date, and its contributions
replace the mistaken ones only when it is complete.

A capture checks nothing against the plan's annual statements by itself. Contributions are compared
with each statement's paid-in figure when the statement is imported.

## Fidelity CSV files

Two Fidelity exports are read, both imported against a Fidelity platform account:

```sh
docker exec -i finstore finstore import --account <platform> --format fidelity-transactions-csv < transactions.csv
docker exec -i finstore finstore import --account <platform> --format fidelity-summary-csv < summary.csv
```

One file spans every Fidelity account you hold (SIPP, Investment ISA and Cash Management Account), so
each is imported once, never once per account. The first file that names an account creates its child
account.

| Format | Export | Stores |
|---|---|---|
| `fidelity-transactions-csv` | Transaction history, exported as a CSV | One event for each row: buys, sells, transfers, fees, interest, tax, withdrawals, adjustments and the cash legs of each |
| `fidelity-summary-csv` | Account summary, exported as a CSV | Each account's total value and cash, and each holding's units, price, value and book cost |

Both files are UTF-8, normally with a byte order mark, and both are read strictly. A file is
rejected whole, with exit 2 and no rows stored, when it breaks any rule below. The reader reports one
fixed reason in the command's own words (a header, a type, a product, a sign, a reference) and never
repeats anything from the file: no amount, holding name, account number or reference. A reader that
refuses a file Fidelity has changed is corrected and shipped, after which `finstore renormalise`
reads the stored file again.

**Transaction history.** The file is five preamble lines (labelled `Account`, `Timeframe`,
`Transaction type`, `Investment name` and `Valuations`), a blank line, and then this header, which
must match exactly, trailing comma included:

```text
Order date,Completion date,Transaction type,Investments,Product Wrapper,Account Number,Source investment,Amount,Quantity,Price per unit,Reference Number,Status,
```

- Dates are written `02 Jan 2006`. A row with no completion date has no settle date, and its
  effective date is then its order date. Amount is signed decimal pounds with two decimals, from the
  account's point of view: positive for a purchase, a transfer in or money received, negative for a
  sale or money leaving. Quantity is unsigned. Status must be `Completed`.
- The three products are `SIPP - Pension Savings Account`, `Cash Management Account` and
  `Investment ISA`. Any other product rejects the file.
- A row whose Investments column is exactly `Cash` is a cash row. Any other row is a security row, and
  its ticker is the final parenthesised token of the name, as in `EXAMPLE FUND ETF (EXMP)`. A security
  row without one rejects the file. Security rows never count in cash, so a buy of 10 units for 100.00
  with a 7.50 fee is a security row, a `Cash Out For Buy` of 100.00 and a `Dealing Fee` of 7.50, and
  it takes 107.50 out of cash.
- Each row's Reference Number is its key. A blank reference, or one that appears twice in the file,
  rejects the file. A row repeated unchanged across overlapping exports is stored once and gains no
  new version.
- The list of provider types is closed. An unknown type, or a type on the wrong kind of row, rejects
  the file, and so does an amount whose sign contradicts its type (for example a `Buy` of a negative
  amount or a `Dealing Fee` of a positive one). No contribution, dividend or transfer out row has been
  seen in a Fidelity export, so the first such row rejects its file until its mapping is written from
  that example.

How each type is stored. `cash` is the row's effect on cash, and `flow` its value as an external flow
for return; Amount is as printed.

| Provider type | Row | Event type | Units | `cash` | `flow` |
|---|---|---|---|---|---|
| Buy | Security | `buy` | plus | 0 | 0 |
| Sell, Auto-sell For Fees | Security | `sell` | minus | 0 | 0 |
| Transfer In | Security | `transfer_in` | plus | 0 | Amount |
| Cash In For Transfer | Cash | `transfer_in` | none | Amount | Amount |
| Dealing Fee, Service Fee, Stamp Duty Or Financial Transaction Tax | Cash | `fee` | none | Amount | 0 |
| Cash Interest | Cash | `interest` | none | Amount | 0 |
| Tax On Interest | Cash | `tax` | none | 0, because the interest is already net | 0 |
| Withdrawal | Cash | `withdrawal` | none | Amount | Amount |
| Adjustment | Cash | `adjustment` | none | Amount | Amount |
| Transfer To Cash Management Account For Fees, Cash In Ring-fenced For Fees | Cash | `sibling_transfer` | none | Amount | Amount |
| Buy, Sell, Auto-sell For Fees, Cash Out For Buy, Cash Out For Buy From Transfer, Cash In From Sell, Cash In Fees From Auto-sell | Cash | `internal` | none | Amount | 0 |

Only `cash` sums to an account's cash and only `flow` sums to its external flows. A security row's price
is in pounds, as printed.

**Account summary.** The file has preamble lines `Client name`, `Export date` (written `02/01/2006`)
and `Export time` (written `15:04`), and then the line `View all account details`, and then a block
whose header must match exactly:

```text
Type,Holdings,Account number,Product,Account holder,Designation,Provider,Latest price (pence/cents/yen),Export date,Quantity,Value (£),Currency,Cash available,Book cost (£),Gain/loss (£),Gain/loss (%),Annualised return (%),Total return (all time),Total return (%)
```

- Only that block is read, apart from the export date and time, which give the capture instant in
  `FINSTORE_TIMEZONE`. A time that happens twice (the clocks going back) takes the later instant, and
  a time that never happens is rejected. The export date is the date of the valuation and of each
  holding. The client name and the account holder are never stored outside `raw`.
- A row of Type `Account` gives an account's total value and cash available. A row of Type `Asset`
  gives one of its holdings, and its Holdings column carries the ticker in the same form as the
  transaction history. The latest price is in pence for a sterling holding, and is stored as such. A
  holding quoted in another currency rejects the file until it has a mapping. Value, book cost and
  gain are in pounds. Any other Type rejects the file.
- The summary drops trailing zeros from amounts, so `12`, `12.5` and `12.50` are all read, and more
  than two decimal places is not. An `Asset` row may end with one extra empty field. An account with
  nothing in it prints a zero value and a blank cash field, and blank cash on any other account rejects
  the file.
- **Value check.** For every sterling holding, units times price must equal the printed value to within
  what the rounding of the printed units and price allows, plus half a penny. A holding printed to few
  decimal places is allowed a correspondingly wider difference.
- **Total check.** For each account, its holdings plus its cash must equal its printed total, to within
  one penny for each holding. An account with no holdings must match exactly.
- A file that fails either check is rejected whole.

**Checking the history against the summary.** After every import the ledger recomputes the units of each
holding and the cash of each account from every stored event, and compares them with the newest
summary that can be checked. A summary on date `D` is checked when a transaction history was imported
after the summary's printed export time, no row is dated or settled on `D`, and no trade is still
unsettled on `D`. Otherwise it is `not_checked`. A transaction export states no date of its own, so a
stale export imported late can omit newer rows and raise a `mismatch`; importing a fresh export
clears it. Import a history that was exported after the summary was, in either order, and the account reaches
`reconciled` with the replayed units and cash equal to the summary's.

## Freetrade activity statements

Freetrade's activity statement is one CSV file for one account, exported from the app. It imports
against a Freetrade platform, created with `--currency GBP` because the file's cash is in pounds:

```sh
docker exec finstore finstore account add --slug <platform> --type platform --provider freetrade   --currency GBP --name "<name>" --expects-imports
docker exec -i finstore finstore import --account <platform> --format freetrade-activity-csv < activity.csv
```

The file names no account number. Its `Account Type` column names the product, and the product is the
child account's key: `Self-Invested Personal Pension (SIPP)` becomes the child `<platform>-sipp`, of
type `pension`, with `source_key` `sipp`. Freetrade gives a person one SIPP, so it stays under the first
platform that imports it: the same file against a second Freetrade platform is refused as
`account_mismatch`. Any other account type (an ISA or a general account) rejects the file until a real
export of one has been seen and its mapping written.

The header must match exactly:

```text
Value Date,Type,Details,Currency,Direction,Value,Account Type
```

- The file is UTF-8, with or without a byte order mark, with LF or CRLF line ends, with or without a
  line end after the last row. Rows are newest first, and a row dated after the row above it rejects
  the file. A file with the header and no rows is valid and stores nothing.
- `Value Date` is `DD/MM/YYYY`. `Value` is a signed decimal in `Currency` with at most two decimal
  places; Freetrade drops trailing zeros, so `0.8` and `5` are read. `Direction` is `CASH_IN` for a positive
  value and `CASH_OUT` for a negative one. A zero value, or a direction that contradicts the sign or the
  type, rejects the file.
- `Details` is read by type, in exactly these shapes (made-up values). Where it repeats the amount,
  the amount and its currency must equal `Value` and `Currency`.

| Type | Details |
|---|---|
| `BUY`, `SELL` | `12.5 Example Corp (US0000000001) @ USD 10.00000 (@ 1 GBP = 1.25000 USD) on 01-Jan-2030 14:30:00 (Requested 100 GBP)`: units (at most eight decimals), the instrument, the price and its currency, a rate when the price is not in pounds (`(@ 1 GBP = r CCY)` or `(@ 1 CCY = r GBP)`), the execution time and an optional requested amount. A name can hold parentheses of its own, as in `Example Holding AG (ADR) (US0000000002)`, so the ISIN is the last parenthesised 12-character token before `@` |
| `FX_FEE` | `0.70 GBP fx fee taken for 12.5 Example Corp (US0000000001) on 01-Jan-2030 14:30:00` |
| `STAMP_DUTY` | `0.35 GBP stamp duty paid` |
| `INTEREST` | `Interest income of 0.37 GBP` |
| `INVESTMENT_INCOME` | `Investment income of 3.14 GBP` |
| `SECURITIES_LENDING_INCOME` | `Securities lending income of 0.17 GBP for 2030-01` |
| `CORPORATE_ACTION` | `Corporate action of 12.34 GBP from Example plc (GB0000000004)`, or the same without `from ...` |
| `CASH_TRANSFER` | `250.00 GBP cash transfer`, in either direction |

How each type is stored. `cash` is the row's effect on cash and `flow` its value as an external flow
for return; `gross_minor` is Value as printed, so a buy's is negative. Only a cash transfer is an
external flow: income, interest, fees and corporate action cash are not.

| Type | Event type | Units | Order date, settle date | `cash` | `flow` |
|---|---|---|---|---|---|
| BUY | `buy` | plus | execution date, Value Date | Value, or for a row in euros its sterling cost (below) | 0 |
| SELL | `sell` | minus | execution date, Value Date | Value | 0 |
| FX_FEE, STAMP_DUTY | `fee` | none | Value Date, none | Value | 0 |
| INTEREST | `interest` | none | Value Date, none | Value | 0 |
| INVESTMENT_INCOME, SECURITIES_LENDING_INCOME | `income` | none | Value Date, none | Value | 0 |
| CORPORATE_ACTION | `corporate_action` | none | Value Date, none | Value | 0 |
| CASH_TRANSFER, CASH_IN | `transfer_in` | none | Value Date, none | Value | Value |
| CASH_TRANSFER, CASH_OUT | `transfer_out` | none | Value Date, none | Value | Value |

- **Trades.** A buy or sale is keyed to its instrument by ISIN, and its `instrument_name` is the name
  and ISIN as printed. The date of its execution time is its order date, and must not be after the Value
  Date, which is its settle date. A fee or corporate action that names an instrument keeps it in
  `instrument_name` and has no units.
- **Prices.** A price is stored, in pounds, only when it is printed in pounds and units times price
  agrees with Value to within half the price's last printed place for each unit, plus half a penny.
  Otherwise `price` is empty and the printed price stays in the row's stored content: the export
  prints some prices in pence under `GBP`, and prints some rates the wrong way round, so neither can
  be stored as a price unchecked. The rate on a sterling row is kept in the content only.
- **Rows in euros.** Only a BUY may be printed in another currency, and only in `EUR`, with its price in
  euros and the rate printed as `(@ 1 GBP = r EUR)`. The event keeps the printed amount and currency
  (`gross_minor` and `currency` are euros), and its `cash_minor` is the sterling cost: the amount divided
  by r, rounded to the penny, half away from zero (made up: 100.00 EUR at 1.17 is 85.47; 0.25 EUR at
  2 is 0.13). `cash_minor` and `flow_minor` are always in the account's currency. Freetrade states no
  sterling figure for these rows, so their cash is derived, not reported. Any other type in another
  currency, a missing rate, or the rate printed the other way round rejects the file.
- **Keys.** A row has no reference, so its key is the SHA-256 of its seven fields as printed, followed by
  `#` and its position among the identical rows of the file. Byte-identical rows (two income payments
  of one amount on one day) are separate events, and the same row has the same key in every export,
  so a repeated or overlapping export stores nothing new. A key holds no plaintext, but the hash is
  unkeyed, so anyone holding a key can test a guessed row against it.

A file that breaks any rule is rejected whole as `check_failed`, with exit 2 and nothing stored but its
bytes in `raw`. The reader's reason is one of a fixed list (`header`, `row shape`,
`unknown account type`, `unknown type`, `date`, `order`, `direction`, `amount`,
`contradictory sign`, `currency`, `details`, `details amount`, `fx rate`, `not UTF-8`) and never
repeats anything from the file.

**What the export cannot show.** It records cash only. Unit-only events (splits, ISIN changes,
corporate actions that change units, and an in-specie transfer of holdings out) are not in it, so the
units replayed from it do not reach zero for a closed account. Units are therefore never checked for a
Freetrade child, `core.holding_check` and `agent.holdings` hold nothing for it, and it has no valuation, so
`agent.investment_returns` reports `statement_missing`.

**Checking the cash** (`closing_cash`). The export states no balance, so a Freetrade child is
`not_checked` until it is ended. Ending it with `account end --last-date <day it closed>` states that the
closed account holds no cash: the `cash_minor` of its events with an effective date on or before that day
must sum to zero. Then it is `reconciled` through that day; otherwise it is a `mismatch`, and
`last_diff_minor` is 0 minus the replayed cash. End a Freetrade child only once the account has closed:
ending one that still holds cash makes it a mismatch by that cash. An export whose sterling rows come to
nothing on their own ends below zero by the derived sterling cost of its euro buys, and is a `mismatch` by
that amount: the export lacks the sterling rows that paid for them.

**Accepting the difference.** Once the account has ended, the owner can accept a difference that will
never clear:

```sh
docker exec finstore finstore account accept-difference --slug <platform>-sipp --reason "<why>"
```

It accepts the difference the account has now, and the account is then `reconciled` through its end date.
`last_diff_minor` still shows the difference. A different difference later is a `mismatch` again, for
example after another import or a change of end date. The command refuses an account that has not ended.

## Pension statements and trade confirmations

Three PDF formats are read, each imported against its provider's platform account:

```sh
docker exec -i finstore finstore import --account <platform> --format aviva-annual-pdf < statement.pdf
docker exec -i finstore finstore import --account <platform> --format fidelity-annual-pdf < statement.pdf
docker exec -i finstore finstore import --account <platform> --format fidelity-trade-note-pdf < note.pdf
```

| Format | Document | Stores |
|---|---|---|
| `aviva-annual-pdf` | Aviva annual pension statement | One statement, and one `transfer_out` event for each dated payment out |
| `fidelity-annual-pdf` | Fidelity annual pension benefit statement | One statement for the SIPP it names |
| `fidelity-trade-note-pdf` | Fidelity confirmation of changes to your investments | One trade note for each trade |

Each file is read strictly and rejected whole, with exit 2 and no rows stored, when a required label
is missing, a row cannot be classified or its figures do not add up. The reason is one fixed
category and never repeats anything from the file. A reader that refuses a file the provider has
changed is corrected and shipped, after which `finstore renormalise` reads the stored file again.
The name, postal address and employer printed on a document are never read into any table or view.
They stay only in the file's bytes in `raw`.

**Aviva annual statement.** The period, plan number, summary figures, payments and charges are read
from their printed labels.

- The figures must satisfy opening + paid in + growth - paid out - charges = closing. Growth is
  before charges.
- The employer payments must sum to paid in, the payments out to paid out, and each table to its own
  `Total` row. A summary line that repeats a figure must agree with it.
- The issue date is the date in the line `To work these values out on D MMMM YYYY we've assumed:`. A
  file without that line is rejected.
- A payment out has no reference, so its key is a hash of its date, type and amount and its position
  among identical rows. The same payment in a reissued statement is therefore the same event.

**Fidelity annual statement.** The account is the reference printed under `You'll need this
reference if you call:`, and the reference in every page footer must match it.

- The period's end is printed and its start is not: it is taken as the day after the same calendar
  date one year earlier. The issue date is the letter date on the first page.
- The figures must satisfy opening + money in - money out + performance = closing, using the signed
  performance from `What happened during the year`, which is already after charges. Money out is 0
  when no such row is printed, and an unrecognised row in that block rejects the file.
- The charges page has its own end date and covers all your pension accounts, so the statement's
  charges figure stays empty. The printed items are kept in its `charges` JSON with their
  `period_end` and `scope`, and must add up to their printed totals.

**Fidelity trade confirmation.** A note holds an `Investments sold` section, an `Investments bought`
section or both, each with one or more trades. Each trade's gross, fee, tax and net must agree: gross
minus fee and tax on a sale, or plus them on a purchase, equals net. Each section's total must equal
the sum of its trades.

- The fee is the trade's printed total charges, which includes any stamp duty. Tax is 0 unless a row
  labelled as tax follows that total. A row that cannot be classified rejects the file.
- The venue is stored as printed, `<name> (<MIC>)`. The execution time is read as wall-clock time in
  `FINSTORE_TIMEZONE`: an ambiguous time takes the later instant, and a time that does not exist
  rejects the file.
- A note never creates an account. It is stored against the platform and the printed account number,
  and joins its event, by the transaction reference, once the account and event are imported. It
  makes no difference which is imported first.

**Reissued statements.** A provider can issue a statement again for a period it already covered.
Both files are kept. For each account, statements are taken newest issue date first, and one is a
winner when its period overlaps no winner already kept, in whichever order they were imported. A
transfer out that only a losing statement contains is marked as disappeared.
