# pgsnap

**Git-style snapshots for your local Postgres databases.**
Save the state of your dev database, break it, and get it back in under a second.

```console
$ pgsnap save before-migration
✔ Saved shop → before-migration (40.6 MB) in 316ms

$ dotnet ef database update     # ...and it goes wrong

$ pgsnap restore before-migration
✔ Restored shop ← before-migration in 169ms
  previous state kept as "pre-restore", undo with: pgsnap restore pre-restore

$ pgsnap restore pre-restore    # changed your mind? undo is instant
✔ Restored shop ← pre-restore in 7ms
```

<!-- Demo GIF: run `vhs demo.tape` and commit demo.gif -->

## Why

Testing a migration, reproducing a bug against specific data, or demoing a feature
usually means one of these:

- `pg_dump` / `pg_restore`: slow, and you have to manage the files yourself.
- Re-running seed scripts: slow, and you lose the data you had.
- Docker volume copies: you have to stop the container.

Postgres can already copy a whole database in one statement
(`CREATE DATABASE ... TEMPLATE`). pgsnap puts a small, safe CLI on top of that.

## Install

```bash
go install github.com/zaid223r/pgsnap@latest
```

## Usage

pgsnap reads the connection from `--url`, `$PGSNAP_URL`, `$DATABASE_URL`, or the usual
`PG*` variables, in that order. It works on the database named in the URL, or the one
you pass with `-d`.

```bash
export DATABASE_URL=postgres://postgres:postgres@localhost:5432/shop

pgsnap save before-migration    # snapshot (name defaults to a timestamp)
pgsnap list                     # snapshots of this database (-a for all)
pgsnap restore before-migration # replace the database with the snapshot
pgsnap restore pre-restore      # undo the last restore; run again to redo
pgsnap rm before-migration      # delete a snapshot

pgsnap -d other_db save clean   # work on another database on the same server
```

| Command | Flags |
|---|---|
| `save [name]` | `-f, --force` replace an existing snapshot · `--strategy file_copy\|wal_log` |
| `restore <name>` | `--no-backup` don't keep the replaced state as `pre-restore` |
| `list` | `-a, --all` snapshots of every database |
| `rm <name>...` | |

## How it works

- **A snapshot is a database.** `pgsnap save x` runs
  `CREATE DATABASE "pgsnap_shop__x" TEMPLATE "shop"`. Snapshots are marked
  `ALLOW_CONNECTIONS false`, so nothing can change them by accident.
- **No state files.** Each snapshot's metadata (source, name, time) is JSON in its
  database comment. You can delete pgsnap and see your snapshots in any client.
- **Open connections are handled.** Postgres won't copy a database that someone is
  connected to. pgsnap blocks new connections and ends the existing ones, such as a
  running API's pool or an IDE, for the length of the copy, then lets them back in.
- **Restore is undoable.** Restore renames the current database to `pre-restore`
  instead of dropping it, then clones the snapshot into its place. Restoring
  `pre-restore` swaps the two with three renames, which is why undo takes milliseconds.
- **Fast copies.** On Postgres 15+ pgsnap uses `STRATEGY FILE_COPY`, which copies data
  files directly instead of writing every block to the WAL.

## Requirements and caveats

- Postgres 13 or newer. CI runs against 14, 16 and 18.
- The role needs `CREATEDB` and must own the database (or be a superuser), which is the
  default for local dev setups.
- **For development databases.** Saving and restoring disconnects everyone from the
  database for a moment, and `FILE_COPY` triggers a checkpoint. Don't point it at
  production.
- Snapshots live on the same server and take the same disk space as the database.
  They are not backups.
- Restored databases keep the original owner, but database-level settings
  (`ALTER DATABASE ... SET`) and `GRANT`s on the database object itself are not
  carried over. Everything inside the database (schemas, tables, grants on them) is.

## Development

```bash
go test ./...                                            # unit tests
PGSNAP_TEST_URL=postgres://postgres:postgres@localhost:5432/postgres \
  go test ./...                                          # + integration test
```

The integration test creates and drops its own uniquely named databases.

## License

MIT
