---
description: "Connect a Monzo account to finstore: the approval flow, the five-minute full-history window, the 90-day consent and the hourly and nightly syncs."
kind: guide
reader: operator
---

# Connecting Monzo

This page covers connecting Monzo through the Monzo Developer API, what the first connection fetches and when the connection ends. Register the OAuth client first (step 2 of [Getting started](getting-started.md#set-up)).

Press "Connect Monzo" on the status page. Monzo emails a link; following it returns to the service,
and Monzo then asks for approval in its app. While awaiting approval, the status page prompts you to
approve in the bank app and refreshes every 10 seconds.

Three things about Monzo shape this flow:

- **The full history is only available for about five minutes after the email link is followed.**
  The service fetches everything it can in the first 240 seconds after that moment (`FINSTORE_MONZO_WINDOW`). Approve in the
  app straight away. Ranges it could not finish keep their place, and the next connect continues
  them first. The newest range reaches into the future, so it is fetched only up to the moment of
  the fetch and recorded complete up to then; the next connect fetches the rest of it with the
  unfinished ranges. That is the normal end of a fetch, which still ends `ok`.
- **Following the email link replaces the previous connection at once**, before you approve
  anything. If you start a reconnect, finish it. An attempt abandoned before the email link changes
  nothing.
- **A connection ends about 90 days after approval.** The status page and the
  `finstore.consent.expiry.time` metric show when. Once a consent is lost or expired the status
  page shows why, with no expiry date and no days left. Reconnecting takes a minute and also refetches
  the full history.

After the first minutes, Monzo serves only the last 90 days. The service syncs the last 7 days every
hour and the last 89 days every night, so a host that was down for less than 90 days catches up by
itself.
