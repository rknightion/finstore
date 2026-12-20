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

[docs/operations.md](docs/operations.md) is the operator guide and [deploy/](deploy/) holds a
working Docker Compose example using `ghcr.io/rknightion/finstore:main`, PostgreSQL and a Tailscale
sidecar. Nothing should be reachable from the public internet - put a Tailscale sidecar or a
private single-sign-on reverse proxy in front of port `8080`.

Copy the files in `deploy/`, set your `FINSTORE_*` environment variables (including your Monzo
OAuth client credentials and optional TrueLayer credentials), then initialise the database and
start the service:

```sh
docker compose up -d finstore-db
docker compose run --rm finstore-admin bootstrap
docker compose run --rm finstore-admin migrate
docker compose up -d finstore finstore-ts
```

Open the status page from your tailnet to connect Monzo (and TrueLayer if configured). Import
statement or investment files from standard input:

```sh
docker exec -i finstore finstore import --account bank-joint --format halifax-pdf < statement.pdf
```

## Querying the data

### Read-only SQL views

Queries go through the `agent` schema: read-only views over accounts, transactions, every version
of each transaction, balances, cash flows, recurring payments, payees, anomalies, investment
holdings, pension returns and a coverage view showing reconciliation state and gaps. The
`finstore_agent` role can read those views and nothing else - not the raw payloads, and not OAuth
tokens in `secret`.

Every table and view, with its columns, types and comments, is documented in
[docs/schema/README.md](docs/schema/README.md), generated from the migrations by
`just schema-docs`.

### AI agents over MCP

`finstore serve` exposes a stateless Streamable HTTP MCP endpoint at `/mcp`, backed by the
read-only `finstore_mcp` role and gated by a Tailscale app capability (`FINSTORE_MCP_APP_CAP`). It
provides eleven read-only tools covering account coverage, transaction search, spending summaries,
monthly cash flow, payees, recurring payments, investment portfolios, UK tax-year pension
summaries, an overall finance profile, schema inspection and bounded read-only SQL.

Connect an MCP client on your tailnet (for example, Claude Code):

```sh
claude mcp add --transport http --scope user finstore https://<finance node MagicDNS name>/mcp
```

See [Agent access over MCP](docs/operations.md#agent-access-over-mcp) for tailnet policy grants,
tool contracts and security boundaries.

## Development

`just check` is the gate. Install `uv` and run `uv sync --locked` for the Python 3.15 workstation
helper tools. The Go tests start a private PostgreSQL cluster and require the PostgreSQL 18 server
binaries (`initdb`, `pg_ctl`, `postgres`) on `PATH`. The server and container image do not use
Python.

## Licence

Apache-2.0. See [LICENSE](LICENSE).
