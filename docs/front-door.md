---
description: "How users and agents reach finstore: the Tailscale sidecar in the example deployment, or a reverse proxy that signs users in."
kind: guide
reader: operator
---

# Front door and sign-in

finstore has no login of its own. This page covers the two ways to put something in front of port `8080` that knows who the user is: the Tailscale sidecar in the example deployment, and a reverse proxy with single sign-on.

## A Tailscale sidecar

The example gives the service its own tailnet node. `finstore-ts` runs Tailscale in userspace mode
with no capabilities, and `tailscale serve` terminates HTTPS for the node's MagicDNS name
(`TS_HOSTNAME` plus your tailnet's DNS suffix) and proxies to `finstore:8080`. Nothing else reaches the service: it publishes no port and shares
no network.

- **Who it is.** For a request from a user's device, `tailscale serve` adds `Tailscale-User-Login`
  and drops any copy the client sent. Set `FINSTORE_AUTH_HEADER=Tailscale-User-Login` and list your
  tailnet login in `FINSTORE_ALLOWED_EMAILS`. A tagged device gets no header, so it gets 404 from
  the pages; `/mcp` admits it by a capability instead (see [Who may call](mcp.md#who-may-call)).
- **Who can connect.** Before minting the auth key, add the tag to `tagOwners` in your tailnet
  policy and grant only the users who should reach it, on port 443. Policy tests that deny your
  servers' tags are cheap insurance.
- **The auth key** is used once. After the first login the node's identity is in `data/ts-state`;
  losing that directory needs a new key.
- **Why not a proxy's IP allow-list.** On a host that is itself a Tailscale subnet router or exit
  node, tailscaled masquerades tailnet traffic forwarded into Docker, so a reverse proxy in a
  container sees every tailnet client as the Docker gateway and cannot tell them from the host.

## Or: a sign-in proxy

Any reverse proxy that signs users in also works. Two routes to the service's port 8080, both
restricted to your private network:

| Route | Sign-in | Why |
|---|---|---|
| Everything | Required. The proxy passes the signed-in address in `FINSTORE_AUTH_HEADER` | The pages check that address against `FINSTORE_ALLOWED_EMAILS` |
| Path prefix `/callback/` | None | Monzo's email link may open in a browser with no session, and a login redirect in the middle of the callback can lose the authorisation code. TrueLayer's `/callback/truelayer` is under the same prefix |

The callback acts only on a single-use value from a connect flow that a signed-in user started
within the last hour.

A signed-in user who is not on the allow-list gets 404, not 403, because many sign-in proxies turn
a 403 from the backend into a login redirect, which would loop.

The proxy must strip any copy of the auth header that a client sends. Anything that can reach port
8080 directly can claim to be anyone, so do not publish that port beyond the proxy. The pages show
states, dates and counts only: no transaction, balance or payee.
