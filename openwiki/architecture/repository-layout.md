---
type: architecture
title: Repository layout and module boundaries
description: How the single binary is laid out, what a module looks like, which packages may import which, and how depguard turns those rules into a gate that fails rather than a convention that drifts.
tags: [layout, modules, boundaries, depguard, imports]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-3bea3530072bb2f5acdc3c30
    resource: repo://.golangci.yml
  - id: openwiki-source-a2371d6362e5db4bc834ad03
    resource: repo://CLAUDE.md
  - id: openwiki-source-7f0b7dbb8f4fcacfc20e4c57
    resource: repo://internal/app/archie/run.go
  - id: openwiki-source-d2e0a378874f545ebfc3930d
    resource: repo://internal/platform/pg/pg.go
  - id: openwiki-source-2c11fa7bdc4eeb28c766eb71
    resource: repo://internal/platform/seal/seal.go
  - id: openwiki-source-8f09a55f792623d3b0d3eee7
    resource: repo://modules/alerts/alerts.go
  - id: openwiki-source-d442cfec1474614c0af8be4d
    resource: repo://modules/alerts/api.go
  - id: openwiki-source-4e917f6148e625e3faf49092
    resource: repo://modules/connectors/sandbox/policy.go
  - id: openwiki-source-79e48bd7c933efad19f86458
    resource: repo://modules/deliveries/deliveries.go
  - id: openwiki-source-19448e462f0495f2a0d362a7
    resource: repo://modules/events/events.go
  - id: openwiki-source-38e2f32d8a6c531072fd767e
    resource: repo://modules/judgement/internal/guards/guard/guard.go
  - id: openwiki-source-320eb3e5e1e2955873ff20e3
    resource: repo://modules/proposals/artefacts/artefacts.go
  - id: openwiki-source-590f3a35c4eb4b1dd2a59844
    resource: repo://modules/proposals/proposals.go
  - id: openwiki-source-07aa3ced7e4351fef6426bf3
    resource: repo://modules/runs/runs.go
  - id: openwiki-source-8c033b05ab2bac556530c2f7
    resource: repo://modules/runs/sandbox_agent.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# Repository layout and module boundaries

## The top level

```
cmd/archie              the one command: parse flags, call internal/app/archie
internal/app/archie     the composition root
internal/platform/      the few leaf packages every module may use
modules/                one directory per domain module
proto/                  Buf schemas for the extension contracts
internal/contracts/     their generated Go
api/openapi.yaml        the generated API document
deployments/            config templates, Compose, Helm, deploy script
e2e/                    the tagged scenario runner
docs/                   guides, PRDs, security and enterprise notes
```

`internal/` also still holds the orphaned multi-service tree; see
<!-- openwiki: broken internal link [/architecture/legacy-services.md] link "/architecture/legacy-services.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
[The six services the single binary replaces](/architecture/legacy-services.md).
By size the split is stark: about 100k lines in `modules/`, 7k in
`internal/platform/`, and about 200k of legacy code still compiling under
`internal/`.

## What a module is

A module is one directory under `modules/` with the same shape every time:

| File | Contents |
| --- | --- |
| `<name>.go` | The package doc comment and the `Module` type with `NewModule` |
| `api.go` | The HTTP operations, registered in a `Register(api huma.API)` method |
| other top-level `.go` | The module's behaviour, split by concern rather than by layer |
| `internal/` | What only this module may import, chiefly `internal/store` |
| `internal/store` | The SQL and the row types, sharing the module's schema |

Constructors take the same three arguments in the same order, which is why the
composition root reads as a list rather than an argument puzzle:

```go
func NewModule(db *sqlx.DB, log *slog.Logger, orgID string) *Module
```

Modules with more collaborators take them as extra parameters or through
`Use…` methods, and the engine (`runs.New`) takes an `Options` struct because its
tuning is genuinely optional.

The package doc comment on `<name>.go` is the module's contract in prose, and it
is written as behaviour rather than as a directory listing. `modules/runs` says
it is "Archie's durable run engine … every write is fenced by the worker's
lease"; `modules/deliveries` says it "holds no approval state: approvals own the
request and its answer". Those sentences are what let a reader decide whether a
change belongs in the module at all.

## Two kinds of shared package

Modules reach each other through **API packages**, never through another
module's `internal/`. There is no production import of a peer's
`internal/...` anywhere in `modules/`; the only such imports are a module's own
tests importing its own store.

Some shared surfaces are their own package rather than the module root, and that
is deliberate:

- `modules/proposals/artefacts` is "the proposals module's shared store API for
  every artefact Archie writes". `modules/runs` and `modules/events` both import
  it.
- `modules/connectors/sandbox` is imported by `modules/runs`.

