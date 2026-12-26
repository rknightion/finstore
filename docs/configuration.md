---
description: "Every finstore environment variable with the commands that need it, its default and its meaning. There is no configuration file."
kind: reference
reader: operator
---

# Configuration

This page lists every setting. finstore is configured by environment variables only: there is no configuration file. The deployment example in [`deploy/`](https://github.com/rknightion/finstore/tree/main/deploy) has an env file for each container.

Settings checked when configuration is loaded can stop even a command that does not use them. `help`, `version`, `--help` and `-h` do not load configuration. Other checks, such as the public URL check, apply only to the command that uses the setting. A variable set to blank text counts as unset. A command that lacks a variable it needs stops at once and names the variable, never its value.

## Required settings

| Command | Must be set |
|---|---|
| `serve` | `FINSTORE_DATABASE_URL`, `FINSTORE_PUBLIC_URL`, `FINSTORE_ALLOWED_EMAILS`, `FINSTORE_MONZO_CLIENT_ID`, `FINSTORE_MONZO_CLIENT_SECRET` |
| `migrate`, `renormalise` | `FINSTORE_OWNER_DATABASE_URL` |
| `bootstrap` | `FINSTORE_SUPERUSER_DATABASE_URL`, `FINSTORE_APP_PASSWORD`, `FINSTORE_OWNER_PASSWORD` |
| `import`, `account`, `payee`, `category`, `txn`, `load-capture`, `coverage` | `FINSTORE_DATABASE_URL` |
| `healthcheck` | none |

## Settings

Environment variables only.

| Variable | Needed by | Default | Meaning |
|---|---|---|---|
| `FINSTORE_DATABASE_URL` | `serve`, `import`, `account`, `payee`, `category`, `txn`, `load-capture`, `coverage` | none | Connection string for `finstore_app` |
| `FINSTORE_OWNER_DATABASE_URL` | `migrate`, `renormalise` | none | Connection string for `finstore_owner` |
| `FINSTORE_SUPERUSER_DATABASE_URL` | `bootstrap` | none | Connection string for the Postgres superuser |
| `FINSTORE_APP_PASSWORD`, `FINSTORE_OWNER_PASSWORD` | `bootstrap` | none | Passwords `bootstrap` sets on the two login roles |
| `FINSTORE_MCP_PASSWORD` | `bootstrap` | empty | Password `bootstrap` sets on the read-only `finstore_mcp` login. Empty leaves the role without a login (and takes one away if it had one). Letters and digits only, like the other passwords. No command requires it |
| `FINSTORE_LISTEN_ADDR` | `serve`, `healthcheck` | `:8080` | Address the HTTP server binds. It is bound before anything else reaches a bank, so a start that cannot bind (the port is taken) exits at once with no bank call and no background work; requests that arrive while the service resumes wait until it is done |
| `FINSTORE_PUBLIC_URL` | `serve` | none | Base URL users reach the service at. `serve` requires an absolute `http` or `https` URL with a host; other commands do not check it |
| `FINSTORE_ALLOWED_EMAILS` | `serve` | none | Comma-separated addresses allowed to use the pages |
| `FINSTORE_AUTH_HEADER` | `serve` | `X-Auth-Request-Email` | Header carrying the signed-in address (`Tailscale-User-Login` with the sidecar) |
| `FINSTORE_MONZO_CLIENT_ID`, `FINSTORE_MONZO_CLIENT_SECRET` | `serve` | none | The OAuth client |
| `FINSTORE_MONZO_API_URL` | `serve` | `https://api.monzo.com` | |
| `FINSTORE_MONZO_AUTH_URL` | `serve` | `https://auth.monzo.com/` | |
| `FINSTORE_MONZO_SYNC_INTERVAL` | `serve` | `1h` | Period of the 7-day sync |
| `FINSTORE_MONZO_NIGHTLY_AT` | `serve` | `03:20` | Local time of the 89-day sync |
| `FINSTORE_MONZO_BACKFILL_CONCURRENCY` | `serve` | `6` | Ranges fetched at once during the full-history fetch |
| `FINSTORE_MONZO_WINDOW` | `serve` | `240s` | How long after the email link the full-history fetch runs |
| `FINSTORE_TRUELAYER_CLIENT_ID`, `FINSTORE_TRUELAYER_CLIENT_SECRET` | `serve` | none | The TrueLayer Data API client. Both or neither: with neither, TrueLayer is off. See [Connecting through TrueLayer](connecting-truelayer.md) |
| `FINSTORE_TRUELAYER_AUTH_URL` | `serve` | `https://auth.truelayer.com` | TrueLayer's auth server: the auth link and the token call |
| `FINSTORE_TRUELAYER_API_URL` | `serve` | `https://api.truelayer.com` | TrueLayer's Data API |
| `FINSTORE_MCP_DATABASE_URL` | `serve` | empty | Connection string for `finstore_mcp`, the login the `/mcp` tools read with. Empty turns `/mcp` off. See [Agent access over MCP](mcp.md) |
| `FINSTORE_MCP_APP_CAP` | `serve` | empty | The Tailscale app capability a caller of `/mcp` must hold, such as `example.com/cap/finstore`. Empty turns `/mcp` off |
| `FINSTORE_TIMEZONE` | all | `Europe/London` | Zone for a transaction's day and for the nightly time. Changing it after data is stored needs a `renormalise`, or days are mixed between the two zones |
| `FINSTORE_DUMP_STATUS_FILE` | `serve` | empty | The dump script's status file; the dump metric is off when empty |
| `FINSTORE_OTLP_ENDPOINT`, `FINSTORE_OTLP_INSTANCE_ID`, `FINSTORE_OTLP_TOKEN` | `serve` and every command except `bootstrap`, `healthcheck`, `version` and `help` | empty | OTLP over HTTP with basic auth, for traces (`/v1/traces`), metrics and logs; export is off when the endpoint is empty. Setting only one of the instance ID and token prints a warning on stderr and leaves basic authentication off. A one-off command whose OTLP settings are unusable runs without telemetry and says so on stderr |
| `FINSTORE_ENVIRONMENT` | `serve` and the same commands | `dev` | Value of `deployment.environment.name` |
| `OTEL_SDK_DISABLED` | `serve` and the same commands | unset | `true` turns every telemetry provider into a no-op, whatever the OTLP settings say |
| `OTEL_RESOURCE_ATTRIBUTES` | `serve` and the same commands | unset | Adds resource attributes. It cannot change `service.name`, `service.version`, `service.instance.id`, `deployment.environment.name` or `finstore.process.role`: finstore's own values win. `OTEL_SERVICE_NAME` is not read |
| `OTEL_TRACES_SAMPLER`, `OTEL_TRACES_SAMPLER_ARG` | `serve` and the same commands | `parentbased_always_on` | The SDK's trace sampler. `always_off` stops traces only |
| `FINSTORE_LOG_LEVEL` | all | `info` | `debug`, `info`, `warn` or `error` |

The address list in `FINSTORE_ALLOWED_EMAILS` is split on commas and compared in lower case. `FINSTORE_MONZO_SYNC_INTERVAL` and `FINSTORE_MONZO_WINDOW` are Go durations such as `90s` or `1h`. `FINSTORE_MONZO_NIGHTLY_AT` is `HH:MM`.
