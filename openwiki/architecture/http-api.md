---
type: architecture
title: The HTTP API, authentication and streaming
description: How the single Huma API is built on one ServeMux, how every operation declares who may call it, how authentication, authorization and cross-origin protection run before each handler, how the OpenAPI document is generated from those same registrations, and how live updates reach the dashboard.
tags: [http, api, huma, openapi, authentication, authorization, server-sent-events]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-e55a97cb2e3d92d3ceabb86f
    resource: repo://internal/app/archie/api.go
  - id: openwiki-source-b677b80b7db18fc388412fc1
    resource: repo://internal/app/archie/audit_requests.go
  - id: openwiki-source-26ed38e63cf890212a76c364
    resource: repo://internal/platform/httpapi/httpapi.go
  - id: openwiki-source-85d1629f64c3f9b93ffae6a1
    resource: repo://internal/platform/httpapi/query.go
  - id: openwiki-source-45c64fc09d0c06005d46d0bf
    resource: repo://internal/platform/hub/hub.go
  - id: openwiki-source-fd0b6ee7faf58a3365a96565
    resource: repo://modules/dashboard/stream.go
  - id: openwiki-source-84bf33f849f2a7d08e3c094c
    resource: repo://Taskfile.yml
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# The HTTP API, authentication and streaming

`internal/platform/httpapi` is the only place an HTTP operation is described.
Modules call `httpapi.Register` and never `huma.Register`, which is how the
package can claim that "every operation declares who may call it": the guard
reads a declaration the registration was obliged to supply.

## One API, one document

`httpapi.New(mux, version, auth, authz, auditor)` builds a Huma API over the
`*http.ServeMux` the caller already owns. That is why the same mux can carry
routes that are not part of the API, such as the webhook intake, while the API
is described as one document.

| Path | Serves |
| --- | --- |
| `/api/openapi` | The document, as JSON and YAML |
| `/api/docs` | Huma's interactive docs |
| everything else | The registered operations, on the shared mux |

Schemas are named by `schemaName`, which prefixes a type with its package. This
matters because modules reuse short names like `Source` and `Request`; without
the prefix, unrelated modules would collide in the components section. Schema
links are turned off deliberately: `$schema` in every response body is noise.

`task openapi:generate` runs `go run ./cmd/archie openapi > api/openapi.yaml`,
which is the same `Document()` the binary serves, and `openapi:check` regenerates
it and fails on any uncommitted difference. The published document cannot drift
from the routes.

## Declaring access

An `Access` value says how an operation is guarded, and there is exactly one
choice per operation:

| Constructor | Meaning |
| --- | --- |
| `Public()` | No credential needed: liveness, setup, sign-in |
| `Authorized(action, kind)` | An authenticated caller whose grant covers `action` on a resource of `kind` |
| `AdminAuthorized(action, kind)` | The above, and also an instance administrator |
| `.Sensitive()` | Also record reads, for operations exposing payloads, credentials or who holds what access |

`Register` stores the access value in the operation's metadata under
`archie-access`. `AccessOf` reads it back, which is what lets the guard, the
auditor and the route listing all see the same declaration rather than three
parallel descriptions.

### The guard

`New` installs one middleware, `guard`, on every operation. Per request it runs
`admit`, then records the request:

```
admit
 ├─ cross-origin check       → 403, refused before anything else
 ├─ public?                  → admit
 ├─ declares no access?      → 403, refusing an operation nobody guarded
 ├─ authenticate             → 401 unauthenticated, 503 auth unavailable
 ├─ instance admin required? → 403
 └─ authorize(action, kind)  → 403 denied, 503 authorizer unavailable
```

Three details carry weight:

- **An operation with no declared access is refused, not allowed.** A forgotten
  registration fails closed.
- **A missing authorizer refuses the request with 503** rather than allowing it,
  so a module wired without its authorizer is visibly broken instead of silently
  open.
- **Cross-origin protection runs first** for every request, because the browser
  sends the session cookie with any request to this origin.

On success the admitted caller is placed in the request context, and everything
downstream (handlers, policies, audit) reads the principal from there rather than
re-deriving it.

