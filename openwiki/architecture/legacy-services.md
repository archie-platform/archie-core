---
type: "Reference"
title: "What is left of the six services"
openwiki_generated: true
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T13:23:28.030Z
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
  - id: openwiki-source-b8c553de39e2123a63413a47
    resource: repo://deployments/helm/archie/templates/job-migrate.yaml
  - id: openwiki-source-8b065e6643ec65ab5e69713b
    resource: repo://deployments/helm/archie/templates/statefulset.yaml
  - id: openwiki-source-bf93644377f1d371cf6cce4e
    resource: repo://Dockerfile.archie
  - id: openwiki-source-9d6a315bab3aa4a4c0c040d3
    resource: repo://docs/security/authorization.md
  - id: openwiki-source-7f0b7dbb8f4fcacfc20e4c57
    resource: repo://internal/app/archie/run.go
  - id: openwiki-source-bbac2ef49162623eac890e75
    resource: repo://internal/daemon/agent_status.go
  - id: openwiki-source-eaf0c88d899b7f18ccfe9cc2
    resource: repo://internal/forge/forge.go
  - id: openwiki-source-334f0f016e93ecf0ffb236d1
    resource: repo://internal/infrastructure/staterpc/access.go
  - id: openwiki-source-629d166871e81a679beb5cc5
    resource: repo://internal/releaseupdate/service.go
  - id: openwiki-source-81c9ca93c133afc351a5cad3
    resource: repo://internal/webui/api_setup.go
  - id: openwiki-source-07aa3ced7e4351fef6426bf3
    resource: repo://modules/runs/runs.go
  - id: openwiki-source-859a1e510c7535bc48157d37
    resource: repo://proto/buf.yaml
  - id: openwiki-source-daf70c189039d3bbdc74e558
    resource: repo://proto/README.md
  - id: openwiki-source-84bf33f849f2a7d08e3c094c
    resource: repo://Taskfile.yml
generated: { by: "pi", at: "2026-12-07T13:23:28.030Z" }
---


# What is left of the six services

Archie used to ship six binaries. `main` is one binary now, `archie`, built from
`cmd/archie`, and the old services have been going away in slices: first their
`cmd/` entrypoints, then the plumbing that joined them. This page records what
is still in the tree, because the difference between "designed" and "present"
decides what a change may touch.

## What the tree contains today

```
cmd/archie               the only command
internal/app/archie      its composition root
internal/platform/*      the leaf packages it may share
modules/*                the new modules

internal/{daemon,webui,gateway,domain,tools,forge,...}    orphaned packages
internal/infrastructure/*                                 orphaned stores and adapters
internal/contracts/<service>/v1                           generated stubs, still in use
proto/<service>/v1                                        their source schemas
```

`go list -deps ./cmd/archie` resolves nineteen packages under `internal/`, every
one of them `internal/platform/*` or `internal/app/archie`. Nothing else is
reachable from the binary. The orphaned part is 116 packages and 191,718 lines,
which `go build ./...` still compiles: they compile because nothing in the
shipped binary imports them.

## The plumbing is gone

Commit `cb31075b6`, "chore: remove legacy command entrypoints", deleted the
`cmd/` mains for `archied`, `archie-agent`, `archie-gateway`,
`archie-messaging`, `archie-state-store` and `archie-ui`, with the `.git-askpass`
helper and the agent-net profile Dockerfile.

The plumbing those mains were built from went next: the six composition roots
under `internal/app`, `servicekit`, the channel, gateway and messaging contracts
and their generated code, the RPC clients only they dialled (`gatewayrpc`,
`messagingrpc`, `daemonrpc`, `issuerpc`), `channelext`, `channels`, the drain and
readiness helpers and the egress relay. That is 21 packages and 26,040 lines.

What made that slice possible is worth keeping in mind for the next one. A
per-package deletion does not compile, because 100 of the 131 legacy packages are
imported by two or more of the service roots: the Delete rows in MIGRATION.md sit
*under* the Move rows. The set that can go is the one whose importers all go with
it, which is a fixpoint calculation, not a reading of the table.

## What remains, and what holds each part

| Area | Lines | Held by |
| --- | ---: | --- |
| Dashboard handlers (`internal/webui`) | 14,536 | archie-core#18, dashboard parity |
| Postgres stores and sqlc output | 30,598 | the SQL has to land in each module first |
| `internal/domain` (workflow, identity, access, EDA) | 26,626 | archie-core#25, the workflow vocabulary |
| Tools and provider clients | 14,027 | archie-core#16 and #2005 |
| Config and control plane | 12,337 | archie-core#21, a home per setting |
| Legacy chat (`internal/gateway`) | 8,312 | archie-core#14 |
| Daemon | 7,479 | archie-core#26, cross-check not approved |
| Containers, worktrees, agent execution | 6,577 | archie-core#16 |
| Host updates and backup/restore | 3,138 | archie-core#1918, no replacement exists yet |
| Forge and its extension host | 1,638 | archie-core#2034 |
| Secret engines, MCP, misc | ~64,000 | partly superseded, partly to check |

Four rows have no replacement in the single binary at all, so deleting them
would delete a capability rather than dead weight: forge issue intake and review
remediation (#16, #169), the daemon's forge access sweep (#179), and host
updates with backup and restore (#1918).

## The boundary rules

`depguard` in `.golangci.yml` keeps the new code out of all of it. Three rules
matter now:

- **`single-binary`** covers `cmd/archie`, `internal/app/archie`,
  `internal/platform/*` and `modules/*`: it allows those two roots and denies
  every other `internal/` package as legacy code, and denies `nats-io` because
  the single binary has no message bus.
- **`compiled-guards`** runs in strict list mode and lets a guard import only the
  standard library, the `guard` package and `uuid`.
- **`dashboard-service`** is the last service-shaped rule: `internal/webui` may
  not import the daemon's container or agent-execution packages.

Four further rules were deleted with the packages they bound (`gateway-service`,
`state-store-service`, `messaging-service`, and `shared` for `servicekit`).

## The contracts that remain

`proto/` is one Buf module:

```
proto/{controlplane,daemon,forge,logging,secretengine,state}/v1
```

`channel`, `gateway` and `messaging` went with their clients. Generated output
lands in `internal/contracts/<service>/v1/` and is committed; `task proto:generate`
regenerates it, `proto:lint` checks lint and compatibility against local `main`,
and `proto:check` regenerates and rejects differences. All run inside `task check`.
Normal builds use the committed Go files, so nothing needs Buf to compile.

Who imports `internal/contracts` now: `internal/webui`, `staterpc`,
`controlplanerpc`, `controlplanestore`, `logrpc`, `secretengine` and `forgeext`.
The new modules do not.

`buf.yaml` keeps `PACKAGE_NO_DELETE` and `PACKAGE_SERVICE_NO_DELETE` in `except`,
because a deleted package cannot be path-ignored and more service contracts are
still to go. Drop them when the last one does.

Forge, channel and secret-engine contracts are a different case from the
service ones: forge and secret-engine remain extension boundaries, so only the
service half of that tree is going away.

## One document is still stale

`docs/security/authorization.md` was rewritten for the single binary: it now
documents the two gates every request passes (`httpapi`'s admission order and
the Cedar chain), the shipped policies and the boundaries that bind personal
data, judgement, approvals, inbound webhooks and runs. The old gRPC inventory
went with the services it described.

`CLAUDE.md` still lists the six binaries as the services the binary replaces.
They are gone from `cmd/`, and the plumbing is gone from `internal/`. It is the
maintainer's rules file, so it is theirs to change.
