---
type: system
title: "Governance: identity, access and organisation settings"
description: How a request is authenticated, how the Cedar policy chain decides what it may do, what the shipped role policies grant, how security administration is activated, and which organisation settings every agent loop reads.
tags: [governance, authentication, authorization, cedar, policies, identity, passkeys, oidc]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-5d5be213a58ef88bc2a53c7b
    resource: repo://modules/governance/access.go
  - id: openwiki-source-167da5f527ed99a6b4d1c121
    resource: repo://modules/governance/auth.go
  - id: openwiki-source-70d403dccf38e3cba9a7bb4b
    resource: repo://modules/governance/enforce.go
  - id: openwiki-source-d054929a2c5eb4abf70b0a7f
    resource: repo://modules/governance/engine.go
  - id: openwiki-source-194bae22298397471180ff3a
    resource: repo://modules/governance/governance.go
  - id: openwiki-source-6a148fcc133c56f32d05aba1
    resource: repo://modules/governance/identity.go
  - id: openwiki-source-25bca00ca1109ce8393215c7
    resource: repo://modules/governance/instructions.go
  - id: openwiki-source-d0149786d5cc1a5dbfa3876d
    resource: repo://modules/governance/live.go
  - id: openwiki-source-799c4df8443ddc49ef4ad22f
    resource: repo://modules/governance/models_api.go
  - id: openwiki-source-bb75d93a3663a536d163380c
    resource: repo://modules/governance/oidc.go
  - id: openwiki-source-b25aafd15aca3df5e1ac7a4a
    resource: repo://modules/governance/roles.go
  - id: openwiki-source-503131fc28e4289cbef79dc8
    resource: repo://modules/governance/security_admin.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# Governance: identity, access and organisation settings

`modules/governance` owns three things that everything else depends on: who is
calling, what they may do, and the settings an agent loop reads before it builds
a model client.

Its package doc names the reason the third one sits here: "Nothing an event or a
tool result says can change where a model request goes, because the client is
built only from these settings." Model routing is a governance concern precisely
because it must not be steerable by content.

## Identity

An identity has a kind, a lifecycle and a display name. The kinds are `system`,
`bot`, `service_account` and `user`; `CanAct()` is true only for an active
identity, so a suspended one authenticates and then does nothing.

Two properties are enforced structurally rather than by convention:

- `SystemID` is a fixed UUID, and validation refuses a system identity that is
  not that ID, and refuses that ID on any other kind. There is exactly one
  system identity.
- Display names are not unique, so anything that matters references the ID. The
  `Answerer` type in approvals says so explicitly: "Display names are not unique,
  so the ID distinguishes accounts with the same name."

Identities are members of an organisation with a role: `owner`, `admin`,
`developer`, `viewer`, and a `workload` role for background work. `DefaultOrgID`
and `DefaultWorkspaceID` identify the default operating scope; the module keeps
one organisation until hosting is multi-tenant.

## Authentication

`Authenticator` admits credentials in a fixed order, and the order is the whole
policy:

| Presented | Resolved as |
| --- | --- |
| `archie_session` cookie | An account session |
| Bearer token shaped as a personal token | A personal API token, touched on use |
| Bearer token matching the admin hash | The shared token owner, **and flagged as instance admin** |
| Anything else | `ErrUnauthenticated` |

The admin token is held only as a hash. A rotation recorded in the control plane
is authoritative; the config file's `admin_token_sha256` applies only until the
instance rotates it. Because the admin token is not a person, it cannot approve
an action or a proposal, and it cannot answer a request that needs a signed-in
human: both modules refuse it explicitly.

The session cookie also puts a **session key** in the context. Security
administration activation is tied to that session, so a ceremony begun for one
purpose cannot be reused for another.

Sign-in paths the accounts API serves:

```
get-auth-status, set-up-account, sign-in, sign-out, recover-account
begin/finish-passkey-sign-in, begin/finish-passkey-registration, list/delete-passkey
begin/finish-oidc-sign-in, oidc-backchannel-logout
change-password, create-recovery-code
list/create/revoke-personal-token
get-capabilities
```

OIDC is an enterprise option with its own settings (`get-authentication`,
`put-authentication`), a callback at `/oauth2/callback` and a back-channel
logout receiver at `/oauth2/backchannel-logout` implementing OIDC Back-Channel
Logout 1.0.

### Security administration

`security_admin` is a capability, not a role, and it expires:

- One activation lasts `SecurityAdminTTL` (15 minutes), because "a sitting covers
  the review and edits a person makes at one time; past it they assert their
  passkey again."
- The activation is bound to a session and to the subject `security_admin`, so a
  passkey ceremony begun for an approval cannot stand in for it.
- `ErrLastSecurityAdmin` refuses a revocation that would leave nobody able to
  administer the organisation's access policies.

## Authorization: the Cedar chain

Access is decided by one evaluator over four levels:

```
instance → org → workspace → object
```

`Level`'s doc states the rule: "A level's policies govern the requests the levels
below it see: a lower level narrows and never widens." `Engine.Authorize` then
applies four facts:

