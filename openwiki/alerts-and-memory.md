---
type: system
title: Alert lifecycle, incident memory and deliveries
description: How Archie follows an operational alert through one vendor-neutral lifecycle, remembers each investigated incident by target so a repeating cause proposes a root-cause fix, and carries what it tells people out through per-channel deliveries.
tags: [alerts, memory, deliveries, notifications, proposals, lifecycle]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-8f09a55f792623d3b0d3eee7
    resource: repo://modules/alerts/alerts.go
  - id: openwiki-source-d442cfec1474614c0af8be4d
    resource: repo://modules/alerts/api.go
  - id: openwiki-source-a771a9a4ea1ef8eb86dccec9
    resource: repo://modules/alerts/internal/store/store.go
  - id: openwiki-source-79e48bd7c933efad19f86458
    resource: repo://modules/deliveries/deliveries.go
  - id: openwiki-source-19448e462f0495f2a0d362a7
    resource: repo://modules/events/events.go
  - id: openwiki-source-194bae22298397471180ff3a
    resource: repo://modules/governance/governance.go
  - id: openwiki-source-587504f6921b37f389a0c1c1
    resource: repo://modules/memory/memory.go
  - id: openwiki-source-a7ebbfa3201dd9d577d3143d
    resource: repo://modules/memory/minimise.go
  - id: openwiki-source-05ac089b351c0494be9d4a14
    resource: repo://modules/memory/notes.go
  - id: openwiki-source-590f3a35c4eb4b1dd2a59844
    resource: repo://modules/proposals/proposals.go
  - id: openwiki-source-a117048c8a6683c550909159
    resource: repo://modules/runs/memory.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# Alert lifecycle, incident memory and deliveries

Three modules carry the operational tail of an event: `modules/alerts` tracks an
alert's state, `modules/memory` accumulates incidents per target, and
`modules/deliveries` moves every message Archie sends to a channel. None of them
knows a vendor's format, and none of them decides whether an action may run;
<!-- openwiki: broken internal link [/judgement/guards.md] link "/judgement/guards.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
that stays with [judgement](/judgement/guards.md) and
<!-- openwiki: broken internal link [/approvals-and-proposals.md] link "/approvals-and-proposals.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
[approvals](/approvals-and-proposals.md).

## Alerts: one lifecycle, no vendor format

An alert is open, acknowledged, suppressed or resolved. Those four states are
module constants (`alert.StateOpen` and the rest), not a per-vendor mapping: core
never parses Alertmanager, PagerDuty or any other alert payload itself.

What makes a source's events into alerts is a **rule** stored per source. A rule
names the event type that opens an alert, the event type that resolves it, and
the payload paths holding the key, title, summary, severity, target and labels.
The key is what links a later resolve event back to the alert an earlier open
event created, so a source whose payload has no stable identity cannot drive the
lifecycle.

```
Observe(tx, event) ─┬─ declared type == rule.open_type    → open
                    ├─ declared type == rule.resolve_type → resolve
                    └─ anything else                      → ignored
```

`Observe` takes the dispatching transaction rather than opening its own. That is
the load-bearing detail: an event is never dispatched without its alert change,
because both commit together. It also means an event from a source with no rule,
or of a type its rule doesn't name, costs nothing.

Two guards keep the lifecycle honest:

- Archie's own outbound message coming back as an inbound event never opens an
  alert. The `Own` flag is set from the event, not inferred later.
- A state change that the alert's current state doesn't allow returns
  `ErrTransition` instead of silently doing nothing. `transition` reads the row
  `FOR UPDATE`, runs a conditional statement, and treats "no row returned" as a
  refused transition, so two concurrent acknowledge calls cannot both report
  success.

An alert keeps the **first** run attached to it. `AttachRun` is called inside the
same dispatch transaction that starts the run, and never overwrites an existing
`run_id`. That gives the dashboard one run to point at, and gives resolution
something to stop: when a resolve event arrives for an alert with an attached
run, the dispatcher cancels that run after the dispatch commits, logging a
failure rather than rolling back the already-recorded resolution.

Operators reach alerts through `list-alerts`, `get-alert`,
`acknowledge-alert`, `suppress-alert`, `reopen-alert`, and the rule endpoints
`list-alert-rules`, `put-alert-rule`, `delete-alert-rule`. Suppression carries an
`until` timestamp rather than being an indefinite state.

## Memory: incidents per target

`modules/memory` answers one question: has this happened before on this box?
An incident is identified by a **target** (kind plus id, such as `host` /
`web-1`) and a **cause**. The cause is normalised before it is stored, so
"Disk pressure" and "disk-pressure" are the same cause and a repeating problem
is recognised as repeating.

