---
type: data
title: PostgreSQL, migrations and sealed secrets
description: How the binary opens its one Postgres pool, applies one ordered migration series as the owner role under an advisory lock and grants the runtime role DML only, why the deletion record lives outside the database, and how credentials are sealed at rest.
tags: [postgres, migrations, schema, privileges, sealing, deletions]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-ed69f7e26c2a593e63e9ee2c
    resource: repo://internal/app/archie/config.go
  - id: openwiki-source-7f0b7dbb8f4fcacfc20e4c57
    resource: repo://internal/app/archie/run.go
  - id: openwiki-source-a18616e90fc11ff249dde497
    resource: repo://internal/infrastructure/postgres/sqlc.yaml
  - id: openwiki-source-a7e96755edc72c96b34290ea
    resource: repo://internal/platform/deletions/deletions.go
  - id: openwiki-source-c7f7b1f689598b17bcc11bb3
    resource: repo://internal/platform/pg/migrations/00034_judgement_basic_policy.sql
  - id: openwiki-source-55630138f4d44a5b50adb886
    resource: repo://internal/platform/pg/migrations/README.md
  - id: openwiki-source-d2e0a378874f545ebfc3930d
    resource: repo://internal/platform/pg/pg.go
  - id: openwiki-source-2c11fa7bdc4eeb28c766eb71
    resource: repo://internal/platform/seal/seal.go
  - id: openwiki-source-b1cab0ae5cf695751ca1c1f1
    resource: repo://modules/connectors/credentials.go
  - id: openwiki-source-84bf33f849f2a7d08e3c094c
    resource: repo://Taskfile.yml
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# PostgreSQL, migrations and sealed secrets

Archie keeps everything durable in Postgres except two things: the age identity
that opens sealed credentials, and the record of deletions. Both have to live
outside the database for the same reason, and the reason is restore.

## One pool, with rules that keep it from deadlocking

`internal/platform/pg` opens the runtime connection and caps the pool at 30 open
and 10 idle connections, with a 30-minute lifetime and 5-minute idle time. The
cap is not arbitrary politeness: Postgres serves 100 connections by default and
reserves some for superusers, so an uncapped `database/sql` pool opens one per
concurrent query and a burst of webhooks and runs fails outright once the server
refuses more.

The package states four rules next to the limits, and they are the interesting
part:

1. **No open transaction, `Conn` or row cursor across a network call** - no model
   call, connector send, NATS request or extension RPC while holding a
   connection.
2. **Inside a transaction, use only that transaction.**
3. **No connection held for a long-lived job.** `ClaimServe` and the migration
   lock each hold one for their whole run, deliberately and in isolation.
4. **A recurring job takes a connection per tick and holds none between ticks.**

A pool deadlocks when every connection is held by a goroutine waiting for a
second one, so those four rules are what keep the cap safe rather than harmful.

Every connection also reports `application_name = archie`, overriding whatever
the URL carried, so the pool can be counted in `pg_stat_activity` when checking
against the cap.

## One ordered migration series

The migrations are embedded in the binary and live in
`internal/platform/pg/migrations`. `migrations/README.md` states the shape:

> One ordered series for the whole binary, applied once at boot by the owner role
> under an advisory lock. Each module's schema starts from one baseline file,
> `NNNNN_<module>.sql`. Until the first release, change a module's schema by
> editing its baseline and recreating the database. After the first release, add
> a file named `NNNNN_<module>_<change>.sql` and never edit one that has shipped.

So `00001_governance.sql` through `00012_proposals.sql` create the module schemas
(`CREATE SCHEMA governance` and so on), and later numbers are named for the
module and the change: `00030_events_subject_key.sql`,
`00032_governance_run_concurrency.sql`, `00034_judgement_basic_policy.sql`.

`Migrate` does two things under **one** advisory lock:

```
lockMigrate (pg_advisory_lock over "archie.migrate.owner")
  ├─ goose provider Up           apply the embedded series
  └─ grantRuntime                grant the runtime role on each schema
release
```

Both steps need the lock, and the comment says why: granting on the same object
from two sessions fails with `tuple concurrently updated`, so the grants are as
much a serialised operation as the migrations. Two instances starting together
therefore take turns; the second finds the migrations applied and the grants in
place.

The lock is taken on a **dedicated connection**, because `pg_advisory_lock` is
session-scoped and releasing it through the pool would leave the migrations
unguarded.

### The runtime role gets DML, never DDL

