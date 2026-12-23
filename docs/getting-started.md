---
description: "Install finstore with Docker Compose, create the database roles, start the service, connect your first bank and check that the data is arriving."
kind: guide
reader: operator
---

# Getting started

This page takes you from the example deployment files to a running finstore service with your first bank connected.

## What runs

The example in [`deploy/`](https://github.com/rknightion/finstore/tree/main/deploy) is a Docker Compose project with four services:

- `finstore-db` runs PostgreSQL.
- `finstore` runs `finstore serve`: an HTTP server with a status page, a scheduler, the Monzo worker and, when TrueLayer is configured, a worker for each TrueLayer connection.
- `finstore-ts` is a Tailscale sidecar that is the only way in. See [Front door and sign-in](front-door.md).
- `finstore-admin` is a one-off container, started with `docker compose run --rm`, for the owner commands `bootstrap`, `migrate` and `renormalise`.

A host timer dumps the database to a file for your backup tool. Nothing else is needed.

The service must not be reachable from the public internet. It expects something in front that knows who the user is and passes their address in a request header. The example uses a Tailscale sidecar for that; a reverse proxy with single sign-on works too.

## Before you start

- Docker with Compose.
- A Monzo developer account, for the OAuth client in step 2.
- For the example deployment, a tailnet and a pre-authorised, non-ephemeral Tailscale auth key for `tag:finstore`, the tag the example advertises. See [Front door and sign-in](front-door.md).
- Optional: a TrueLayer Data API client. See [Connecting through TrueLayer](connecting-truelayer.md).

## Set up

1. Copy `deploy/docker-compose.yaml`, `deploy/ts/tailscale-serve.json` (into `ts/`),
   `deploy/finstore.env.example` (as `finstore.env`), `deploy/owner.env.example` (as `owner.env`)
   and `deploy/ts.env.example` (as `ts.env`). Set every `CHANGE-ME` value. The TrueLayer pair
   (`FINSTORE_TRUELAYER_CLIENT_ID` and `FINSTORE_TRUELAYER_CLIENT_SECRET`) ships empty and may stay
   empty: set both only to enable TrueLayer. `FINSTORE_MCP_PASSWORD` in `owner.env` also ships
   empty: set it only to give the read-only `finstore_mcp` role a login. Keep the env files at mode 600.
2. Register an OAuth client at <https://developers.monzo.com>: confidential, with the redirect URL
   `<FINSTORE_PUBLIC_URL>/callback/monzo`. Put its id and secret in `finstore.env`. For the
   optional TrueLayer connections, see [Connecting through TrueLayer](connecting-truelayer.md).
3. Start the database, create the roles and the schemas, then start the service. `bootstrap` runs
   before `migrate`, always: the grants `migrate` applies name every role, `finstore_mcp` included,
   and fail with "role does not exist" until `bootstrap` has created it:

   ```sh
   docker compose up -d finstore-db
   docker compose run --rm finstore-admin bootstrap
   docker compose run --rm finstore-admin migrate
   docker compose up -d finstore finstore-ts
   ```

4. Open the status page from a device signed in to your tailnet, and connect Monzo. See [Connecting Monzo](connecting-monzo.md).
5. Install the dump script and its timer. See [Backups and restore](backups.md).

## Check the result

Print what is held for each account and any gaps:

```sh
docker compose run --rm finstore-admin coverage
```

`coverage --json` prints the same as JSON. See [Commands](commands.md) for every command, [Configuration](configuration.md) for every setting and [Troubleshooting](troubleshooting.md) if something does not connect.

## Next steps

- [Connecting Monzo](connecting-monzo.md) and [Connecting through TrueLayer](connecting-truelayer.md) bring in bank data.
- [Importing statements](importing-statements.md) and [Importing pension and investment files](investment-accounts.md) cover accounts that no API reaches.
- [Querying the data](querying.md) and the [MCP server](mcp.md) show how to read it.
- [Backups and restore](backups.md) covers the dump timer from step 5.