Recording is deliberately narrow. `Record` rejects an incident that lacks a
target kind, target id, cause or summary, and records the same run again by
updating target, cause and summary without replacing the original event.
`Past` returns the target's recent incidents newest first, excluding the current
run, so an agent investigating an incident is shown genuine history rather than
its own work in progress.

History is bounded twice: at most 200 incidents are read for one target, and the
largest recurrence threshold the history can confirm is 100. The organisation's
threshold is a setting with a default of 5, bounded to 2 through 100, because one
incident is not a pattern.

`Finish` is where the module decides to escalate rather than just record:

1. It loads the incident for the run and stores the action outcomes, so the
   record shows what was considered and what happened to each action.
2. It counts incidents on the same target with the same cause.
3. If that count reaches the threshold it asks the wired `Proposer` for a
   root-cause fix, and returns the proposal text alongside the repeat count.

The escalation happens **regardless of action outcomes**. An action that
succeeded last time and failed this time changes nothing: what recurs is the
cause, and the point of a root-cause fix is that treating the symptom keeps
working until it doesn't. A run that recorded no incident is ignored, so
`Finish` is safe to call on every investigation.

`modules/runs` owns the caller side. Its `remember` step reads the run's judged
decisions, maps them to incident actions, and calls `Finish` with the
organisation's threshold. Root-cause proposals land in `modules/proposals`,
which keeps at most one open proposal per target and cause and gives it an
hourly verification schedule with an end condition and review date.

## Notes: what the platform remembers

Separate from incident history, the module also stores notes in four classes:
working context (one session and turn), episodic history and enterprise
retrieval (both per collection), and durable facts (a person or the org). A
conversation is given at most 200 notes so memory cannot crowd out the
conversation itself, while the reads a person makes to inspect their own memory
are unbounded.

Notes are minimised on write: a note is capped at 2000 characters, and anything
shaped like a credential assignment or an issued token is replaced with
`[redacted]` rather than stored. Deletions are recorded outside the database so a
restore can reapply them.

## Deliveries: per channel, retried

`modules/deliveries` holds **no approval state**. Approvals own the request and
its answer; deliveries only carries them. The composer, the dashboard chat box,
is the first channel, and every accepted connector that delivers messages is
another.

A message is a row, and each channel gets its own row for the same message, so
one channel failing does not hold back the others:

| Field | Meaning |
| --- | --- |
| `kind` | `notification`, `approval_request`, `approval_answer`, `change_request`, `change_request_withdraw` |
| `recipient_id` | Routes to that person's linked identities; empty broadcasts to every active channel |
| `key` | Idempotency key, so re-delivering the same key changes nothing |

`Notify` refuses a notification with no key for exactly that reason. A workflow
step that is replayed after a crash calls the same key and the person is not told
twice. `Send` hands text to a connector's `DeliverTo` with the key, and returns
only once the channel has accepted it.

The sender loop wakes on a queued message and otherwise waits for the next
attempt that is due, with a 30-second fallback that only covers a row another
instance queued or a wake that arrived while it was busy. A failed attempt backs
off up to 10 minutes and gives up at 150 attempts, roughly a day of trying. A
channel that rejects a message **permanently** ends it immediately rather than
retrying, so a malformed payload does not occupy the queue for a day.

Because each attempt is decided afresh, a retry after a backoff is judged again
rather than inheriting the earlier verdict.

The composer is read by cursor: `list-composer-messages` returns rows, and
`stream-composer` is a server-sent event stream that only says when to read,
with a 25-second heartbeat. A reconnecting client therefore cannot miss a message
that landed while it was away.

## How the three fit together

```
event ──► alerts.Observe (same tx) ──► open / resolve alert
   │
   └────► run starts ──► attach first run to alert
                          │
        run's remember ──► memory.Finish ──► proposals.ProposeRootCause
                          │
        run's findings ──► deliveries.Notify ──► composer + linked channels
```

The pattern repeats: the state change and the thing that records it share one
transaction, and everything a person is told goes through a keyed row that can be
retried without repeating itself.

## What to read next

<!-- openwiki: broken internal link [/events/ingestion.md] link "/events/ingestion.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Events: sources, capture, mappings, bindings and schedules](/events/ingestion.md)
  for where `Observe` is called and how the dispatcher's transaction is built.
<!-- openwiki: broken internal link [/approvals-and-proposals.md] link "/approvals-and-proposals.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Approvals and proposals](/approvals-and-proposals.md) for what happens when a
  judged action needs a person, and how a proposal carries the actions it will
  take.
