---
description: "Serve finstore to AI agents over MCP: enabling /mcp, the Tailscale app capability that gates it, client setup and the audit trail each call leaves."
kind: guide
reader: operator
---

# MCP server

This page covers the read-only MCP (Model Context Protocol) endpoint: how to enable it, who may call it and what it records. The tools are on [The MCP tools](mcp-tools.md).

`serve` can serve an MCP (Model Context Protocol) endpoint at `/mcp` on the same address as the
status page, so an agent on the tailnet can read the data. It is off unless `FINSTORE_MCP_DATABASE_URL`
and `FINSTORE_MCP_APP_CAP` are both set; with either empty `serve` logs `mcp endpoint off: <variable>
unset` and `/mcp` answers 404. With both set, `serve` opens the reader at start and refuses to start
unless the URL logs in as `finstore_mcp` (and its session user is `finstore_mcp` too), so a URL that
names the app role cannot give agents write access. It uses MCP Streamable HTTP, stateless, with
plain JSON responses.
Clients that call from a vendor's servers (a hosted connector) cannot reach a tailnet address and do
not work.

## Who may call

`/mcp` is not behind the status page's email allow-list: a tagged device has no signed-in address.
It admits a caller by a Tailscale app capability instead.

1. **Grant.** Add one grant to the tailnet policy for each group of callers. The value names the
   group, and the name reaches the logs, the traces and the `client` metric attribute:

   ```json
   { "src": ["tag:agents"], "dst": ["tag:finstore"],
     "app": { "example.com/cap/finstore": [ { "client": "agents" } ] } }
   ```

   Use a domain you control in place of `example.com`. The grant gives no network access that the
   other grants do not already give.
2. **Proxy.** List the capability in `AcceptAppCaps` on the handler in `ts/tailscale-serve.json`
   (see `deploy/ts/tailscale-serve.json`) and restart `finstore-ts` if `tailscale serve status` does
   not show it within a minute. The proxy removes any
   `Tailscale-App-Capabilities` header a client sends and sets its own from the caller's grants,
   and sets `X-Forwarded-For` to the caller's tailnet address.
3. **Service.** Set `FINSTORE_MCP_APP_CAP` to the same capability name.

The gate answers 404, never 403, to everything it refuses: no header, more than one header value,
a value that is not a JSON object, a value without the capability or with an empty list for it, and
a browser request from another origin (`Sec-Fetch-Site` or `Origin`, which an MCP client does not
send). That last check is a CSRF guard: a page on another site cannot make a permitted device's
browser post to `/mcp`. It is not what stops DNS rebinding, which the TLS certificate of the node
and `tailscale serve`'s host-keyed configuration stop. The value may be RFC 2047 Q-encoded. The `client` of a request is every distinct `client`
string in the capability's values, sorted and joined by a comma, or `unknown` when none has one. The
first `X-Forwarded-For` address, when it parses as an address, is logged as `peer`; it is never a
metric attribute.

Every device the grant names can read all the bank data outside `secret`, account numbers and
identity records included, with one request: a process on such a device is as trusted as its owner.

## Client setup

Any MCP client that supports Streamable HTTP can use the endpoint. For Claude Code:

```sh
claude mcp add --transport http --scope user finstore https://<finance node MagicDNS name>/mcp
```

No headers or tokens are needed: the tailnet and the grant are the credential.

## What it records

Every tool call is one span, one increment of `finstore.mcp.tool.calls` and one log line.

- **Span.** `tools/call <tool>` (a server span, child of the request's span; `tools/call` alone when
  the tool is not one of the eleven) with `mcp.method.name`, `gen_ai.operation.name` (`execute_tool`),
  `gen_ai.tool.name`, `mcp.protocol.version` when the client sent one shaped like a date,
  `finstore.mcp.client`,
  `finstore.mcp.rows` and `finstore.mcp.truncated`. A failed call has status `error`, with the
  outcome as the description, and `error.type` `tool_error`. No span or metric holds SQL, arguments
  or a row.
- **Log line** `mcp tool call`: `tool`, `client`, `peer`, `outcome`, `rows`, `truncated`,
  `duration_ms`, `args` (the arguments of a curated tool as one JSON string) or `sql` (the statement
  of `query_sql`), each cut to 2 KiB. This is the audit of what agents read; it holds no row. A
  panic in a tool is recovered: the agent gets a fixed error, the call counts as `error`, and the log
  gets one `mcp tool panic` line with the stack (never the panic value).
- **Outcomes.** `ok` (a truncated result is `ok`), `invalid` (the input failed validation, in the
  tool or in the store, or no such tool), `busy`, `timeout` (the statement or the 50 seconds ran out), `refused` (Postgres
  refused a privilege, a write in a read-only transaction, or the syntax, a second statement
  included) and `error`.
