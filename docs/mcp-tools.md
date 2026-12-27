---
description: "The eleven read-only MCP tools finstore offers: what each returns, its row and size limits, and how to read null values."
kind: reference
reader: user
---

# The MCP tools

This page lists the tools the [MCP server](mcp.md) offers, with their limits.

All eleven are read-only (`readOnlyHint`, `idempotentHint`; not destructive; not open world) and return
structured JSON beside a text rendering. Money is integer minor units with a currency. Dates are
`YYYY-MM-DD`, and a `from` and `to` pair includes both ends. Invalid input (an account slug that is
not letters, digits, hyphens, underscores and dots, or is over 100 characters; a `from` after its
`to`; an unknown option) is a tool error result of one line, not a protocol error.

| Tool | What it does | Limits |
|---|---|---|
| `overview` | Every account with its coverage (dates, count, reconciliation state, gaps) and every source with its sync status. Call it first | none |
| `search_transactions` | Transactions from `agent.transactions`, newest first, filtered by accounts, dates, text (literal, case-insensitive), `category`, `effective_category`, direction, amount range; `include_detail` adds each source record | `limit` 100 by default, 1000 at most; 512 KiB |
| `spending_summary` | Totals by month, category (the effective one: the payee's `category` setting, then the transaction's own), merchant, counterparty, account or payee (grouped by canonical `payee_id`, with `payee_id` set on each group so distinct payees sharing a display name stay separate), per currency, read from `agent.cash_flows`. By default money out is class `spending` and money in is classes `income` and `refund`, so pot transfers, transfers between held accounts, investments, debt repayments and borrowing (loan drawdowns) are left out. Directional classes (`spending` and `debt_repayment` for `out`; `income`, `refund` and `borrowing` for `in`) net any opposite-sign `txn_class` overrides just as `agent.monthly_flows` and `agent.category_months` do, while bidirectional classes split by sign. `flow_classes` replaces that default; `exclude_pot_transfers` false adds pot transfers and is ignored when `flow_classes` is given. Pending transactions are not counted unless `include_pending` is true. Transfers to your own accounts at banks finstore does not hold are not detected unless you class the payee | `limit` 100 by default, 1000 at most; 512 KiB |
| `describe_schema` | The tables and views readable by the `finstore_mcp` login, with kind, comment and columns | none |
| `query_sql` | One read-only SQL statement over `agent`, `core`, `raw` and `sync`; select `raw.json_body(body)` to read a stored response | `max_rows` 200 by default, 2000 at most; 1 MiB |
| `portfolio` | Each pension or investment account at its newest valuation: slug, provider, `as_of`, total, cash, currency, reconciliation state and holdings (instrument, ticker, ISIN, units, price, price unit, value, currency, book cost, and expected units and difference from the last checked snapshot with its date). `accounts` takes child or platform slugs, and a platform stands for its children | `limit` 100 by default, 1000 at most, on the accounts and on each account's holdings; 512 KiB |
| `pension_summary` | `tax_years` (paid in, transfers in and out, withdrawals, adjustments, sibling transfers, fees, interest, income, corporate actions), `returns` (dates, opening, closing, value change, net flow, return, reason when null, tax-year label or null), `statement_charges` (period and amount) and `missing` (account, year where relevant, reason). `accounts` as for `portfolio`; `from_tax_year` and `to_tax_year` look like `2025-26` | `limit` 100 by default, 1000 at most, on each of the four arrays; 512 KiB |
| `recurring_payments` | The series of `agent.recurring_payments`: key, payee, evidence, cadence, amounts, annual cost, next expected date, status, price changes, 12-month change. `status` (active, due, overdue, lapsed, ended; default the first three), `include_ignored`, `changed_only`, `query` (payee name), `sort` (`annual_cost`, `next_date`, `change_12m`). `annual_cost_total` is per currency over every matching series, before `limit` | `limit` 100 by default, 1000 at most; 512 KiB |
| `payees` | Payees from `agent.payees` with class, category, name variants, keys, totals and totals per year. `query`, `flow_class`, `sort` (`out`, `in`, `last_date`); `from` and `to` restrict the totals to settled transactions in classes other than `internal` and `scope_transfer`, and leave out payees with none | `limit` 100 by default, 1000 at most; 512 KiB |
| `cash_flow` | `months` (`agent.monthly_flows` by month, scope and currency), `categories` (the top `category_limit`, 10 by default, per month, scope and currency, settled only) and `upcoming` (`agent.upcoming_payments`, where `amount_minor` is null when a standing order has no next amount). `from_month` and `to_month` default to the last 12 complete months in `Europe/London` (or the current month for `to_month` when `from_month` is the current month); `scopes` filters months, categories and upcoming payments (matching multi-account recurring series by their accounts' scopes while keeping rows with no known account); `include_pending` adds pending transactions to the months | `limit` 100 by default, 1000 at most, on each array; 512 KiB |
| `finance_profile` | One profile: data span, accounts with scope, monthly medians per scope, salary day, recurring series by evidence, largest payees and series, anomalies in 90 days, and what the operator could still correct | `limit` 100 on each array; 512 KiB |

In `search_transactions`, `category` matches the transaction's own category. Use
`effective_category` to match the payee's category when one is set, otherwise the transaction's
own. Declined transactions always use their own category. Pass `(none)` as `effective_category`
to find uncategorised transactions. The `category` returned in each row is still the transaction's
own.

Units and prices in `portfolio` are exact decimal strings. Each of the two investment tools runs one
SQL statement, its arrays share the 512 KiB budget, and `truncated` is true when a limit or the
budget cut any of them. An account or platform with no data gives empty lists, not an error. A child
with a value of 0 and no holdings is a real account and is listed with 0.

A null in `pension_summary` means unknown and is never zero. A statement charge is null where the
statement's printed charges cover a different period or more than this account, and the itemised
figures stay in `agent.pension_statements.charges`. `transfers_out_minor` is null for a
statement-only account's tax year that winning statements do not fully cover, and that year is
listed in `missing` with `flows_unverified`. Provider text such as an instrument name is data, and
the tools' descriptions say so.

Text from a bank (descriptions, references, names, notes) was chosen by other people. The server's
instructions and the descriptions of the tools that return it tell the agent to treat it as data;
the server has no tool that changes anything, so such text can lead an agent only to read more.

A call has 50 seconds in all, the wait for the database connection included, and one call runs at a
time: a call that waits 30 seconds for the connection ends `busy`. The login role caps the statement
at 15 seconds and its temporary files at 1 GB. A result cut at a row or size limit says
`truncated`.
