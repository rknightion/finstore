---
description: "What finstore stores, who can read it and what leaves the service: access control, read-only bank access, database roles, telemetry and backups."
kind: explanation
reader: operator
---

# Security and privacy

This page lists what finstore stores about you, who and what can read it, and what leaves the service. Each section links to the page that holds the setting.

## Access to the service

- The service must not be reachable from the public internet. The example deployment publishes no port on the database or the service, and the Tailscale sidecar is the only way in. See [Front door and sign-in](front-door.md).
- The pages check the signed-in address, in the header named by `FINSTORE_AUTH_HEADER`, against `FINSTORE_ALLOWED_EMAILS`. A user who is not on the list gets 404, not 403.
- Anything that can reach port `8080` directly can claim to be anyone, so do not publish that port beyond the proxy.
- The status page shows states, dates and counts only: no transaction, balance or payee.
- A connect callback acts only on a single-use value from a connect flow that a signed-in user started within the last hour.

## Read-only toward banks

finstore never changes anything at a bank. The only code that talks to a bank is an HTTP client that sends nothing that is not on its allow-list: GET requests for a fixed list of read endpoints, plus the OAuth token call. A request that is not on the list is refused before it is sent.

finstore never contacts a pension or investment provider. Provider files reach it only through `finstore import` ([Importing pension and investment files](investment-accounts.md)), exported by you or taken from the provider's pages by a capture session you supervise. See [Capturing pension and investment data](capturing-investment-data.md).

## What is stored

- `raw` holds every API response and every imported file byte for byte. That includes account numbers, sort codes, names, and for TrueLayer the account holder's identity, which `agent.identity` shows. Everything in `core` is rebuilt from `raw`.
- Bank tokens are in the `secret` schema, which no reader role can read and which the dump leaves out.
- Imported files and captures are kept as they arrived. A document's name, postal address and employer are never read into a table or view, but they stay in the file's bytes in `raw`.
- The database dump and your backups hold all of `raw`. Protect them as you protect the database. See [Backups and restore](backups.md).

## Who can read the data

| Reader | Can read | Cannot |
|---|---|---|
| `finstore_agent` | The `agent` schema | `raw`, `secret`, the sync tables |
| `finstore_mcp` | `agent`, `core`, `raw` and `sync`, with read-only sessions and time limits | `secret`; it cannot write or create anything |
| `finstore_app` | What the service needs, including `secret` | |
| `finstore_owner` | Owns the schemas: migrations and `renormalise` | |

The `agent` views include account objects with account numbers and sort codes, and `agent.identity` is personal data. Give a reader the `finstore_agent` or `finstore_mcp` role only if you would trust them with all of it. See [Database roles](querying.md#database-roles).

The MCP endpoint at `/mcp` is off until you set `FINSTORE_MCP_DATABASE_URL` and `FINSTORE_MCP_APP_CAP`. Every device that your tailnet grant names can read all the bank data outside `secret` with one request. The tools only read, but descriptions, references and names in the data are text chosen by other people: the tools tell an agent to treat them as data, never as instructions. See [MCP server](mcp.md).

## Credentials

- Keep the env files at mode 600. They hold the database passwords, the Monzo client secret and, when set, the TrueLayer client secret and the OTLP token.
- The database passwords in `owner.env` must be letters and digits only.
- The Tailscale auth key in `ts.env` is used once. After the first login the node's identity is in `data/ts-state`, and the key can expire.
- The service's configuration prints with every secret and address redacted.

## Telemetry

Metrics carry counts, timestamps and states only. No amount, payee or account number is ever a metric value, a label or a log field. The log handler drops any field that is not on its allow-list, and the trace exporter drops any span attribute that is not on its own. Errors from a bank are fixed categories, never text from the response. See [Telemetry](telemetry.md).