This is what keeps the graph acyclic. `modules/proposals` imports
`modules/events`, and `modules/events` needs the artefact store, so the artefact
store cannot live in the `proposals` package itself. The measured graph is a DAG
with `governance` and `audit` at the bottom and `chat` at the top.

```
chat ─┬─ approvals, audit, connectors, deliveries, events, governance, judgement, memory, runs
runs ─┼─ approvals, audit, connectors, deliveries, governance, judgement, memory, proposals/artefacts
events ┼─ alerts, approvals, audit, connectors, governance, proposals/artefacts, runs
judgement ── audit, connectors, governance
audit, governance ── (leaves)
```

## `internal/platform`: what every module may use

Sixteen leaf packages, none of which imports a module:

| Package | What it is for |
| --- | --- |
| `auditjson` | Store the exact request and response of a call for audit |
| `buildinfo` | The release version stamped into the binary |
| `deletions` | Record deletions outside the database so a restore can reapply them |
| `health` | Liveness, startup and readiness checks |
| `httpapi` | The Huma API, access declarations and list filters |
| `httpjson` | JSON bodies for the routes outside the API |
| `hub` | Fan notifications out to live subscribers |
| `modelexchange` | Record a model call's HTTP request and response |
| `notify` | Wake workers in other processes |
| `pg` | Open Postgres and apply the one ordered migration series |
| `prompts` | Every instruction the binary sends to a model, one file each |
| `redact` | Redaction of secret-shaped values |
| `sandboxagent` | The process a sandboxed agent step runs inside |
| `seal` | Encrypt credentials at rest with age |
| `stableid` | The stable-identifier shape shared by plugin boundaries |
| `telemetry` | Tracing, trace-correlated logs, metrics |

The list is short on purpose. A package earns a place here only if every module
could reasonably need it and it needs nothing back.

## The boundaries as a gate

`.golangci.yml` turns the architecture into something that fails a build. Four
depguard rules matter:

**`single-binary`** covers `cmd/archie`, `internal/app/archie`,
`internal/platform/*` and `modules/*`. It allows only those two roots and denies
everything else under `internal/`:

> legacy code; only internal/platform is shared with modules

It also denies `github.com/nats-io`:

> the single binary has no message bus

That second denial is the one that keeps the new architecture from quietly
growing a message bus again. Any code needing to hand work to another process
has to do it through Postgres or the modules' own queues.

**`compiled-guards`** is the tightest rule in the file. Files under
`modules/judgement/internal/guards/` (except the `guard` package itself and
tests) run in strict list mode and may import exactly: the standard library, the
`guard` package, and `github.com/google/uuid`. Nothing else. `guard`'s own doc
comment says why: "a guard reaches no database, no other module's API and no
network except through the lookups it is constructed with." The rule makes that
a compile error rather than a review comment.

**`shared`** covers `internal/app/servicekit` and denies it any service package,
so the legacy services' shared helpers cannot pull a whole service in behind
them.

**The four service rules** (`gateway-service`, `state-store-service`,
`dashboard-service`, `messaging-service`) prevent one legacy service from
importing another, which is what made them separately deployable. They are now
historical, but they still bind the orphaned code that remains.

```mermaid
flowchart TD
  cmd[cmd/archie] --> app[internal/app/archie]
  app --> platform[internal/platform/*]
  app --> modules[modules/*]
  modules --> platform
  modules -. denied .-> legacy[internal/* legacy]
  cmd -. denied .-> legacy
  modules -. denied .-> nats[nats-io]
```

## Schema ownership

Each module owns its tables, and its schema is named after it. The runtime role
receives DML on exactly the schemas the composition root lists:

```go
var schemas = []string{"runs", "connectors", "events", "governance",
  "deliveries", "judgement", "approvals", "memory", "alerts", "proposals",
  "chat", "audit", "runners"}
```

Adding a module means adding its schema there, its baseline in the migration
series, and its `NewModule` call in `wire`. Forgetting one is visible
immediately: the module's queries fail for lack of a grant rather than
half-working.

## Where to look

<!-- openwiki: broken internal link [/quality/gate-and-tests.md] link "/quality/gate-and-tests.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [The quality gate and the test strategy](/quality/gate-and-tests.md) for the
  rest of `.golangci.yml` and what `task check` runs.
<!-- openwiki: broken internal link [/architecture/legacy-services.md] link "/architecture/legacy-services.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [The six services the single binary replaces](/architecture/legacy-services.md)
  for what the denied `internal/*` tree still contains.
<!-- openwiki: broken internal link [/data/postgres.md] link "/data/postgres.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [PostgreSQL: one migration series, schema ownership and sealed secrets](/data/postgres.md)
  for how those schemas are created and granted.