`grantRuntime` gives the runtime role `USAGE` on each schema, DML on its tables,
and `USAGE, SELECT` on its sequences. The sequence grant is there for a specific
reason: a table keyed by a serial draws from a sequence, which is its own grant,
so without it a module's insert fails on a permission it otherwise appears to
have.

Two special cases:

- **The `audit` schema is append-only.** Its privileges are `SELECT, INSERT`, so
  the runtime role can never update or delete an audit row. The append-only rule
  is a grant rather than a convention.
- **`public.goose_db_version` is readable** by the runtime role, so a serving
  process can verify its own schema version.

`VerifySchema` is the serving path when the binary has no DDL credentials: it
compares the embedded migration versions with `goose_db_version` and refuses to
serve, naming the next missing version, rather than running against a schema that
is behind. The error tells the operator to run `archie migrate`.

### The schema list is declared once

The composition root holds the list the runtime role is granted on:

```go
var schemas = []string{"runs", "connectors", "events", "governance",
  "deliveries", "judgement", "approvals", "memory", "alerts", "proposals",
  "chat", "audit", "runners"}
```

A module added without a line here fails its first query for want of a grant,
which is a better failure than a half-working module.

### The serve lock

A separate advisory lock guards serving against restore. Every serving process
claims `archie.serve.owner` **shared** for as long as it serves; a restore takes
it exclusively. A process therefore never starts on a database another process is
restoring, and several may serve at once. `ServeLockName` is one constant because
a serving process and a restore naming different locks would exclude nothing.

## The legacy series

`internal/infrastructure/postgres` still holds the old services' schema: 76
numbered migrations (starting with `0001_state_store.sql`, which documents its
SQLite translations and why each exists), a `queries/` directory, and `sqlc.yaml`
generating `postgresdb` with `pgx/v5`.

That series is the multi-service schema, and it is a *separate* directory from the
new one on purpose: the new binary owns one series, and the old services own
theirs until they are deleted. `sqlc.yaml` carries two decisions worth knowing:
`emit_empty_slices: false`, because the store's list methods return `nil` for an
empty result and its callers test that, and a `timestamptz` override to
`time.Time`, because the domain carries timestamps as `time.Time` and `pgtype`
would put a `.Time` unwrap at every mapping site.

`task db:generate` writes the generated code and `task db:check` regenerates it
and rejects uncommitted differences, so the committed output is always current.

## The two things kept outside the database

### The deletion record

`internal/platform/deletions` explains itself in its first paragraph:

> A restore replaces every row with the snapshot's, so a record that lives only in
> the database cannot stop it bringing back what was deleted later. Deletions are
> appended to a file under the state directory, which a restore does not
> overwrite, and applied again once the snapshot is in place.

At boot, `prepareDatabase` reconciles before anything serves: it completes the
record of a deletion whose entry did not land (the database is the authority on
what was deleted), then applies the record to whatever database is now present.
The second step is what makes a restore safe. A restore that replaced the
database and then failed to apply the record leaves the notes it recorded behind,
and those are exactly the ones nobody may see again.

A retry loop finishes an incomplete record while the process serves, and a
failure leaves the instance unhealthy rather than silently forgetting.

### Sealed credentials

`internal/platform/seal` encrypts with age, and every sealed value is bound to a
**label naming where it is stored**:

> Each sealed value is bound to a label naming where it is stored, so a value
> copied into another row doesn't open there.

The label is part of the envelope and is compared on open, returning
`ErrWrongLabel` on a mismatch. Connectors builds it from the owner's scope, org
and person, plus the credential's name and kind. The consequence is that a
database dump alone does not yield credentials, and neither does copying a
ciphertext into a row you can read.

Backup recipients (`age1...`) can also open every sealed value, so an operator
who loses the primary identity still recovers. That is also why `age_identity` is
a required config field: losing it without a backup recipient loses the
credentials outright.

## Where to look

<!-- openwiki: broken internal link [/architecture/binary-startup.md] link "/architecture/binary-startup.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Binary startup, config and the owner-setup gate](/architecture/binary-startup.md)
  for where migrate-or-verify sits in the boot sequence and how it retries.
<!-- openwiki: broken internal link [/architecture/legacy-services.md] link "/architecture/legacy-services.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [The six services the single binary replaces](/architecture/legacy-services.md)
  for the tree the legacy series belongs to.
<!-- openwiki: broken internal link [/connectors/extensions.md] link "/connectors/extensions.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Extension packages, host functions and egress](/connectors/extensions.md) for
  what a sealed credential is used for.
