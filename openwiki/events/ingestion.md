---
type: system
title: "Events: sources, capture, event types, mappings and triggers"
description: How a webhook reaches Archie, how it is verified before a connector sees it, how a payload becomes a typed event that is stored before acknowledgement, and how triggers, schedules and unmatched-event groups turn those events into runs.
tags: [events, ingestion, webhooks, hmac, triggers, mappings, schedules]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-481932e983ad0b1fe81aae3f
    resource: repo://modules/events/api_sources.go
  - id: openwiki-source-89b5198191526e745ad18738
    resource: repo://modules/events/capture.go
  - id: openwiki-source-19448e462f0495f2a0d362a7
    resource: repo://modules/events/events.go
  - id: openwiki-source-db6781dbb639bf55d503f55d
    resource: repo://modules/events/grouping.go
  - id: openwiki-source-6f8786590eef32e58c4081ed
    resource: repo://modules/events/internal/expr/expr.go
  - id: openwiki-source-f370a17b0c35bbaa801d06db
    resource: repo://modules/events/internal/match/match.go
  - id: openwiki-source-429b88ff9cc689032a111d01
    resource: repo://modules/events/schedule.go
  - id: openwiki-source-37003e2bce98e33767dad106
    resource: repo://modules/events/verify.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# Events: sources, capture, event types, mappings and triggers

`modules/events` is how Archie hears. Its package doc is the whole flow in four
sentences:

> sources deliver payloads, a connector turns each verified payload into typed
> events, and every event is stored before it is acknowledged. A source whose
> connector holds its own connection (a chat long poll) streams its events
> instead, resuming from a stored cursor. A dispatcher then claims each new
> event, settles an approval it answers, links a resolve to what it resolves, and
> starts a run for every trigger it matches.

## The documents a source is made of

The vocabulary in the README maps onto five stored things:

| Concept | Stored as | API |
| --- | --- | --- |
| Source | endpoint, verification scheme, secret, capture policy | `/api/sources` |
| Capture | one kept delivery: payload and safe headers | `/api/captures` |
| Event type | a named kind of event on a source, with a rule and inferred schema | `/api/event-types` |
| Mapping | named typed fields read out of a payload at dotted paths | `/api/mappings` |
| Trigger | the binding: source + event type + filter + mapping + workflow + inputs | `/api/triggers` |

Schedules, events and unmatched-event groups have their own endpoints too
(`/api/schedules`, `/api/events`, `/api/groups`).

A source's signing state is one of `signed` (HMAC), `token`, `unsigned` or
`unsigned_pending_approval`. An unsigned source does not simply work: it waits
for a person to approve it, and `approve-source-unsigned` needs the approve
action rather than the update action, because accepting unverified traffic is not
a configuration change.

Rotating a source's secret is its own operation gated on `ActionReadSecret`, and
the new secret is returned once.

## Verification happens before parsing

`intake` is the webhook handler, mounted at `POST /hooks/{sourceID}` and at
`POST /hooks/{path}` so issued URLs keep working without letting an alias shadow
a UUID route.

```
intake
 └─ accept
     ├─ resolve the source          unknown source → 401 (same as a failed check)
     ├─ token: compare SHA-256 before the body is read
     ├─ HMAC:  verify sha256 over the raw body, constant time
     ├─ source's delivery policy    (address, trusted proxies)
     └─ connector.Parse             only now does a package see the body
 └─ save                             store every event, count duplicates
 └─ 202 {stored, duplicates}
```

Three properties come out of that ordering:

- **A delivery that fails verification is rejected with 401 before the connector
  sees its body.** A package never gets to decide whether an unsigned request
  was legitimate.
- **An unknown source and a failed verification get the same response**, so a
  caller cannot use the response to discover which webhook paths exist.
- **The HMAC check compares the digest in constant time** and requires the
  configured prefix. Its error text names the scheme and never a secret or a
  signature, so it is safe to log.

Headers kept with a capture are filtered: the source's own signature header is
dropped, and so is any header whose name contains `authorization`, `cookie`,
`token`, `secret`, `password`, `key` or `signature`. A capture is evidence, not a
credential store.

`save` stores all events from one delivery and counts a redelivery as a duplicate
rather than dispatching it again: the store's uniqueness constraint is what makes
a sender's retry harmless.

## The two shapes of a source

Most sources are webhooks. A source whose connector holds its own connection (a
chat long poll) **streams** its events instead: the module keeps a listener per
such source, and each batch is stored with the cursor the connector handed back,
so a restart resumes from where it stopped rather than replaying or skipping.

`Connector` is deliberately small, and the events module needs nothing else of
it:

```go
type Connector interface {
    Parse(ctx, body, headers) ([]connectors.Event, error)
    Listens() bool
    Listen(ctx, cursor, store func(events []connectors.Event, cursor string) error) error
}
```

## Dispatch

One loop does the work. `Work` maintains three wake channels (dispatch, schedule,
listener) and computes how long to sleep rather than ticking on a fixed interval;
a write pokes the relevant channel.

