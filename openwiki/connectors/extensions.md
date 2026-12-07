---
type: system
title: Extension packages, host functions and egress
description: How an accepted extension runs in-process behind host functions, what a manifest grants and how each call is checked against it, how egress, sandboxing, sealed credentials, the signed catalogue and remote runners confine what an extension can reach.
tags: [connectors, extensions, host-functions, egress, sandbox, catalogue, credentials, runners]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-6ccba771b07c3cf9240e43b2
    resource: repo://internal/app/archie/operations.go
  - id: openwiki-source-2c11fa7bdc4eeb28c766eb71
    resource: repo://internal/platform/seal/seal.go
  - id: openwiki-source-7329ee4d1d0c21e43b9a0a3e
    resource: repo://modules/connectors/catalogue.go
  - id: openwiki-source-eb822d62244f1d00b85610b1
    resource: repo://modules/connectors/connectors.go
  - id: openwiki-source-b1cab0ae5cf695751ca1c1f1
    resource: repo://modules/connectors/credentials.go
  - id: openwiki-source-4a3f5f65193bfa9c5d8429ef
    resource: repo://modules/connectors/internal/catalogue/grants.go
  - id: openwiki-source-e9fa6a72e4fefa51af0a9bc6
    resource: repo://modules/connectors/internal/catalogue/mirror.go
  - id: openwiki-source-e25352ca3bf736dc06a46122
    resource: repo://modules/connectors/internal/egress/dialer.go
  - id: openwiki-source-b4c761673ac3bb19bad7e3d0
    resource: repo://modules/connectors/internal/pkghost/host.go
  - id: openwiki-source-3ee9fd3bdba5d5cb70a22287
    resource: repo://modules/connectors/internal/pkghost/hostfuncs.go
  - id: openwiki-source-56256c1091d346d96536a45d
    resource: repo://modules/connectors/internal/pkghost/manifest.go
  - id: openwiki-source-5fc3b1a3b0e8f39ee94bdb8c
    resource: repo://modules/connectors/internal/sandbox/dial.go
  - id: openwiki-source-bc11d6ea034c670d849f3d8f
    resource: repo://modules/connectors/packages.go
  - id: openwiki-source-b80638e11f586d73eaca112f
    resource: repo://modules/connectors/sandbox_host.go
  - id: openwiki-source-ec839cc71f1558680c0df6c8
    resource: repo://modules/runners/runners.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# Extension packages, host functions and egress

An extension in Archie is a **manifest and a script** that core runs
in-process. `modules/connectors` is the host: it accepts packages, validates
them, runs them behind host functions, and gives every other module exactly one
way in.

> Other modules reach a connector only through the Connector this package
> returns, which validates every payload against the connector's declared
> schemas and checks that only the judged action runs.

Four kinds of package share the mechanism: connectors, guards, secret engines
and MCP servers.

## The manifest and its entry points

`internal/pkghost` holds the shape. A package manifest declares settings, event
types, operation classes, effects, idempotency, reversibility and `Grants`, and
the script may answer five entry points:

| Entry point | When core calls it |
| --- | --- |
| `intake` | A payload arrived and core needs it turned into typed events |
| `resolve` | An alert-style resolve needs matching to what it resolves |
| `run` | A judged action is executed |
| `tick` | A schedule fires the package |
| `judge` | A guard is asked to judge a concrete action |

`Capabilities` says which of these the script defines, and the validator keeps
the combinations honest. Three rules are worth naming:

- Intake needs a webhook descriptor, and a webhook descriptor needs intake,
  "core verifies the payload before the package sees it".
- A **guard** package answers `judge` and nothing else: it declares no
  operations, events, intake or tick. `advisory` is only for a guard, and only
  with `judge` set.
- A secret engine declares one secret-class operation and names it `read`, and
  core calls it with the reference as its key.

Operation classes are `action`, `lookup`, `delivery` and `secret`.

## What an extension can reach

`Grants` is the whole surface, and the comment on it is unambiguous: "An empty
grant allows nothing." It carries the hosts a package may reach, the host
environment variables it may see, and the credential slots it is configured
with.

Every call into the outside goes through a **host function**, and each host
function checks the call against the manifest before doing anything:

- `fetch` and `dial` refuse a host the manifest does not cover. A granted host
  may be named exactly; a wildcard match works but with a stricter rule.
- `pinServerCert` lets a package trust a specific server certificate, which is
  how a self-signed endpoint is reached deliberately rather than by disabling
  verification.
- `dialSSH` reaches only the accepted dial targets.
- Every granted call is remembered and scrubbed, so a value returned into the
  script can be removed from what the script later reports.

The four refusal errors say what was refused: `ErrUndeclared` (not in the
manifest), `ErrBadInput` (doesn't match the operation's schema),
`ErrDigestMismatch` (the call is not the judged action) and
`ErrNoIdempotencyKey` (a retry could run it twice).

