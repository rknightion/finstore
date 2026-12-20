---
description: "finstore is a self-hosted Go and PostgreSQL datastore for your own UK bank, pension and investment data, queried by SQL and AI agents over MCP."
---

# finstore

finstore is a self-hosted Go and PostgreSQL datastore for your own UK bank, credit card, pension and investment data. It is built to be queried by SQL tools and AI agents over the Model Context Protocol (MCP), not used as a budgeting UI. It stores every bank response and statement file byte for byte, keeps every version of a transaction, and reconciles the stored ledger against bank-reported balances.

Status: early. It runs one person's deployment; expect rough edges and breaking changes.

## How it works

```mermaid
flowchart LR
  subgraph Sources["Data sources (read-only)"]
    Monzo["Monzo Developer API"]
    TrueLayer["TrueLayer Open Banking"]
    Files["Statement and investment files"]
  end

  subgraph Service["finstore (Go)"]
    Ingest["Allow-listed HTTP client and file importers"]
    Ledger["Normaliser and balance reconciler"]
    MCP["Stateless HTTP MCP server (/mcp)"]
  end

  subgraph Postgres["PostgreSQL"]
    Raw["raw: append-only payloads and files"]
    Core["core: versioned ledger and holdings"]
    Agent["agent: read-only SQL and insight views"]
    Secret["secret: OAuth tokens (isolated)"]
  end

  subgraph Readers["Private readers"]
    SQL["SQL clients (finstore_agent)"]
    AI["AI agents via Tailscale (/mcp, finstore_mcp)"]
  end

  Monzo --> Ingest
  TrueLayer --> Ingest
  Files --> Ingest
  Ingest --> Raw
  Ingest -.-> Secret
  Raw --> Ledger
  Ledger --> Core
  Core --> Agent
  Agent --> SQL
  Agent --> MCP
  MCP --> AI
```

Every source payload lands untouched in `raw`. `core` is rebuilt deterministically from `raw` (`finstore renormalise`), and `agent` exposes read-only views for analysis. See [How the data is stored](data-model.md).

## What it holds

| Source | Coverage |
|---|---|
| **Monzo** | Full-history download on approval through the Monzo Developer API (within Monzo's short post-approval window), then hourly and nightly syncs, accounts and pots. See [Connecting Monzo](connecting-monzo.md) |
| **TrueLayer** (optional) | UK Open Banking Data API for Lloyds current, joint and credit card accounts (transactions, pending transactions, balances, standing orders and direct debits), plus standing orders and direct debits for Monzo accounts. See [Connecting through TrueLayer](connecting-truelayer.md) |
| **Bank statements** | Statement files for accounts no API reaches: Halifax mobile app PDF statements (checked against printed totals and running balances) and `manual-csv`. See [Importing statements](importing-statements.md) |
| **Pensions and investments** | Platform and child accounts for Fidelity CSVs, Aviva pension captures (`aviva-capture-json`), Freetrade activity statements, pension PDF statements and trade confirmations, with holdings, valuations, tax-year flows and return intervals. See [Importing pension and investment files](investment-accounts.md) |

## What it is not

- **No budgeting UI.** Beyond a minimal status page showing sync states, dates and counts, there is no web app.
- **Strictly read-only toward banks.** finstore never writes to a bank or provider. Its HTTP client only permits allow-listed read endpoints and token calls. See [Security and privacy](security-and-privacy.md).
- **Single-person personal use.** It stores one person's data.
- **No bank data in telemetry.** OpenTelemetry traces, metrics and allow-listed structured logs record sync outcomes, coverage and MCP call counts without bank payloads or personal data. See [Telemetry](telemetry.md).

## Where to start

| To do this | Read |
|---|---|
| Install and start the service | [Getting started](getting-started.md) |
| Read the data with SQL | [Querying the data](querying.md) and the [schema reference](schema-reference.md) |
| Give an AI agent read access | [MCP server](mcp.md) and [The MCP tools](mcp-tools.md) |
| Look up a setting or command | [Configuration](configuration.md) and [Commands](commands.md) |
| Back up, restore or update | [Backups and restore](backups.md) and [Updating](updating.md) |
| Fix a problem | [Troubleshooting](troubleshooting.md) |

The source, issues and the container image are on [GitHub](https://github.com/rknightion/finstore). The code is licensed under Apache-2.0.
