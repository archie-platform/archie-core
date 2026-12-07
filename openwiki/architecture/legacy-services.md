---
type: "Reference"
title: "The six services the single binary replaces"
openwiki_generated: true
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-4d1d392666be6dfdd7a91a2e
    resource: repo://.github/workflows/release.yml
  - id: openwiki-source-3bea3530072bb2f5acdc3c30
    resource: repo://.golangci.yml
  - id: openwiki-source-a2371d6362e5db4bc834ad03
    resource: repo://CLAUDE.md
  - id: openwiki-source-06cf4c2a29e472e38e3b264a
    resource: repo://cmd/archie/main.go
  - id: openwiki-source-21589ea8bad9fb6f34851037
    resource: repo://deployments/archie/deploy.sh
  - id: openwiki-source-fb1f5ab4e946e2bf6b186657
    resource: repo://deployments/dev.toml
  - id: openwiki-source-56ede504ef3a7b4055e593b9
    resource: repo://deployments/docker-nats-stack.toml
  - id: openwiki-source-b8c553de39e2123a63413a47
    resource: repo://deployments/helm/archie/templates/job-migrate.yaml
  - id: openwiki-source-8b065e6643ec65ab5e69713b
    resource: repo://deployments/helm/archie/templates/statefulset.yaml
  - id: openwiki-source-bf93644377f1d371cf6cce4e
    resource: repo://Dockerfile.archie
  - id: openwiki-source-9d6a315bab3aa4a4c0c040d3
    resource: repo://docs/security/authorization.md
  - id: openwiki-source-507ab121fb6af6a523672219
    resource: repo://internal/app/agentworker/worker.go
  - id: openwiki-source-ba4ce000e708d32f5952158e
    resource: repo://internal/app/archied/readiness.go
  - id: openwiki-source-e9cbf0c234a701b80c8f13b2
    resource: repo://internal/app/archiegateway/gateway.go
  - id: openwiki-source-c41dea5dd1b1eb6010acddbe
    resource: repo://internal/app/statestore/server.go
  - id: openwiki-source-3ef2c9c85c40bd0687f8fe27
    resource: repo://internal/infrastructure/gatewayrpc/auth.go
  - id: openwiki-source-81c9ca93c133afc351a5cad3
    resource: repo://internal/webui/api_setup.go
  - id: openwiki-source-daf70c189039d3bbdc74e558
    resource: repo://proto/README.md
  - id: openwiki-source-0855ef72525d11d38976a927
    resource: repo://release.json
  - id: openwiki-source-84bf33f849f2a7d08e3c094c
    resource: repo://Taskfile.yml
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---


# The six services the single binary replaces

Archie used to ship six binaries. `main` is now one binary, `archie`, built from
`cmd/archie`, and the old services are being deleted slice by slice. This page
records what is actually still in the tree, because the difference between
"designed" and "present" matters when deciding what a change may touch.

## What the tree contains today

```
cmd/archie               the only command
internal/app/archie      its composition root
internal/platform/*      the leaf packages it may share
modules/*                the new modules

internal/app/archied          ┐
internal/app/statestore       │ orphaned service composition roots
internal/app/archiegateway    │
internal/app/archiemessaging  │
internal/app/archieui         │
internal/app/agentworker      ┘
internal/app/servicekit       shared by those services
internal/{daemon,webui,gateway,domain,infrastructure,...}          orphaned packages
internal/contracts/*          generated protobuf and gRPC stubs
proto/<service>/v1            their source schemas
```

`go build ./...` succeeds, which is the trap: the orphaned packages still
compile. They compile because nothing in the shipped binary imports them.
`go list -deps ./cmd/archie` resolves exactly nineteen packages under
`internal/`, every one of them `internal/platform/*` or
`internal/app/archie`. Nothing else in `internal/` is reachable from the binary.

## The command entrypoints are gone

Commit `cb31075b6`, "chore: remove legacy command entrypoints", deleted the
`cmd/` mains for `archied`, `archie-agent`, `archie-gateway`,
`archie-messaging`, `archie-state-store` and `archie-ui`, along with the
`.git-askpass` helper and the agent-net profile Dockerfile.

What it did not remove is everything those mains called. The result is a large
body of compilable code with no entrypoint.

## Where to find the services

| Old binary | Composition root | Packages it owns |
| --- | --- | --- |
| `archied` | `internal/app/archied` | `internal/daemon`, `internal/container`, `internal/agentexec`, `internal/taskrun` |
| `archie-state-store` | `internal/app/statestore` | `internal/infrastructure/postgres`, `internal/infrastructure/controlplanestore` |
| `archie-gateway` | `internal/app/archiegateway` | `internal/gateway` |
| `archie-messaging` | `internal/app/archiemessaging` | `internal/channels`, `internal/messagerpc` |
| `archie-ui` | `internal/app/archieui` | `internal/webui` |
| `archie-agent` | `internal/app/agentworker` | `internal/taskstate` |