The two credentials Huma advertises are the ones that exist: a `session` cookie
set by a browser sign-in, and a `bearer` token which is either a personal API
token or the bootstrap admin token.

## Being audited

`httpapi.New` takes an `Auditor`, which the composition root implements as
`requestAuditor` in `internal/app/archie`.

- **Unsafe methods are always recorded**: POST, PUT, PATCH and DELETE, whether
  they were refused, failed or succeeded.
- **Safe methods are recorded only for a `Sensitive()` operation**, so page
  reads do not bury the interesting audit rows.
- **Outcomes are classified from the status**: 401 and 403 are `denied`
  (which includes a handler's own refusal), anything from 400 up is `failed`,
  and the rest is `succeeded`.
- **The event is emitted with `context.WithoutCancel`**, so a client that hung
  up mid-request still leaves its audit row.
- **A failed insert is logged, never returned**, so the audit trail cannot take
  the API down with it.

The recorded event is an `api` category event whose action is the operation ID,
plus the method, path and status in its detail.

## List operations

Lists share one envelope so a client can render its own filter help without a
second endpoint: `List[T]` carries the rows, the field names the filter compares,
and the status values rows report with their label and tone.

The filter is `sys_query`, documented in `query.go`: conditions joined by `^`,
all of which a row must meet, where a condition is `field=value`, `field!=value`
or `fieldLIKEtext`, compared as case-insensitive text.

Two choices protect the caller rather than the server:

- **Conditions apply to rows the operation already read.** The filter is a
  presentation concern on top of the module's own scoping, not a way to reach
  data the operation would not have returned.
- **A malformed condition or an unknown field is an error, not an empty page.**
  A list answers a bad filter with a 400 that names what it accepts, so a typo
  doesn't look like "no results".

## Streaming

Live updates use one primitive, the `hub`, and one discipline: a note says
*what* changed, never *what it changed to*.

- `Publish` sends a note to every subscriber of its topic; a subscriber whose
  32-note buffer is full is **closed rather than waited for**.
- `Subscribe` returns a channel and a cancel function.
- `Note` carries only a topic and a `Seq`.

That last point is the design decision. A subscriber that falls behind is cut
off and resyncs from its cursor, so nothing depends on a note actually arriving.
The client treats a note as "re-read"; losing one costs a refresh, never
correctness.

`modules/dashboard` exposes this as the one EventSource the SPA keeps open:

| Frame | Meaning |
| --- | --- |
| `{"topic":"work"}` | A run or approval request moved; every view listing either re-reads |
| `{"topic":"chat"}` | The open conversation re-reads |
| keepalive comment, every 25s | The connection indicator stays truthful and proxies keep it open |

The composer stream in `modules/deliveries` follows the same shape: a stream that
only says when to read, with the rows fetched separately by cursor. That is why
a reconnecting client cannot miss a message that landed while it was away.

## Where the pieces are wired

`apiModules.register` in the composition root is the whole surface, in one
readable list: governance's settings, accounts, organisations, access and
security-admin routes, then connectors, system, deliveries, approvals, judgement
actions and policies, events, judgement, the run engine, runners, proposals,
alerts, chat, memory notes, audit, the bundle API, and finally the dashboard
stream. The order is dependency order, not alphabetical preference: the run
engine's registration takes the events, judgement and approval modules it will
call.

`Document()` builds the same list on empty module values, which is what makes
`archie openapi` work with no database.

## Where to look

<!-- openwiki: broken internal link [/governance/identity-and-access.md] link "/governance/identity-and-access.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Governance, accounts and access control](/governance/identity-and-access.md)
  for what `Authenticator` and `Authorizer` are implemented as, and what a policy
  decision means.
<!-- openwiki: broken internal link [/quality/gate-and-tests.md] link "/quality/gate-and-tests.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [The quality gate and the test strategy](/quality/gate-and-tests.md) for the
  `openapi:check` step in the gate.
<!-- openwiki: broken internal link [/architecture/binary-startup.md] link "/architecture/binary-startup.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Binary startup, config and the owner-setup gate](/architecture/binary-startup.md)
  for what stands in front of the API until setup commits.
