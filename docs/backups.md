---
description: "Back up finstore with the nightly dump script and restore it into an empty database, including what the dump leaves out and how to check a restore."
kind: guide
reader: operator
---

# Backups and restore

This page covers the dump script and its timer, what a dump leaves out, and how to restore one.

`deploy/finstore-dump.sh` writes one uncompressed custom-format dump, checks it can be listed, and
only then replaces the previous one. Point your backup tool at the dump directory and leave the
Postgres data directory out of it: a file-level copy of a running data directory is not a backup.

```sh
install -D -m 755 deploy/finstore-dump.sh /opt/backup-dumps/finstore-dump.sh
install -m 644 deploy/backup-dump-finstore.service deploy/backup-dump-finstore.timer /etc/systemd/system/
install -m 644 deploy/finstore-dump.default.example /etc/default/finstore-dump   # then edit it
systemctl daemon-reload && systemctl enable --now backup-dump-finstore.timer
```

Run the script by hand after a first full-history fetch, after an import, and before `migrate` or
`renormalise`.

The dump leaves out the bank tokens. A dumped token is spent within hours, and a second copy of a
live one is a hazard: used anywhere, it invalidates the one in service.

## Restore

```sh
set -e                                                 # stop at the first failing step
docker compose up -d finstore-db                       # an empty data directory
docker compose run --rm finstore-admin bootstrap       # roles must exist before the restore
docker exec -i finstore-db pg_restore -U postgres -d finstore --clean --if-exists --exit-on-error --no-privileges < finstore.dump
docker compose run --rm finstore-admin migrate         # re-applies finstore's own grants
docker compose up -d finstore
```

`--no-privileges` leaves every `GRANT` out of the restore, so a dump that grants to a role this
database does not have (a monitoring login, a reporting login) no longer stops it with `role "..."
does not exist`. `migrate` then applies finstore's own grants again to `finstore_app`,
`finstore_agent` and `finstore_mcp`. Do not add `--no-owner`: the restored objects must stay owned by
`finstore_owner`, which `bootstrap` created, or `migrate` cannot alter them.

Role memberships and the grants you made to roles of your own are not finstore's, so `migrate` does
not bring them back. Create those roles, then grant again as you did originally. The shape:

```sh
docker exec -i finstore-db psql -U postgres -d finstore <<'SQL'
CREATE ROLE <monitoring_login> LOGIN PASSWORD '<from your secret store>';
GRANT USAGE ON SCHEMA <schema> TO <monitoring_login>;
GRANT SELECT ON ALL TABLES IN SCHEMA <schema> TO <monitoring_login>;
CREATE ROLE <reporting_login> LOGIN PASSWORD '<from your secret store>';
GRANT finstore_agent TO <reporting_login>;
SQL
```

**Telling a complete restore from a partial one.** The exit status of `pg_restore` is the check: with
`--exit-on-error` any failure ends the restore with a non-zero status, and `set -e` stops the steps
after it. Never run `migrate` or `renormalise` after a failed restore; they run over what was
restored without complaint. Row counts in `raw` back this up. Run the query on the source before the
dump and on the restored database, and compare the two lines:

```sh
docker exec finstore-db psql -U postgres -d finstore -At -c "
  SELECT (SELECT count(*) FROM raw.fetch),        (SELECT count(*) FROM raw.api_response),
         (SELECT count(*) FROM raw.fetch_complete), (SELECT count(*) FROM raw.import_file),
         (SELECT count(*) FROM raw.operator_entry)"
```

Equal counts do not prove a complete restore on their own: `pg_restore` loads the data before the
grants and the constraints, so a restore that failed late can have every row. Equal counts with a
zero exit status do.

Then reconnect Monzo from the status page. The restored database has no tokens, so the service
marks the connection as lost as soon as it starts; reconnecting brings it back. Nothing else is
lost.


## Dump settings

The dump script reads `/etc/default/finstore-dump`, or the file named by `FINSTORE_DUMP_CONFIG`. The example is `deploy/finstore-dump.default.example`.

| Variable | Default | Meaning |
|---|---|---|
| `FINSTORE_DB_CONTAINER` | required | Name of the database container |
| `FINSTORE_DUMP_DIR` | required | Directory for `finstore.dump`, created with mode 700 |
| `FINSTORE_STATUS_DIR` | required | Directory for `dump.json`, which the service reads, created with mode 755 |
| `FINSTORE_DB_NAME` | `finstore` | Database name |
| `FINSTORE_DB_SUPERUSER` | `postgres` | Role to dump as |

After each dump the script writes `dump.json` with the finish time and size. Point `FINSTORE_DUMP_STATUS_FILE` at it (the example uses `/var/lib/finstore/status/dump.json`) and the service reports `finstore.dump.last_success.time`. See [Telemetry](telemetry.md).
