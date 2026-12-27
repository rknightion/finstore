# finstore - self-hosted personal finance datastore and MCP server

[![CI](https://github.com/rknightion/finstore/actions/workflows/ci.yml/badge.svg)](https://github.com/rknightion/finstore/actions/workflows/ci.yml)
[![OpenSSF Scorecard](https://api.scorecard.dev/projects/github.com/rknightion/finstore/badge)](https://scorecard.dev/viewer/?uri=github.com/rknightion/finstore)
[![Container image](https://img.shields.io/badge/ghcr.io-rknightion%2Ffinstore-003f40)](https://github.com/rknightion/finstore/pkgs/container/finstore)
[![Licence: Apache-2.0](https://img.shields.io/badge/licence-Apache--2.0-003f40)](LICENSE)

A self-hosted Go and PostgreSQL datastore for your own UK bank, credit card, pension and investment
data, built to be queried by SQL tools and AI agents over the Model Context Protocol (MCP) rather
than used as a budgeting UI. It stores every bank response and statement file byte for byte, keeps
every version of a transaction, and reconciles the stored ledger against bank-reported balances.

Status: early. It runs one person's deployment; expect rough edges and breaking changes.

Documentation: <https://m7kni.io/finstore/>.

## Architecture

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

Every source payload lands untouched in `raw`. `core` is rebuilt deterministically from `raw`
(`finstore renormalise`), and `agent` exposes read-only views for analysis.

## What it holds

| Source | Coverage |
|---|---|
| **Monzo** | Full-history download on approval through the Monzo Developer API (within Monzo's short post-approval window), then hourly and nightly syncs, accounts and pots |
| **TrueLayer** (optional) | UK Open Banking Data API for Lloyds current, joint and credit card accounts (transactions, pending transactions, balances, standing orders and direct debits), plus standing orders and direct debits for Monzo accounts |
| **Bank statements** | Statement files for accounts no API reaches: Halifax mobile app PDF statements (checked against printed totals and running balances) and `manual-csv` |
| **Pensions and investments** | Platform and child accounts for Fidelity CSVs, Aviva pension captures (`aviva-capture-json`), Freetrade activity statements, pension PDF statements and trade confirmations, with holdings, valuations, tax-year flows and return intervals |

Non-goals and boundaries:

- **No budgeting UI.** Beyond a minimal status page showing sync states, dates and counts, there is
  no web app.
- **Strictly read-only toward banks.** `finstore` never writes to a bank or provider. Its HTTP
  client only permits allow-listed read endpoints and token calls.
- **Single-person personal use.** Monzo's Developer API is offered for personal accounts only.
- **No bank data in telemetry.** OpenTelemetry traces, metrics and allow-listed structured logs
  record sync outcomes, coverage and MCP call counts without bank payloads or PII.

## Quick start

Follow [Getting started](https://m7kni.io/finstore/getting-started/) to copy the Compose example
from [deploy/](deploy/), prepare its environment files, initialise PostgreSQL and connect your
first bank. The example puts the service behind Tailscale. Keep the service on a private
network with a [front door that authenticates requests](https://m7kni.io/finstore/front-door/).

For accounts without an API connection, use the [statement import guide](https://m7kni.io/finstore/importing-statements/)
or the [pension and investment import guide](https://m7kni.io/finstore/investment-accounts/).

## Querying the data

Queries go through the `agent` schema: read-only views over accounts, transactions, every version of
each transaction, balances, cash flows, recurring payments, payees, anomalies, investment holdings,
pension returns and a coverage view showing reconciliation state and gaps. The `finstore_agent` role
can read those views and nothing else. See [Querying the data](https://m7kni.io/finstore/querying/)
and the [schema reference](https://m7kni.io/finstore/schema-reference/), generated from the
migrations by `just schema-docs` into [docs/schema/](docs/schema/README.md).

### AI agents over MCP

`finstore serve` exposes a read-only Model Context Protocol endpoint at `/mcp`. It uses Streamable
HTTP and requires the Tailscale app capability named in `FINSTORE_MCP_APP_CAP`. Follow the
[MCP setup guide](https://m7kni.io/finstore/mcp/) to configure the tailnet grant and connect your
client. See the [MCP tools reference](https://m7kni.io/finstore/mcp-tools/) for what clients can query.

## Development

`just check` is the gate. Install `uv` and run `uv sync --locked` for the Python 3.15 workstation
helper tools. The Go tests start a private PostgreSQL cluster and require the PostgreSQL 18 server
binaries (`initdb`, `pg_ctl`, `postgres`) on `PATH`. The server and container image do not use
Python.

## Licence

Apache-2.0. See [LICENSE](LICENSE).
