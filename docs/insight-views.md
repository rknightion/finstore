---
description: "The agent views that classify spending, income and recurring payments, the flow classes, and the commands that correct payees and transactions."
kind: reference
reader: user
---

# Insight views and corrections

This page covers the views that classify the ledger, the flow classes and how to correct a classification you disagree with.

Eleven views classify the ledger so a reader can ask what was spent, on whom, and what recurs. They
read `agent.transactions` and the operator's rules; they hold no data of their own. Amounts are
pence, and every view carries a comment with its exact rules. The MCP tools `spending_summary`,
`payees`, `cash_flow`, `recurring_payments` and `finance_profile` read them (see
[The tools](mcp-tools.md)).

| View | One row per | Rules |
|---|---|---|
| `agent.account_scopes` | Account | The scope is the operator's setting, else a pot's parent scope, else `joint` or `business` from the account type, else `personal`. `scope_source` says which (`setting`, `parent`, `type`, `default`) |
| `agent.payee_keys` | Payee key | How keys (`mg:` merchant group, `mu:` Monzo user; an id starting `anonuser_` is not one, so that row takes its `n:` key from the counterparty name, `n:` normalised name, `x:` scheme) resolve to a payee. Two `mg:` keys that share a most frequent merchant name merge by themselves; the other kinds never do. An operator merge or separation overrides. `merge_loop` flags a merge that cannot apply |
| `agent.cash_flows` | Transaction that is not declined | The ledger row with its payee, its account scope and one flow class (below). Pending rows are included, so a reader decides about them. Everything else reads this view |
| `agent.payees` | Payee and currency | Settled totals (lifetime and last 12 months), the key list, name variants, effective class and category, and the count of recurring series |
| `agent.payee_years` | Payee, currency and calendar year | Money out and in, and the count, over every class |
| `agent.payee_rule_status` | Operator rule row | Whether the rule still matches, and when it last did. `problem` is `no_match` (it names nothing that exists, an orphaned rule) or `merge_loop` |
| `agent.recurring_payments` | Recurring series | Declared series (direct debit, standing order, provider subscription) and inferred ones, with cadence, typical amount, annual cost, next expected date, `status`, price changes and `confidence`. See the view comment for the grouping rules |
| `agent.upcoming_payments` | Payment expected in the next 45 days | Standing orders on their own dates, then recurring series at the dates their cadence gives |
| `agent.monthly_flows` | Month, scope, currency and status | Income, salary, refunds, borrowing, spending, debt repayment and the other classes, as signed class sums (opposite-sign `txn_class` overrides net against their directional class). Settled and pending rows are kept apart (filter `status = 'settled'` for settled figures). `savings_rate` is derived from them |
| `agent.category_months` | Month, scope, currency and category | Settled spending only, by the effective category (the payee's setting, else the transaction's own) |
| `agent.anomalies` | Flag on a settled transaction | `unusual_amount`, `possible_duplicate`, `new_large_payee` and `foreign_fee`, with the figure compared against where there is one |

## Flow classes

A flow class says what a transaction is for. The first rule that applies wins; the full order is in
the comment of `agent.cash_flows`.

| `flow_class` | Meaning | Counted in spending |
|---|---|---|
| `spending` | Money out to a payee | Yes |
| `income` | Money in that is not a refund | No (it is the income side) |
| `refund` | A card credit, or money in the operator classed as a refund | No (it offsets spending) |
| `debt_repayment` | An instalment loan payment, or money out to a payee the operator classed so | No |
| `borrowing` | Money in from a lender: a loan drawdown. A payee the operator classed `debt_repayment` gets it on its money in, and the operator can set `borrowing` on a payee directly | No (and not income) |
| `investment` | Money to an investment payee, as the operator classed it | No |
| `own_external` | Money to the account holder's own account at a bank finstore does not hold. Set by the operator (`payee class`) or by Monzo's send-to-self flag | No |
| `scope_transfer` | A move between held accounts of different scopes | No |
| `internal` | A pot transfer, a Flex move, or a move between held accounts of the same scope | No |

## Borrowing

A loan pays out when it starts, which is money in but not income. Classing the lender
`debt_repayment` (`finstore payee class --key K --class debt_repayment`) is enough: its money out
is `debt_repayment` and its money in is `borrowing`, both with reason `rule`. `--class borrowing`
sets only the money in of a payee and leaves its money out to the later rules, for a payee whose
payments to you are borrowing but whose payments from you are not a loan. Either way
`agent.monthly_flows` (and so `cash_flow` and `finance_profile`) report the money as
`borrowing_minor`, apart from `income_minor`, and `savings_rate` ignores it. A lender's cashback or
refund is borrowing too, as a payee setting cannot tell the rows apart. `borrowing` takes no
`--employer`.

## Corrections

The rules are guesses, and a few transfers cannot be recognised from the data. The
operator corrects them with `finstore payee merge`, `separate`, `rename`, `class`, `category` and
`recurring`, `finstore category name`, `finstore account scope` and `finstore txn class`. Each is a
kept operator entry (`payee_rule`, `category_name`, `account_scope` or `txn_class`) in `raw`: append-only, never edited, and a later
entry on the same thing wins. They apply to the whole history at once, not from the day they were
entered, because the views read the rules at query time. They survive `renormalise`, which
replays the entries from `raw`. `finstore payee clear` removes a rule by writing a clearing entry.
After a correction, `finstore payee show --key K` prints the payee's state, and
`agent.payee_rule_status` lists every rule with whether it still matches: a rule with `problem` `no_match`
is orphaned, for example because its key's transactions were merged under another name, and can be
cleared. Run the commands while the service runs: they take the writer lock in turn.

## One transaction, not a payee

A payee mixing kinds of money under one name (a company you own
that pays salary and takes loan repayments) cannot be classed as a whole. `finstore txn class --id U
--class own_external` (or `--class income --employer` for the salary) changes that one transaction
only, with `flow_reason` `txn_rule`; `finstore txn clear --id U` puts it back. The override beats the
payee's class setting but never a pot, Flex, held-account or same-scope pairing classification.
`agent.monthly_flows` and `agent.payees` (`employer`) reflect it.

## What spending_summary counts

The MCP tool `spending_summary` reads `agent.cash_flows`. It counts the class `spending` for money out, and `income` and `refund` for money in. Pot transfers, moves between held accounts, investments, debt repayments and borrowing are left out, and so is a payee the operator classed `own_external`. Pending transactions are not counted unless `include_pending` is true. `flow_classes` chooses the classes by hand, and `exclude_pot_transfers` is ignored when `flow_classes` is given. See [The MCP tools](mcp-tools.md).