`dispatchOnce` claims an event and, inside a single transaction:

1. **Built-in answers first.** An event that answers an approval request is
   settled, and the run waiting on it resumes. Nothing else runs for that event.
2. **Link.** A resolve event is matched to what it resolves.
<!-- openwiki: broken internal link [/alerts-and-memory.md] link "/alerts-and-memory.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
3. **Observe the alert.** The [alerts module](/alerts-and-memory.md) opens or
   resolves the alert in the same transaction, so an event is never dispatched
   without its alert change.
4. **Find the triggers** for the source and declared event type, drop the ones
   not armed, and fire each.

Firing is where a trigger becomes a run. `fire` loads the trigger's mapping,
checks the filter, evaluates the CEL `when` and the CEL input expressions, and
starts the run with

```go
Key: e.ID.String() + ":" + t.ID.String()
```

That key is the idempotency guarantee: the same event cannot start the same
trigger's run twice, so a redelivery or a retry after a crash is harmless. The
run also gets a deadline when the trigger sets `within_seconds`, anchored to when
the event occurred rather than when it was received.

A trigger that matched but could not start a run records **why**: the outcome,
a code, the workflow, and the detail. That is what the dashboard shows instead of
an event that appears to have vanished.

Triggers also gate on access: `runs.Start` returning `ErrDenied` is logged and
recorded as a denied outcome rather than retried.

## Filters, conditions and field extraction

Three small packages do the matching, and each has one job:

- `internal/match` decides whether an event's fields satisfy a trigger's filter,
  comparing every filter entry to the event field at its dotted path
  (`labels.alertname`). An empty filter matches every event.
- `internal/mapping` reads named, typed fields out of a payload, and reports the
  reason when a field is missing, null or the wrong type, rather than producing a
  silently wrong input.
- `internal/expr` compiles and evaluates the CEL `when` condition and the CEL
  workflow input expressions, and can report which event fields an expression
  reads, which is what dependency tracking uses.

One filter key is special: `alert.state`. It matches the state of the alert the
event opened or resolved, rather than a field of the event, so a trigger can fire
on "an alert just resolved" without the payload having to say so.

## Schedules

A schedule stores a cron, interval or one-shot spec and the workflow it starts.
Firing is a claim, not an insert:

```
ClaimScheduleSlot(schedule, scheduledFor, nextRunAt, now, staleAfter)
```

The claim moves the slot forward conditionally, so two instances cannot both fire
the same slot; a claim older than `staleAfter` is considered abandoned and may be
claimed again, so a crash between claim and completion loses no slot. The run key
is `schedule:<id>:<slot in RFC3339Nano>`, which makes the same slot idempotent
even if the claim is somehow repeated.

Each firing records a `schedule.tick` event, so a scheduled run has the same
evidence trail as a webhook one, and the fields `schedule_id`, `slot` and
`schedule` are available to the workflow's expressions.

A schedule can retire itself. `end_condition` may set `until`, `max_runs`,
`clean_runs_consecutive` or `done`, and `EvaluateEndCondition` retires the
artefact when it is met. `max_runs` depends only on the durable executed count,
while `clean_runs_consecutive` reads the pruned run history, which is why the two
are evaluated differently.

`WORKFLOWS.md` still describes schedules as firings captured on a reserved
`schedule` source with a `Schedule fired` event type and a `schedule-fired`
mapping. The code in this module is the artefact-and-slot model above; where the
two disagree, the code wins.

## Unmatched events become groups

An event no trigger matched is not dropped. It is grouped by the source's key
fields (defaulting to `alertname`, `name`, `labels`, `severity`, `service`,
`host`, `instance`), and a group is what
<!-- openwiki: broken internal link [/approvals-and-proposals.md] link "/approvals-and-proposals.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
[proposals](/approvals-and-proposals.md) can turn into a draft trigger with
evidence attached. `preview-trigger`, `dry-run-trigger` and
`preview-mapping` let an operator see what a rule would have done against stored
events before it is armed.

A trigger that waits for approval is not armed: `approve-trigger` needs the
approve action, `pause-trigger` and `resume-trigger` move it between armed and
waiting, and `revert-trigger` publishes a new version reverted from an earlier
one. A mapping needs the source's payload kept, so turning capture off is refused
while any trigger maps that source's payload.

## Where to look

<!-- openwiki: broken internal link [/alerts-and-memory.md] link "/alerts-and-memory.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Alert lifecycle, incident memory and deliveries](/alerts-and-memory.md) for
  what `observeAlert` writes and how a resolved alert stops its run.
<!-- openwiki: broken internal link [/runs/engine.md] link "/runs/engine.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [The durable run engine](/runs/engine.md) for what `runs.Start` does with that
  key.
<!-- openwiki: broken internal link [/connectors/extensions.md] link "/connectors/extensions.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Extension packages, host functions and egress](/connectors/extensions.md) for
  what happens inside `connector.Parse`.
