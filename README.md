# pgsnap

**Git-style snapshots for your local Postgres databases.**
Save the state of your dev database, break it, and get it back. Or let it follow git, so
every branch has its own database: [Branches](#branches).

```console
$ pgsnap save before-migration
✔ Saved shop → before-migration (297.1 MB) on localhost:5432 in 327ms

$ bin/rails db:migrate      # or dotnet ef database update, alembic upgrade head, prisma migrate dev...
                            # ...and it goes wrong

$ pgsnap restore before-migration
✔ Restored shop ← before-migration on localhost:5432 in 281ms
  previous state kept as "pre-restore", undo with: pgsnap restore pre-restore
  restart running apps and workers: their caches still describe the old state

$ pgsnap restore pre-restore    # changed your mind? undo is a rename
✔ Restored shop ← pre-restore on localhost:5432 in 7ms
```

Timings are from a 297 MB database on a laptop (Postgres 18 in Docker; save took 0.3–0.5 s across runs). Save and restore copy the whole
database, so they grow with its size; undo only renames, so it stays instant.

<!-- Demo GIF: run `vhs demo.tape` and commit demo.gif -->

## Why

Every stack resets a dev database the same way: drop it, run every migration, seed it.

| Stack | Reset |
|---|---|
| Rails | `bin/rails db:reset` |
| Laravel | `php artisan migrate:fresh --seed` |
| Django | `flush`, `migrate`, `loaddata` |
| .NET | `dotnet ef database drop -f && dotnet ef database update` |
| Prisma | `prisma migrate reset` |

That loses everything the seeds don't create: the data you entered by hand, the copy of
production you imported, the state you set up to reproduce a bug. It also can't undo a
migration that has no down step, or a data backfill.

Postgres can copy a whole database in one statement (`CREATE DATABASE ... TEMPLATE`).
pgsnap puts a small, careful CLI on top of that.

**When not to use it:** for automated tests, transactions that roll back after each test,
or your framework's template databases, are faster.

## Install

**Homebrew**

```bash
brew install zaid223r/tap/pgsnap
```

**Prebuilt binaries**

Download the archive for your platform from
[Releases](https://github.com/zaid223r/pgsnap/releases/latest). There are builds for
macOS, Linux and Windows, on amd64 and arm64. Unpack it and put `pgsnap` (`pgsnap.exe` on
Windows) somewhere on your `PATH`. Each release has a `checksums.txt` with SHA-256 sums.

On macOS, a binary downloaded with a browser is quarantined because it isn't notarized.
Clear the quarantine flag once:

```bash
xattr -d com.apple.quarantine ./pgsnap
```

**With Go**

```bash
go install github.com/zaid223r/pgsnap@latest
```

This needs Go 1.25 or newer.

Check the install with `pgsnap version`.

## Usage

```bash
pgsnap save before-migration    # snapshot (name defaults to a timestamp)
pgsnap list                     # snapshots of this database (-a for all)
pgsnap restore before-migration # replace the database with the snapshot
pgsnap restore pre-restore      # undo the last restore; run again to redo
pgsnap rm before-migration      # delete a snapshot
pgsnap doctor                   # check for anything an interrupted run left behind

pgsnap -d other_db save clean   # flags can go anywhere on the line
```

| Command | Flags |
|---|---|
| `save [name]` | `-f, --force` replace an existing snapshot · `--strategy file_copy\|wal_log` |
| `restore <name>` | `--no-backup` don't keep the replaced state as `pre-restore` |
| `list` | `-a, --all` snapshots of every database |
| `rm <name>...` | |
| `doctor` | `--fix` apply the repairs it finds |

Every command also takes `-d <db>`, `--url <url>`, `--maintenance-db <db>` and
`--allow-remote`.

Snapshot names use letters, digits, `.`, `_` and `-`, and can't contain `__`.
`pre-restore` is reserved.

## Branches

Switch to a branch with a migration, and your database has that migration's tables when you
come back to `main`. With `pgsnap git init`, every git branch gets its own copy of the
database, and `git checkout` swaps them:

```console
$ pgsnap git init
✔ pgsnap follows git in shop
  database   shop on localhost:5432 (wrote .pgsnap.toml)
  main       holds the current data

$ git checkout -b feat/orders
pgsnap: feat/orders starts with a copy of main's data (297.1 MB, 0.3s)

$ bin/rails db:migrate        # the migration only exists on this branch

$ git checkout main
pgsnap: shop now holds main's data (6ms)

$ git branch -D feat/orders
$ git checkout -b feat/payments
pgsnap: feat/payments starts with a copy of main's data (297.1 MB, 0.3s)
pgsnap: dropped the database of deleted branch feat/orders (297.1 MB)
```

- **Your app keeps one database name.** No config changes per branch: the branches you're
  not on are parked beside it as `pgsnap_shop__@feat/orders`, and a checkout swaps them in
  one transaction (renames only, a few milliseconds).
- **A new branch starts as a copy of the one you left**, like the code does.
- **A deleted branch's database is dropped at the next checkout.** Git has no hook for
  deleting branches. A renamed branch (`git branch -m`) keeps its database.
- **Checkouts that aren't branch switches are ignored:** detached HEADs (rebase, bisect,
  `git checkout <sha>`), file checkouts, `git clone` and `git worktree add`.
- **A checkout never fails because of pgsnap.** If Postgres is down, git switches anyway,
  pgsnap tells you, and `pgsnap git sync` catches up later. pgsnap remembers which branch the
  database holds (in `.git/pgsnap.json`), so the data never gets filed under the wrong branch.

| Command | What it does |
|---|---|
| `pgsnap git init` | writes `.pgsnap.toml` and the `post-checkout` hook; the data in place becomes the current branch's |
| `pgsnap git status` | which branch the database holds, and the parked ones with their sizes |
| `pgsnap git sync` | switch the database to the checked-out branch now |
| `pgsnap git prune` | drop the databases of deleted branches now (`--all`: of every branch) |
| `pgsnap git off` | remove the hook; the databases stay |

`pgsnap git init --force` installs the hook even where a hook manager is detected, and
shares a database another project already uses.

### `.pgsnap.toml`

`pgsnap git init` writes this at the top of the repository. It holds no password, so you can
commit it and your team gets the same setup:

```toml
# The database your app uses.
database = "shop"

# Names this project's branch databases, so projects sharing a server don't touch each other's.
project = "shop-7f3a"

# A dotenv file to read DATABASE_URL (or PGSNAP_URL) from.
env_file = ".env"

# Or the connection URL itself, without the password.
# url = "postgres://postgres@localhost:5432/shop"
```

Every pgsnap command run inside the project uses it, so `pgsnap save x` there needs no
`-d`. Two projects can't share one database by accident: `pgsnap git init` refuses when the
database already has another project's branches, and pruning only touches this project's.

### Hook managers

An existing `post-checkout` hook keeps working: pgsnap moves it to
`post-checkout.pre-pgsnap` and runs it after its own, and `pgsnap git off` puts it back.
[husky](https://typicode.github.io/husky/) and [lefthook](https://lefthook.dev) rewrite
their hooks, so `pgsnap git init` prints the line to add instead:

```bash
# .husky/post-checkout
pgsnap git hook post-checkout "$@"
```

```yaml
# lefthook.yml
post-checkout:
  commands:
    pgsnap:
      run: pgsnap git hook post-checkout {1} {2} {3}
```

## Connecting

pgsnap takes the server from the first of these that is set:

1. `--url`
2. `$PGSNAP_URL`
3. `url` in `.pgsnap.toml`, then `PGSNAP_URL` or `DATABASE_URL` from its `env_file`
4. `$DATABASE_URL`
5. the standard `PGHOST`, `PGPORT`, `PGUSER`, `PGPASSWORD`, `PGDATABASE` variables and
   `~/.pgpass`

It takes the database from the first of: `-d`, the database in `--url`, `$PGSNAP_DB`,
`database` in `.pgsnap.toml`, the database in the URL.

The project's file comes before `$DATABASE_URL` because a shell often still has the one from
the last project you worked on.

URLs from other tools work as they are. App-only options such as Prisma's `?schema=` or
`connection_limit=` are ignored, and these spellings are accepted:

- `postgresql+psycopg://` and `postgresql+asyncpg://` (SQLAlchemy)
- `postgis://` and `pgsql://` (dj-database-url)
- `jdbc:postgresql://...?user=...&password=...`

Recipes:

```bash
# Postgres.app or Homebrew: your macOS user, no password
pgsnap -d myapp_development save clean

# Docker Compose, Sail, Aspire: use the port published on localhost, not the service name
export PGSNAP_URL=postgres://sail:password@localhost:5432/laravel

# One database per project, with direnv: put this in .envrc
export PGSNAP_DB=myapp_development

# .NET connection string Host=localhost;Database=shop;Username=app;Password=pw
export PGSNAP_URL=postgres://app:pw@localhost:5432/shop
```

pgsnap refuses to change a server that isn't on this machine (localhost, a loopback
address, a Unix socket, `host.docker.internal`), because it ends every session on the
database it works on. If you really mean a remote development server, pass
`--allow-remote` or set `PGSNAP_ALLOW_REMOTE=1`.

## How it works

- **A snapshot is a database.** `pgsnap save x` runs
  `CREATE DATABASE "pgsnap_shop__x" TEMPLATE "shop"`. Snapshots are marked
  `ALLOW_CONNECTIONS false`, so nothing changes them by accident.
- **No state files.** Each snapshot's metadata (source, name, time) is JSON in its
  database comment, so you can see your snapshots in any client.
- **Your database only changes in one transaction.** Copies are made beside it under a
  temporary name. Then a single transaction renames the databases into place, and only
  then is the replaced one dropped. If pgsnap is interrupted at any point, you have the old
  state or the new one, never something in between.
- **Short lockout.** Postgres won't copy a database while someone is connected to it.
  pgsnap blocks new connections and ends the existing ones, such as a running API's pool
  or an IDE. For a save, that lasts as long as the copy. For a restore, it lasts only for
  the renames.
- **Restore is undoable, one level deep.** The database you replace becomes
  `pre-restore`, replacing any earlier one. Restoring `pre-restore` swaps the two back.
- **One run at a time.** An advisory lock stops two pgsnap runs working on the same
  database. Postgres releases it if pgsnap dies.
- **Fast copies.** On Postgres 15+ pgsnap uses `STRATEGY FILE_COPY`, which copies data
  files directly instead of writing every block to the WAL.

## If something goes wrong

Ctrl-C (or SIGTERM) stops pgsnap at the next safe point and backs out completely.
Press it twice to quit immediately; then run:

```bash
pgsnap doctor        # report problems
pgsnap doctor --fix  # repair them
```

`doctor` finds:

- connections left blocked;
- unfinished temporary copies;
- a database that is missing while its `pre-restore` snapshot exists, which it renames back.

## Running apps during a restore

Apps connected to the database lose their connections and see errors for a moment. Most
reconnect on their own, but their caches still describe the old state. **Restart running
apps and workers after a restore.**

| Stack | What to expect |
|---|---|
| Rails | The schema cache and `db/schema.rb` may be newer than the database: restart `bin/dev`, run `git checkout db/schema.rb` or re-migrate. Jobs in Redis (Sidekiq) aren't rolled back, but jobs stored in Postgres (GoodJob, Solid Queue) are. |
| Laravel | A plain `queue:work` stops when it loses its connection (Horizon restarts it). Database-backed sessions, cache and jobs roll back with the data. |
| Django / SQLAlchemy | Persistent connections fail once: set `CONN_HEALTH_CHECKS = True` or `pool_pre_ping=True`. |
| Spring | Hibernate's pooled ID generator keeps handing out cached IDs, which then collide. Restart the app. Flyway's history rolls back with the data. |
| .NET | Npgsql caches types (`MapEnum`, PostGIS). Restart after restoring across a migration that changed them. A `Database.Migrate()` at startup will re-apply migrations you rolled back. |
| Node | A `pg` `Pool` without a `pool.on('error')` handler can crash the dev server when its idle clients are ended. |

Migration history tables (`schema_migrations`, `__EFMigrationsHistory`,
`flyway_schema_history`, `_prisma_migrations`, `alembic_version`) live in the database,
so they roll back with it and stay consistent.

## Requirements and caveats

- **Branches share one server-side database name**, so two worktrees of a repository can't
  run different branches against it at the same time. Each checkout ends the sessions on
  the database; apps reconnect to the new branch's data (see the restart notes above).
- Each parked branch takes as much disk as the database. `pgsnap git status` shows them.
- Postgres 14 or newer. CI runs against 14, 15, 16, 17 and 18.
- The role needs `CREATEDB` and must own the database, or be a superuser.
- To end sessions opened by another role (for example DataGrip connected as `postgres`),
  the role also needs superuser or `pg_signal_backend`.
- **For development databases.** Saving and restoring disconnects everyone from the
  database for a moment, and `FILE_COPY` triggers a checkpoint.
- Snapshots live on the same server and take the same disk space as the database.
  They are not backups. A container without a volume (Aspire's default,
  Testcontainers, a fresh `compose.yaml`) loses its snapshots with it.
- A restored database keeps its owner, comment and connection setting. Database-level
  settings (`ALTER DATABASE ... SET`) and `GRANT`s on the database object itself are not
  carried over by a named restore. Everything inside the database is.
- If your data lives in the `postgres` database itself, pass `-d postgres`. pgsnap then
  works from `template1`, which blocks `CREATE DATABASE` from other tools while it runs.

## Development

```bash
go test ./...                                            # unit tests
PGSNAP_TEST_URL=postgres://postgres:postgres@localhost:5432/postgres \
  go test ./...                                          # + integration tests
```

The integration tests create and drop their own uniquely named databases. They inject a
failure at every step of save, restore, undo and branch switches, and check that nothing is
lost. One test builds pgsnap and drives real `git checkout`s through the hook.

## License

MIT
