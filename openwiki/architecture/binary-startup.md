---
type: architecture
title: Binary startup, config and the owner-setup gate
description: The path archie takes from flag parsing to serving requests, why nothing operational starts until owner setup commits, how boot steps retry instead of exiting, and how the process shuts down.
tags: [startup, configuration, health, lifecycle, single-binary]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:22:33.826Z
sources:
  - id: openwiki-source-06cf4c2a29e472e38e3b264a
    resource: repo://cmd/archie/main.go
  - id: openwiki-source-e55a97cb2e3d92d3ceabb86f
    resource: repo://internal/app/archie/api.go
  - id: openwiki-source-ed69f7e26c2a593e63e9ee2c
    resource: repo://internal/app/archie/config.go
  - id: openwiki-source-caf32fbfff7f35ca52bd1a12
    resource: repo://internal/app/archie/gate.go
  - id: openwiki-source-6ccba771b07c3cf9240e43b2
    resource: repo://internal/app/archie/operations.go
  - id: openwiki-source-7f0b7dbb8f4fcacfc20e4c57
    resource: repo://internal/app/archie/run.go
  - id: openwiki-source-317684f210311a978190ea67
    resource: repo://internal/platform/health/health.go
  - id: openwiki-source-305742fab0ebb92bbe38b640
    resource: repo://modules/system/system.go
generated: { by: "pi", at: "2026-12-07T07:22:33.826Z" }
---

# Binary startup, config and the owner-setup gate

`cmd/archie` does two things: parse flags, and call the composition root in
`internal/app/archie`. Every flag it reads is a path or a subcommand, never
behaviour, because behaviour lives in the config file or in the control plane.

## Entrypoints

Running with no subcommand boots the server. The rest are one-shot commands:

| Command | What it does |
| --- | --- |
| *(none)* | `archie.Run`, serve until the context ends |
| `migrate` | Apply migrations and runtime grants, then exit |
| `bootstrap` | Idempotently provision the initial owner and SSO settings |
| `rekey` | Rotate age sealing identities in one transaction |
| `bundle` | Validate, export, diff or apply promotion bundles |
| `catalogue` | Generate keys or mirror extension catalogues offline |
| `openapi` | Print the API document, no database needed |
| `runner` | Run a remote runner that executes judged actions on this host |
| `agent` | Run a sandboxed agent, started inside a sandbox rather than by hand |

`openapi` is worth noting: it prints `archie.Document()`, which builds the same
routes on modules with nothing behind them. The published API document is
therefore produced by the registrations the server actually uses, not by a
second description that can drift.

## Config is bootstrap only

The config file is explicitly *not* the settings store. Its own doc comment says
it holds "only what the binary needs before it can reach its database.
Everything else is a setting in the control plane." That is the rule behind the
project's "a setting reachable only through a file or a flag is a defect": if a
value can be read after the database is open, it belongs to a module's settings,
not to this file.

`LoadConfig` decodes TOML, then layers environment overrides on top, then
resolves and validates:

| Field | Rule |
| --- | --- |
| `listen` | Required; defaults to `127.0.0.1:8080` |
| `database.url` | Required |
| `database.owner_url` | Optional; when set it must name a different role from `url` |
| `age_identity` | Required; seals the credentials Archie keeps |
| `admin_token_sha256` | Must be a hex SHA-256; the token itself is never stored |
| `state_dir` | Defaults to `${XDG_DATA_HOME:-~/.local/share}/archie`, must be absolute |
| `shutdown_grace` | Positive duration, default 30s |
| `catalogue.location` / `public_key` | Set together or not at all |
| `catalogue.username` / `password` | Set together or not at all |
| `sandbox.openshell.cert_file` / `key_file` | Set together or not at all |
| `secret_engines.age.file` / `identity_file` | Set together or not at all |

Validation collects every problem and returns them joined, so a bad config
reports all of its faults in one run rather than one per restart.

## The boot sequence

```
Run
 ├─ telemetry.Setup
 ├─ open the database
 ├─ prepareDatabase        migrate (owner role) or verify schema; retry on failure
 │    ├─ memory.Reconcile       finish the record of a committed deletion
 │    └─ memory.ReapplyDeletions apply that record to whatever database is here
 ├─ wire                  build every module, register routes on a gate-held mux
 ├─ configureSandbox
 ├─ activate (goroutine)  wait for owner setup, start operations, open the gate
 └─ serve + metrics        block until EOF; then drain and shut down
```

### prepareDatabase

Two modes, decided by whether `database.owner_url` is set:

- **Set.** `pg.Migrate` applies the ordered series as the owner role and grants
  the runtime role DML on the module schemas.
- **Not set.** `pg.VerifySchema` checks the schema is already current, for a
  deployment where `archie migrate` runs out of band.

Either way the step is wrapped in `retryStartup`, which retries with a delay
doubling from 100ms to a 5-second ceiling. A brief database outage at boot is
therefore a delay, not a crash. This is the same rule the project states as an
invariant: a service reports a missing dependency as unhealthy and retries it,
and that is never a reason to exit.

The deletion record is reconciled **before anything serves**, and in a specific
order:

1. `memory.Reconcile` completes a deletion whose entry did not land. The
   database is the authority on what was deleted; the record outside it is what a
   restore can apply again.
