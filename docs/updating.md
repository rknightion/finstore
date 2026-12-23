---
description: "Update finstore safely: verify the new image against your real history, run bootstrap, migrate and renormalise in order, and roll back from a dump."
kind: guide
reader: operator
---

# Updating

This page covers updating the image: verifying it against your data first, the order of the owner commands, and what to do when the normaliser revision changes.

Before running a new image against real data:

```sh
docker compose run --rm finstore-admin renormalise --verify
```

with the new image. It rebuilds `core` from the real `raw` rows with the new code and reports every
difference without changing anything. No difference means the new code reads your history exactly
as the old code did. A difference is either a fix you were expecting or a regression: read it before
you go on. Then `migrate`, and `renormalise` if `migrate` asks for it.

Run `bootstrap` before `migrate` whenever you update: the grants name every role, so a release that
adds a role fails `migrate` and `renormalise` with "role ... does not exist" until `bootstrap` has
created it. `bootstrap` is safe to run again.

Stop the service (`docker compose stop finstore`) before either `renormalise`, so that nothing is
written while the record is rebuilt.

When the new image has another normaliser revision (`migrate` says a `renormalise` is required), the
live record was built by the old code and may have another shape. `renormalise --verify` then does not
bring it up to date first, and it cannot compare a reshaped table row by row: it reports the table
as different, and any row the old service had not yet read as present only in the rebuilt copy.
Before the swap, keep what you will want to compare afterwards:

```sh
docker compose run --rm finstore-admin coverage --json > coverage-before.json
docker exec finstore-db psql -U postgres -d finstore -c '\copy core.reconciliation TO STDOUT CSV HEADER' > reconciliation-before.csv
```

After `renormalise`, run both again and compare: transaction counts, dates and reconciliation states
should match apart from what the release notes say changed.


## When the normaliser revision changes

A release that changes how stored data is read raises the normaliser revision. `serve` then refuses to start, with the message `the stored record was built by normaliser revision N and this version is M: run `finstore migrate`, then `finstore renormalise``. It also refuses to start when the stored record was built in another time zone than `FINSTORE_TIMEZONE`: run `renormalise`, or set the zone back.

1. Take a dump with `deploy/finstore-dump.sh`.
2. Stop the service, then run `renormalise --verify` with the new image. Tables the new revision adds or reshapes show as differences, and any row the old service had not yet read shows as present only in the rebuilt copy. Every other table must be equal: any other difference is a regression, so stop and read it.
3. Run `bootstrap`, then `migrate`, which says a `renormalise` is required, then `renormalise`, then start the new image.
4. Run `renormalise --verify` again. It must exit 0.

To go back to an older image, restore the dump from step 1 with that image. See [Restore](backups.md#restore). The operator entries you made are kept in `raw`, which is append-only.
