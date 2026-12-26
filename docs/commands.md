---
description: "Every finstore command with the database role it uses, its flags and its behaviour, plus the exit codes an import or verify can return."
kind: reference
reader: operator
---

# Commands

This page lists every `finstore` command. Run them in the container, for example `docker exec finstore finstore coverage`, or with `docker compose run --rm finstore-admin <command>` for the owner commands. Settings come from environment variables: see [Configuration](configuration.md).

| Command | Database role | Behaviour |
|---|---|---|
| `finstore bootstrap` | superuser | Creates the four roles (`finstore_owner` and `finstore_app` with their passwords, and `finstore_agent` and `finstore_mcp`, which start with no login), sets the settings of `finstore_mcp`, gives `finstore_mcp` its login and password when `FINSTORE_MCP_PASSWORD` is set (and takes them away when it is not), revokes `TEMPORARY` on the database from every role but the owner, turns off JIT for the database (JIT compilation cost more than it saved on finstore's queries), warns on stderr when `finstore_mcp` had changed its own settings (and resets them), and creates the schemas. Safe to run again. Run it before `migrate` |
| `finstore migrate` | owner | Applies the migrations and the grants. Says so when a `renormalise` is required |
| `finstore serve` | app | The HTTP server, the scheduler, the Monzo worker and, when TrueLayer is configured, the two TrueLayer workers |
| `finstore account add`, `finstore account list` | app | Create and list file-fed accounts |
| `finstore account end --slug S --last-date YYYY-MM-DD`, `finstore account end --slug S --clear` | app | Ends an account at a date, or removes its end. See [Ending an account](importing-statements.md#ending-an-account) |
| `finstore account accept-difference --slug S --reason TEXT` | app | For an account an API feeds, or a Freetrade account that has ended: records that its current difference is known and accepted, so it stops counting as a mismatch. A different difference later counts again. Other statement-fed accounts are refused: see `account accept-gap` for bank statements, and [Checking the cash](investment-accounts.md#freetrade-activity-statements) for investment accounts |
| `finstore account accept-gap --slug S --from YYYY-MM-DD --to YYYY-MM-DD --reason TEXT` | app | For an account fed by statements: records that the gap from `--from` to `--to`, as `coverage` shows it, is known and accepted, because the bank issued no statement for it. See [Accepting a gap](importing-statements.md#accepting-a-gap) |
| `finstore account scope --slug S --scope personal\|joint\|business`, `finstore account scope --slug S --clear` | app | Sets an account's scope, or removes the setting. A pot is refused: it takes its parent's scope |
| `finstore payee merge --key K --into K`, `separate --key K`, `rename --key K --name N`, `class --key K --class C [--employer]`, `category --key K --category C`, `recurring --series S --decision confirm\|ignore\|not-recurring`, `clear --key K --what merge\|separate\|name\|class\|category`, `clear --series S` | app | Records an operator rule about a payee key or a recurring series, as a `payee_rule` entry. The entry is checked before anything is written: a refusal names the reason and writes nothing. `rename`, `class` and `category` write against the canonical key of the key given (a key with no transactions is written as given), and a rule on an `n:` key with transactions keeps its most frequent raw name as `name_sample`. `merge` is refused when `--into` already resolves to the payee of `--key` or its merge chain returns to `--key`. Each command on a key prints the payee's effective state as `<payee id> "<name>" class=<class> category=<category> keys=<count>` |
| `finstore payee list [--query T] [--limit N]`, `finstore payee show --key K` | app | Reads `agent.payees` and prints, to standard output only, `list` one row per payee and currency (default 50 rows, `--query` a case-insensitive part of the name) and `show` the keys, name variants, rules with their status and recurring series of the payee that `--key` belongs to. Writes nothing |
| `finstore txn class --id U --class C [--employer]`, `finstore txn clear --id U` | app | Sets the flow class of one transaction, or removes it, as a `txn_class` entry (the id is the one `agent.transactions` shows). The entry is checked before anything is written. An id no transaction has, or a declined transaction, is refused without repeating the id; `clear` also takes the id of a transaction that has gone, while an override for it is stored. `--employer` only with `--class income`. The override applies after the pot, Flex, held-account and pairing rules and before the payee's class setting, in either direction; when one of those four rules classifies the transaction the command still writes the entry and prints a note that the override will not apply |
| `finstore category name --category C --name N`, `finstore category clear --category C` | app | Names a category, or removes its name, as a `category_name` entry |
| `finstore import [--dry-run]` | app | Imports one statement or investment file from standard input. With `--dry-run`, runs the checks and prints the counts without storing anything in `raw`, `sync` or `core` |
| `finstore load-capture --dir PATH [--dir PATH]...` | app | Loads API responses captured before the service existed. Loading twice loads once, and a capture older than what is already held never replaces newer data. A capture loaded while it was still running, then loaded again once it has finished, gets the completion of a finished fetch whose pages it already holds, without storing them again |
| `finstore renormalise [--verify]` | owner | Rebuilds `core` from `raw`. With `--verify` it swaps nothing: exit 0 when the rebuilt copy equals the live one, 4 when it differs, listing table, key, column and kind of difference. Either way it first normalises any stored rows the live record has not caught up with, unless the live record was built by another normaliser revision: that one is left as it is, and the rows still waiting show as differences |
| `finstore coverage [--json]` | app | Prints the coverage view |
| `finstore healthcheck` | none | Exit 0 when the local server answers `/healthz` with 200, 1 otherwise |
| `finstore version` | none | Version, commit and build date |

Every writer takes one database lock for the whole of "store the raw rows, then normalise them", so
commands are safe to run while the service is running: they wait their turn.

`finstore help` prints the list of commands, and `--help` or `-h` on any command prints its usage without reading configuration. `finstore import` also takes `--name`, the file's name, which is kept for reference.

## Exit codes

| Exit code | Meaning |
|---|---|
| 0 | Success. For `import`, the file was imported or this exact file was imported into the account before |
| 1 | Any other failure, such as a database that cannot be reached |
| 2 | `import`: the file failed a check. On a live import it is kept in `raw.import_file` and no rows were stored; with `--dry-run`, nothing is stored |
| 3 | `import`: the account is unknown, or is fed by an API |
| 4 | `renormalise --verify`: the rebuilt copy differs from the live one |
| 64 | The command line could not be understood |
