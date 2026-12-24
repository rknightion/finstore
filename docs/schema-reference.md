---
description: "Reference for the agent views you query with SQL and the raw tables they link to, with columns, types, comments and diagrams."
kind: reference
reader: user
---

# Schema reference

This page lists the database objects you read with SQL. Each one has its own page with its columns, its comment, its definition and a diagram. The pages are generated from the migrations.

Every view in `agent` carries a comment that states its rules: units, what is not additive with the ledger, and how ended accounts are treated. Read it before you rely on a number. Give a reader the `finstore_agent` role to read these views: see [Querying the data](querying.md#database-roles).

## Agent views

Start with [`agent.coverage`](schema/agent.coverage.md): one row per account with its reconciliation state and gaps.

| View | What it holds |
|---|---|
| [`agent.account_scopes`](schema/agent.account_scopes.md) | The scope of each account (personal, joint or business) and which rule set it |
| [`agent.accounts`](schema/agent.accounts.md) | Every account and pot with its source, type, feed, currency, bank reference and end date |
| [`agent.anomalies`](schema/agent.anomalies.md) | Flags on settled transactions: unusual amount, possible duplicate, new large payee, foreign fee |
| [`agent.balances`](schema/agent.balances.md) | Balance readings per account, in minor units |
| [`agent.cash_flows`](schema/agent.cash_flows.md) | Every transaction that is not declined, with its payee and flow class |
| [`agent.category_months`](schema/agent.category_months.md) | Settled spending by month, scope, currency and category |
| [`agent.coverage`](schema/agent.coverage.md) | Dates held, reconciliation state and gaps for each account. Read this first |
| [`agent.direct_debits`](schema/agent.direct_debits.md) | One row per direct debit mandate, as the bank last listed it |
| [`agent.holdings`](schema/agent.holdings.md) | Instruments held in each investment account at its newest capture |
| [`agent.identity`](schema/agent.identity.md) | The account holder identity from TrueLayer. Personal data |
| [`agent.investment_events`](schema/agent.investment_events.md) | Current provider ledger rows of investment accounts |
| [`agent.investment_returns`](schema/agent.investment_returns.md) | Return for each investment account and measured interval |
| [`agent.monthly_flows`](schema/agent.monthly_flows.md) | Income, spending, refunds, borrowing and the other classes by month, scope and currency |
| [`agent.payee_keys`](schema/agent.payee_keys.md) | How payee keys resolve to canonical payees |
| [`agent.payee_rule_status`](schema/agent.payee_rule_status.md) | Each operator rule with its match count and any problem |
| [`agent.payee_years`](schema/agent.payee_years.md) | Money out and in per payee, currency and calendar year |
| [`agent.payees`](schema/agent.payees.md) | One row per canonical payee and currency, with totals and class |
| [`agent.pending_transactions`](schema/agent.pending_transactions.md) | TrueLayer pending transactions. Not additive with the ledger |
| [`agent.pension_statements`](schema/agent.pension_statements.md) | Winning annual pension statements, figures as printed |
| [`agent.pot_reconciliation`](schema/agent.pot_reconciliation.md) | Each pot balance compared with its transfers |
| [`agent.pot_transactions`](schema/agent.pot_transactions.md) | Monzo transfers into and out of pots |
| [`agent.recurring_payments`](schema/agent.recurring_payments.md) | Declared and inferred recurring series with cadence, amount and status |
| [`agent.standing_orders`](schema/agent.standing_orders.md) | One row per standing order, as the bank last listed it |
| [`agent.sync_status`](schema/agent.sync_status.md) | Consent state and end reason, last sync, last run outcome and error category, and last import for each source |
| [`agent.transaction_history`](schema/agent.transaction_history.md) | Every stored version of each transaction |
| [`agent.transactions`](schema/agent.transactions.md) | The live transactions, latest version of each |
| [`agent.upcoming_payments`](schema/agent.upcoming_payments.md) | Payments expected in the next 45 days |
| [`agent.valuations`](schema/agent.valuations.md) | Valuation of each investment account by date |

The classification views are explained on [Insight views and corrections](insight-views.md), and the investment views on [Querying the data](querying.md#investment-views).

## Raw tables

Four tables of `raw` are linked from the views above. `finstore_mcp` can read them. `finstore_agent` cannot.

| Table | What it holds |
|---|---|
| [`raw.api_response`](schema/raw.api_response.md) | Every response a bank returned, byte for byte |
| [`raw.fetch`](schema/raw.fetch.md) | One fetch of a bank endpoint |
| [`raw.fetch_complete`](schema/raw.fetch_complete.md) | Which periods a completed fetch covers |
| [`raw.import_file`](schema/raw.import_file.md) | Every imported statement or investment file |

The pages for the `core`, `sync` and `secret` tables and the remaining `raw` tables are in [`docs/schema/`](https://github.com/rknightion/finstore/tree/main/docs/schema) in the repository.
