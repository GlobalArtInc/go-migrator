# go-migrator

SQL migrations for Go services that were node services first. The Go twin of
[rust-migrator](https://github.com/GlobalArtInc/rust-migrator): same file
convention, same ledger, same commands, same behaviour against the same
database.

The `.up.sql` / `.down.sql` files travel inside the binary or come off a mount,
and the ledger stays the table TypeORM wrote — the rows a rewritten service finds
in production are the rows it keeps.

```
go get github.com/GlobalArtInc/go-migrator
```

## In a service

```go
//go:embed migrations/*.sql
var files embed.FS

var migrations = sqlmig.Embed(files, "migrations")

if _, err := migrations.Apply(ctx, db); err != nil {
    return err
}
```

Replicas start together and each of them applies what is missing. They take one
advisory lock, so the first one through does the work and the rest wait and then
find nothing left to do. A migration that fails takes the start with it: a
service against a half-built schema answers wrongly rather than not at all.

The lock is a session lock on a connection of its own, not a transaction lock.
A transaction would do for the lock, but it also holds a snapshot open, and
`CREATE INDEX CONCURRENTLY` waits for every transaction older than itself before
it will build — so the one migration that most needs to run outside a
transaction would wait on the very lock that is letting it run.

## As an image

`globalartltd/sqlmig-go` carries no schema of its own: the files come off a
mount, so one tag runs every database. This is what a job uses.

```yaml
jobs:
  migrate:
    image: globalartltd/sqlmig-go:latest
    args: ["up"]
    env:
      MIGRATIONS_DIR: /migrations       # where the pairs are mounted
      MIGRATIONS_TABLE: migrations      # the ledger
    envFrom:
    - secret: app-env                   # DB_HOST, DB_USER, DB_PASS, DB_NAME, ...
```

`DATABASE_URL` is read whole if it is set. Otherwise the pieces: `DB_HOST`,
`DB_PORT` (5432), `DB_USER`, `DB_PASS` or `DB_PASSWORD`, `DB_NAME` or
`DB_DATABASE`, and optionally `DB_SCHEMA` and `DB_SSL_MODE` — both spellings of
the two that differ between our services are read, so the same job definition
works against any of them.

`DB_SCHEMA` is created if it is not there. A schema-scoped service is the one
case where there may be nothing to put the ledger in yet.

What our own services do is ship the schema as an image of its own — busybox with
the `.sql` files in it, a couple of megabytes — and copy it out in an init
container:

```dockerfile
# Dockerfile.migrations, in the application's repository
FROM busybox:stable
COPY internal/db/migrations/ /migrations/
```

```yaml
initContainers:
- name: schema
  image: registry/app:migrations-<tag>
  command: ["sh", "-c", "cp -a /migrations/. /shared/"]
  volumeMounts:
  - name: migrations
    mountPath: /shared
volumeMounts:
- name: migrations
  mountPath: /migrations
volumes:
- name: migrations
  emptyDir: {}
```

## Commands

```
sqlmig status                  what the binary carries and what the database has
sqlmig up [--to NAME]          apply everything pending, or stop after NAME
sqlmig down [--steps N]        take the last migration back, or the last N
sqlmig mark [NAME]             record as applied without running it
sqlmig mark --to NAME          the same, up to and including NAME
sqlmig unmark NAME             drop the ledger row without running the down
sqlmig verify                  report files edited after the database ran them
sqlmig create SLUG             write a new pair into the checkout

sqlmig up --dry-run            log the sql instead of running it
```

Everything it has to say goes through `log/slog`, including what went wrong — a
job's output is read by a machine, and one plain line in the middle of a stream
of json is a line nobody sees. Only `help` writes plainly, because nothing but a
person ever asks for it.

## The files

```
migrations/
  1748693000572-init.up.sql
  1748693000572-init.down.sql
  1787184000000-AddBillingPlan.up.sql
  1787184000000-AddBillingPlan.down.sql
```

`<timestamp>-<slug>`, applied oldest first. The ledger holds the name of the
class TypeORM generated, so the slug is read back into one: every dash-separated
part gets a capital and nothing else is touched. `workspace-member` and
`WorkspaceMember` both become `WorkspaceMember1748693000572`, which is the name
already sitting in the table.

Two files stamped in the same millisecond keep one order between them, by name,
which is the order the directory listing gave TypeORM. Two files that resolve to
the same name are refused: the ledger could not tell them apart.

### Outside a transaction

A file may ask to run on its own, for `CREATE INDEX CONCURRENTLY` and its like:

```sql
-- migrator:no-transaction
CREATE INDEX CONCURRENTLY IF NOT EXISTS "IDX_player_stat_player" ON "player_stat" ("player_id");
```

Everything else runs in a transaction of its own, the way TypeORM ran them.

## A schema that already has the change

`mark` records a migration as applied without running it — for a database
somebody built by hand, or one where the history was lost while the rows stayed.

```sh
sqlmig status
sqlmig mark --to Db211726134867498
sqlmig up
```

`status` also lists what the ledger holds that the build does not, which is how
an older service still running, or a migration deleted after it had been
applied, becomes visible.

## Drift

Every migration this tool applies is checksummed into `<table>_checksum`, and
`verify` reports files edited after the database ran them. Migrations applied
before this tool existed carry no checksum and are reported as such, not as a
failure.

## Tests

The live tests need a database they may own outright:

```sh
docker run --rm -d -p 5433:5432 -e POSTGRES_PASSWORD=postgres --name sqlmig-test postgres:17
SQLMIG_TEST_DATABASE_URL=postgres://postgres:postgres@localhost:5433/postgres go test ./...
```

Without the variable they pass without touching anything.