The daemon's tree is the one worth knowing about: some of its files already
import `modules/*`, so the dependency runs one way only. The new code never
imports the old, and `depguard` enforces that. Anything under `modules/*` or
`internal/platform/*` is denied `github.com/archie-platform/archie-core/internal`
except `internal/platform` and `internal/app/archie`.

## The contracts

`proto/` is one Buf module, each service in `proto/<service>/v1`:

```
proto/{channel,controlplane,daemon,forge,gateway,logging,messaging,secretengine,state}/v1
```

`proto/README.md` states the rules: the directory name matches the registry, DNS
and chart name; a breaking change needs a new `v2`; Buf's FILE rules compare
against local `main`; managed mode sets Go package paths so `go_package` is never
written in the source.

Generated output lands in `internal/contracts/<service>/v1/` and is committed.
`task proto:generate` regenerates the directory in full, `proto:lint` checks lint
and compatibility, and `proto:check` regenerates and rejects differences or
untracked files. Both run inside `task check`. Normal builds and tests use the
committed Go files, so nobody needs Buf installed to compile the repo.

Who still imports `internal/contracts`: `internal/webui`, three of the service
roots (`archied`, `archieui`, `statestore`), and ten `internal/infrastructure`
packages (`channelext`, `controlplanerpc`, `controlplanestore`, `daemonrpc`,
`forgeext`, `gatewayrpc`, `logrpc`, `messagingrpc`, `secretengine`, `staterpc`).
The new modules do not: `modules/*` is denied `internal/*` outright.

Forge, channel and secret-engine contracts are *not* legacy in the same sense.
They are extension boundaries, not services: the design keeps a core binary
dialling an extension process as a plugin. Their protos survive the migration;
the six services' protos do not.

## Tooling that still points at deleted binaries

These are the practical consequences, and they are the reason this page exists:

- **`release.json`** still lists five `units` (`archie-state-store`,
  `archie-gateway`, `archie-ui`, `archie-messaging`, `archied`) and one binary
  (`archie-agent`). `task dist` builds `./cmd/$cmd` for each entry, so it fails
  on a name that has no command. `task build` is unaffected: it builds
  `./cmd/archie` only.
- **`task dev:legacy`** and its components `dev:daemon`, `dev:dashboard`,
  `dev:state-store`, `dev:gateway`, `dev:messaging` run
  `go run ./cmd/archied`, `./cmd/archie-ui` and the rest, which no longer exist.
  `task dev` is the working path; `dev:legacy` is not.
- **`deployments/dev.toml`** and **`deployments/docker-nats-stack.toml`** still
  describe the multi-service stack, including per-service TLS certificates issued
  by `dev:tls` for `archied`, `archie-gateway`, `archie-messaging`,
  `archie-state-store` and `archie-ui`.

Everything an operator actually deploys is already single-binary: `Dockerfile`
and `Dockerfile.archie` build `./cmd/archie`, `deployments/archie/deploy.sh`
builds `./cmd/archie`, `deployments/archie/compose.yml` runs the archie image
beside postgres and the separately released frontend image, and the Helm chart
renders one `statefulset.yaml` with `job-migrate.yaml` and `job-bootstrap.yaml`.
The release workflow builds `./cmd/archie` with no reference to the old
entrypoints.

## Reads that are now ambiguous

Two older documents describe the multi-service world and predate the deletion:
`docs/security/authorization.md` describes the UI service calling State Store,
Gateway, Messaging and the daemon over gRPC, and `AGENTS.md` still lists the six
binaries as the services the binary replaces. Treat those as the plan and the
history. For what the code does now, the tree wins.

## What deleting the rest involves

A package can be deleted once nothing reaches it. In practice that means, for
each old service: delete its `internal/app/*` root, its `internal/*` packages,
its `proto/<service>` schema and the generated `internal/contracts/<service>`
tree, then let `go build ./...` and `task check` prove nothing else needed it.
`release.json`, `deployments/dev.toml` and the `dev:*` Taskfile targets have to
go in the same change or they become the only remaining references.

The migration is not a rewrite of the old code into the new: a package either
moves into the module that owns it (with `git mv`), is copied while an old
service still imports it, or is replaced once `MIGRATION.md` in the private
product repo has a verdict for its row.

## Where to look

<!-- openwiki: broken internal link [/architecture/repository-layout.md] link "/architecture/repository-layout.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Repository layout and module boundaries](/architecture/repository-layout.md)
  for the import rules that keep the new code out of the old trees.
<!-- openwiki: broken internal link [/data/postgres.md] link "/data/postgres.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [PostgreSQL: one migration series, schema ownership and sealed secrets](/data/postgres.md)
  for the two migration series, and why the legacy one is a separate directory.