1. **A pending engine refuses everything.** Before the stored policies have
   loaded, the decision is `Unavailable`, not `Allowed`.
2. **Cross-org is denied at the instance level** by `instance-cross-org`, and a
   request whose resource org differs from the principal's org never reaches the
   policy sets at all.
3. **An org with no org-level policies denies.** Only org-level policies grant
   access within an org, and `evaluate` skips empty levels, so without this check
   an org with nothing configured would silently allow everything.
4. **An unparsable stored policy denies its whole level**, and the decision
   carries the parse error. Fail-closed is per level, not per policy.

Inside `evaluate`, an explicit forbid at any level wins, and a permit at every
applicable level is required. The decision records which policies permitted it,
so the trail says why rather than only what.

The vocabulary is closed:

| Set | Values |
| --- | --- |
| Actions | `read`, `create`, `update`, `delete`, `approve`, `run`, `deliver`, `read_logs`, `read_secret`, `manage_members`, `manage_identities`, `manage_policies`, `read_audit`, `read_usage` |
| Resource kinds | about forty, from `org` and `workspace` through `source`, `trigger`, `run`, `approval`, `proposal`, `alert`, `memory`, `chat_session` and `settings` |

A Cedar schema (`schemaText`) declares the entities, their parents and the
context attributes an action sees (`signature`, `addr`, `time`, `run`, `step`),
so a policy that reads an attribute the schema doesn't declare fails validation
rather than silently evaluating to something.

### The shipped policies

`EnsureShippedOrgPolicies` seeds five policies per organisation, and the shipped
IDs are reserved: "the store's seeding and the reset command overwrite these IDs
with the shipped text."

| Policy ID | Grants |
| --- | --- |
| `org-role-read` | Every role reads the org's resources and logs, but not a secret's value |
| `org-role-edit` | Developer, admin and owner create, update and run workspace resources and org workflows |
| `org-role-admin` | Adds approve, secret values, and member administration |
| `org-role-owner` | The owner's full grant |
| `org-workload` | The principal background work acts as |
| `org-self-service` | Every member manages their own account, conversations and notes |

Note what `org-role-read` does **not** grant: reading a secret's value is
`read_secret`, a separate action, so a viewer can see that a credential exists
without seeing it.

### Live reload

`Live` holds the engine and rebuilds it whenever the stored policies' revision
moves. The rebuild has a 5-second budget and, on failure, refuses rather than
serving a stale engine: "A check that cannot read the store refuses so an edit
never drops out behind a stale cache."

### Recording decisions

`Recording` wraps any `Authorizer` and writes one row per decision, allowed or
refused, with the principal, org, action, resource kind and ID. `RecordingDelivery`
does the same for inbound delivery. The composition root wires the recorded chain
into the API, chat, runs, proposals, deliveries and the webhook intake, so every
one of them is judged by the same chain and every judgement is stored. That is
what makes `list-access-decisions` an audit surface rather than a debugging aid.

## Delivery authorization

An inbound event's sender is a principal too: `SenderID`. `AuthorizeDelivery`
evaluates the instance and object levels for `deliver` on the source, with the
sender's `addr` in the context, which is how a source's delivery policy refuses
an address without any per-source code.

## Settings

The organisation's settings are the ones an agent loop needs before it can run:

- **Agent models.** Providers (endpoint, class, base URL, credential) and model
  aliases. `ErrNoAgentModel` says there is no built-in default: an organisation
  that has not chosen a model cannot run an agent.
- **The model policy.** `ErrModelNotAllowed` refuses an alias where the
  organisation's model policy does not allow it, so an operator can constrain
  which models a workflow may name.
- **Standing instructions.** Bounded at 8KiB, because they join every agent's
  system prompt and an unbounded text would crowd out the task.
- **Escalation path and approval deadline.** What approvals use to route and
  expire a request.
- **The recurrence threshold.** Default 5, bounded 2 to 100.
- **Run concurrency.** How many runs execute at once, applied by the engine
  within one poll interval.
- **The decision model.** The organisation setting the guards and `decide` steps
  share.
- **Frozen state and `propose_autonomy_after`.** What judgement uses to decide
  whether it may propose more autonomy.

Model credentials are resolved through a scope that has no person attached and is
confined to the organisation, so "an organisation's model provider can never
reach a person-scoped credential or another organisation's credential."

## Where to look

<!-- openwiki: broken internal link [/architecture/http-api.md] link "/architecture/http-api.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [The HTTP API, authentication and streaming](/architecture/http-api.md) for how
  `Authenticator` and `Authorizer` are called on each request.
<!-- openwiki: broken internal link [/judgement/guards.md] link "/judgement/guards.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Judgement: guards, action types and autonomy](/judgement/guards.md) for how a
  decision on a concrete action differs from an access decision on a resource.
<!-- openwiki: broken internal link [/approvals-and-proposals.md] link "/approvals-and-proposals.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Approvals and proposals](/approvals-and-proposals.md) for the escalation path
  and the authority a policy change needs.