### Egress

`internal/egress` is the dialer a client reaches accepted hosts through, and it
draws three lines:

> a host named exactly may resolve to a private address, a wildcard match may
> not, and loopback and unspecified addresses are always refused.

That asymmetry is the point. A wildcard (`*.internal.example.com`) is a broad
grant, so it cannot be used to reach a private address by DNS; an exact host is
a specific grant, so it can. Loopback is refused regardless, which stops a
package from talking to anything else on the same machine.

### Sandboxed execution

For work that should not run in core's process at all, an OpenShell gateway is
dialled through `internal/sandbox`. The token comes from core's sealed store and
is never exposed to packages or sandboxes, and TLS is configured from the CA and
client certificate files the config names. Core's own sandbox host is judged and
invoked under the reserved tool name `sandbox`, with `start` as its action, so
starting a sandbox is itself an action that gets a decision.

`modules/connectors/sandbox` is the package the runs engine imports for the
sandboxed agent step.

## Credentials

A credential field is either "a value Archie keeps sealed, or the key a secret
engine resolves it from when the extension using it starts". Nothing is kept in
the clear:

- `internal/platform/seal` encrypts with age and binds each sealed value to a
  **label naming where it is stored**, so a value copied into another row does
  not open there (`ErrWrongLabel`). A database dump alone therefore does not
  yield credentials, and neither does a copy-pasted ciphertext.
- Backup recipients can also open every sealed value, so an operator who loses
  the primary identity can still recover.
- A credential a model provider uses cannot be deleted while a model references
  it, which the composition root enforces by linking governance and connectors.

Credentials are `writeOnly` in the API: they can be set and used, and are never
read back.

## Identity of an action: the digest

Everything that decides or approves an action depends on being able to say "this
is the action that was judged". That is `pkghost.Digest`:

```
digest = sha256(operation || 0x00 || Canonical(input))
```

`Canonical` is RFC 8785's form of the JSON, and the comment gives the reason it
must be canonical rather than merely equal: an input that has been through a
step record or a decision body comes back spelled differently, and the action
must still run as the one judged. RFC 8785 keeps a number's exact digits, so two
large IDs stay two actions rather than collapsing to the same float.

The digest is what appears in an approval binding, in `ErrDigestMismatch`, and
in a runner refusing an action that differs from what it was handed.

## The catalogue

Extensions are installed from a signed catalogue, and the rules live in
`internal/catalogue`, which "does no I/O beyond fetching an artifact, so the
rules that keep an extension within its grants are checked without a database or
a running process."

- The default source is an OCI registry, with a compiled-in Ed25519 trust root.
- A catalogue entry declares its `Grants`; an operator accepts them. `Covers`
  decides whether an update stays within what was accepted.
- `MirrorToDir` writes a **signed offline catalogue** with its signature, for an
  air-gapped install; the config can also disable periodic update polling.
- The bundle commands (`archie bundle`) validate, export, diff and apply
  promotion bundles, so one instance's accepted set can be moved to another.

`WatchUpdates` runs hourly unless auto-updates are disabled, so a new version is
noticed, and an accepted package's new declarations are re-checked against the
saved workflows that reference it before they take effect.

## Remote runners

`modules/runners` is the other answer to "this action must not run here".

> processes on other hosts that connect outbound only, lease the judged
> connector actions of installations marked for their label, run them with
> credentials held on their own side, and report results and logs back.
> Judgement stays in this process.

The durability rule is stated in the same comment and is worth repeating: jobs
live in Postgres, a runner leases one for a limited time, every write is fenced
by the lease token, and an expired lease makes the job claimable again, so a
crash on either side loses no accepted work. A runner refuses an action whose
digest differs from the judged one.

## Where guards live

First-party guards are part of Archie itself, not packages: they are compiled Go
under `modules/judgement/internal/guards/`, and the `compiled-guards` lint rule
confines them to the standard library, the `guard` package and `uuid`. A
third-party guard can still ship as a package answering `judge`, and
`modules/judgement` calls both the same way.

## Where to look

<!-- openwiki: broken internal link [/events/ingestion.md] link "/events/ingestion.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Events: sources, capture, mappings, bindings and schedules](/events/ingestion.md)
  for the intake path a connector's event typing sits in.
<!-- openwiki: broken internal link [/judgement/guards.md] link "/judgement/guards.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Judgement: guards, action types and autonomy](/judgement/guards.md) for what
  a `judge` entry point returns and how the verdicts combine.
<!-- openwiki: broken internal link [/architecture/repository-layout.md] link "/architecture/repository-layout.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Repository layout and module boundaries](/architecture/repository-layout.md)
  for why `modules/connectors/sandbox` is a package the runs engine imports.