2. `memory.ReapplyDeletions` applies the record to whatever database is now
   present.

The second step is the one that matters after a restore. A restore that replaced
the database and then failed to apply the record leaves the notes it recorded
behind, and those are exactly the ones nobody may see again.

### wire, and what the gate holds

`wire` builds every module and registers their routes on a `*http.ServeMux` that
the gate owns. Its own comment is precise: "Nothing operational starts here."

`binary` holds the pieces `Run` needs to serve and to know what waits for setup:
the database, connectors, the gate, the served handler, governance, and
`operations`.

### activate, and the gate

The gate is the whole of Archie's "not set up yet" behaviour, and it is a router
rather than a flag:

- While closed, only two routes pass: `GET|HEAD /api/auth/status` and
  `POST /api/auth/setup`. Everything else gets a 404 **before the handler runs**,
  whatever credential the request carries.
- `setupSurface` decides from the method too, so a setup path called with the
  wrong method never reaches a handler.
- Whether setup is required comes from durable state only
  (`governance.AccountSetupRequired`). Nothing a request carries can answer it.

`activate` then:

1. Polls the setup lookup, retrying on failure. A failed read cannot rule setup
   out, so it is retried rather than trusted. If a setup commits in this process
   while the reads are failing, that is enough to proceed: an owner exists
   whatever the database can answer.
2. If setup is still required, waits on the `SetupDone()` channel.
3. Runs `operations.Start` under `retryStartup`, reporting the failing stage
   through the gate's `stall`.
4. Calls `publish`, opening the gate, and logs that it is serving operations.

`publish` is called once, after everything operations need has started, so a
half-wired API is never served. The gate also registers itself as a readiness
check named `setup`, which is why an instance waiting for its owner reports "not
ready" with the blocking stage named, rather than appearing to have crashed.
The stage strings deliberately carry no host, role or table names; those go to
the log.

### operations.Start

`Start` brings up the parts that do work, in dependency order: the role policies
and access chain, the workflows that ship with the binary, the connectors, then
the loops. Its retryability is a designed property, not luck: every step that
can fail runs before a connector launches, and `connectors.Module.Start` fails
only while reading accepted connectors, so an error means nothing is running and
a retry cannot launch a connector or a loop twice.

The loops it supervises are the run engine, event dispatch and schedules,
deliveries, proposals, chat, the deletion-record retry and audit retention. It
also starts a listener on Postgres notifications, which wakes the queues when
*another instance* commits work; a single instance gains nothing from it because
its own producers already wake its own workers.

`installStarter` installs the workflow that ships with the binary and belongs to
the organisation, which is why it has to wait for setup to have created one.

## Serving, health and shutdown

`serveSurface` mounts the health probes and puts the gate at `/`:

| Route | Meaning |
| --- | --- |
| `GET /healthz` | Liveness only, always `ok` |
| `GET /startupz` | Startup checks, such as the database |
| `GET /readyz` | Operational readiness, including the `setup` check and connectors |

`serve` listens on the configured address with a 10-second `ReadHeaderTimeout`
and a `BaseContext` derived from the process context, so request-scoped work
carries the same cancellation as the process. On shutdown it:

1. Sets the draining flag.
2. Calls `server.Shutdown` under a context derived with
   `context.WithoutCancel(ctx)` and bounded by `shutdown_grace`.
3. Logs that it stopped.

`context.WithoutCancel` appears at every shutdown site on purpose: the process
context is already cancelled when shutdown begins, so a cleanup that inherited it
would be cancelled instantly and clean up nothing.

Metrics are a separate listener on `metrics_listen`, serving only
`GET /metrics`, which is why an internal scrape port can be exposed without
exposing the API.

### What the binary will say about itself

`modules/system` serves `GET /api/system/bootstrap` for an instance
administrator, and it deliberately answers with only three facts: whether a
bootstrap admin token is in force, whether its hash comes from the config file or
from a rotation in the control plane, and whether credentials can be sealed. The
bind address, the database host and any part of the token hash are not served,
because they are the process's own business and only two of them were ever the
response's to give. `POST /api/system/admin-token` is where the rotation that
changes that answer happens.

`binary.close` unwinds in reverse dependency order: tool endpoints, the sandbox
host, connectors, then the database. `Run` flushes telemetry on the way out and
waits for every loop `Start` began before letting the caller close connectors and
the database.

## Why it is shaped this way

A second instance started against a database with no owner waits behind the gate
rather than racing the first one to create an owner. Nothing is served until the
schema is verified, the deletion record is applied, and the owner exists, so
"up" means "ready to do the right thing", not "the process started".

## Where to look

<!-- openwiki: broken internal link [/data/postgres.md] link "/data/postgres.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [PostgreSQL: one migration series, schema ownership and sealed secrets](/data/postgres.md)
  for what `prepareDatabase` is actually applying.
<!-- openwiki: broken internal link [/architecture/http-api.md] link "/architecture/http-api.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [The HTTP API, authentication and streaming](/architecture/http-api.md) for
  what the gate is holding back.
<!-- openwiki: broken internal link [/operations/deployment.md] link "/operations/deployment.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Deployment, releases and telemetry](/operations/deployment.md) for how the
  binary reaches a host and what an operator scrapes from it.
