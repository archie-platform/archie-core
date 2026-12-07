---
type: "Reference"
title: "The durable run engine"
openwiki_generated: true
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-efd2fcd9a8b44eac3666cd51
    resource: repo://modules/runs/concurrency.go
  - id: openwiki-source-4bf20e2bc98d369f18f6ebf3
    resource: repo://modules/runs/context.go
  - id: openwiki-source-0e67cba5d8ed966ffc7199b1
    resource: repo://modules/runs/health.go
  - id: openwiki-source-fb0eaa38e96eb9d0aeb87e88
    resource: repo://modules/runs/internal/store/store.go
  - id: openwiki-source-819831fffcdb31973f206cc0
    resource: repo://modules/runs/retry.go
  - id: openwiki-source-07aa3ced7e4351fef6426bf3
    resource: repo://modules/runs/runs.go
  - id: openwiki-source-78be8350c3ed21d25c9aef66
    resource: repo://modules/runs/stages.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---


# The durable run engine

`modules/runs` executes a stored workflow document step by step. Its package doc
states the two promises:

> each step's result is saved before the next starts, so after a crash the run
> replays from saved results without repeating a finished step. Every write is
> fenced by the worker's lease.

Everything else in the module follows from those two sentences.

## A run's states

| State | Meaning |
| --- | --- |
| `queued` | Waiting to be claimed |
| `running` | A worker holds its lease |
| `waiting` | Sleeping until `wake_at`, or waiting for a signal under `waiting_for` |
| `waiting_approval` | Ended waiting for a person |
| `parked` | Stopped for a person, who retries it from a step |
| `succeeded`, `failed`, `cancelled`, `declined` | Ended |

## Claiming

One SQL statement is the whole claim protocol:

```sql
claimable = (state = 'queued')
         OR (state = 'waiting' AND wake_at  <= now())
         OR (state = 'running' AND lease_expires_at < now())
AND (repository IS NULL OR no running run holds it)
```

`Claim` takes the oldest claimable row `FOR UPDATE SKIP LOCKED` and writes a lease
token, an owner and `lease_expires_at` in the same statement. Three consequences:

- **A crashed worker's run becomes claimable again** when its lease lapses,
  because a running row with an expired lease is claimable. No separate recovery
  process is needed.
- **`SKIP LOCKED` only keeps claimers from waiting on each other.** Correctness
  rests on the lease token, not on the lock: every later write is conditional on
  the token still being the run's, and a lost lease comes back as `ErrLeaseLost`.
- **A repository is held by at most one running run.** A second claim on the same
  repository finds nothing (`repositoryHeld`), so a run that needs a checkout is
  never half-shared. The same predicate is what `QueueDepth` counts, so the
  metric and the claim agree exactly.

`NextDue` answers "when is there anything to do" from the database clock, not the
host's, so a host clock running ahead cannot fire a run early.

## Leases

`execute` starts a lease keeper that renews at a third of the TTL. A renewal that
fails, or returns false, cancels the run's context, so the run stops as soon as it
notices rather than carrying on without a fenced writer. The engine reports
"lease not renewed" rather than "finished", which is the difference between a
lost lease and a completed run.

## The journal

`Context.Step` is how a step runs, and it is the mechanism behind "does not
repeat a finished step":

```go
func (rc *Context) Step[T any](name string, fn func(ctx, key string) (T, error)) (T, error)
```

1. `advance` picks the next sequence number, which is the step's position in the
   run — not its id. A step is identified by where it is, so two steps of the same
   type cannot collide.
2. If the sequence number already has a saved result, it is **replayed** and `fn`
   is never called.
3. Otherwise `fn` runs with a key of `runID:seq`, which is the idempotency key
   every effect under it uses.
4. The result is recorded before the function's value is returned. If another
   holder recorded it first (`ErrStepExists`), that holder's result is the one
   that counts and is reloaded.
5. The **recorded** value is handed back, not what `fn` returned, because
   encoding can rewrite it (raw JSON is compacted) and a resumed run must see
   exactly what the earlier one saw.

That last point is the difference between a replay that works and one that
silently changes behaviour.

A step that suspends (a durable wait, a sleep) or loses its lease records nothing,
so it is retried on the next claim rather than being mistaken for a finished step.

## Workers, concurrency and idling

`Work` starts `MaxRunConcurrency` (64) workers and two more goroutines: one
watching the operator's concurrency setting, one sweeping for due runs.

The **gate** is what lets the limit change without the pool changing size: the
engine always has 64 workers, and the gate decides how many may claim. A run holds
its slot until it ends, so lowering the limit lets in-flight runs finish and holds
new claims until enough have.

Idling is designed rather than incidental:

- A worker that finds nothing to claim parks on the store's wake, which the store
  sends after a commit that makes a run claimable.
- The sweep waits until a parked run's `wake_at` or a lapsed lease is due, with a
  30-second fallback for a run that became claimable in a way no in-process poke
  announced, and a 1-second retry when a run is due but nothing claimed it (which
  happens while another run holds its repository).

So an idle engine runs one due query per fallback rather than one claim per
worker per second.

## Permission is rechecked on every claim

`mayExecute` re-checks on **each** claim that the workload principal may still run
the workflow. A new run, a retry, and a resume after a crash or a wake-up all pass
through it. A run whose access was withdrawn while it was queued does not start,
which is the only place that check can be made reliably.

## Ending

`execute` turns the outcome into one of four endings:

| Outcome | Result |
| --- | --- |
| `ErrCancelled` | `cancelled` |
| Any other error | `failed`, with the error |
| A step that set an ending | That ending's state, detail and outputs |
| Otherwise | `succeeded`, with the result |

A panic in workflow or step code is recovered in `invoke` and becomes a failure of
that run rather than of the process.

A park is deliberately reported as an error on the span even though no call
failed, so the trace shows the run did not finish cleanly. A run that parked is
one a person has to act on, and hiding that behind a green span would misreport
it.

## Waiting, cancelling and retrying

- **`Sleep`** suspends the run durably until a duration has passed since the step
  first ran, so a restart during the wait resumes at the same point rather than
  restarting the wait.
- **`Wait(key, timeout)`** suspends on a signal. If a signal with that key already
  arrived, the run is re-queued immediately instead of waiting.
- **`Cancel`** asks a run to stop along with every run it started through
  `workflow.call`, and records who asked. A run that already ended is refused with
  `ErrEnded`.
- **`Retry`** queues a parked run to run again from a top-level step, named by its
  id or, without one, by its type and position. "The steps before it keep their
  results", which is what makes a retry a resume rather than a restart. A run that
  is not parked, or that never reached the named step, gets `ErrNotRetryable`.

Step-level retry is separate: `retry.attempts` counts every run of the step
including the first, bounded at 10, and `retry.backoff` is the wait between
attempts. The retry mark records `wake_at` when the entry is **first** recorded,
so a restart during a backoff resumes at the same time instead of starting the
wait again.

One class of failure never retries: `ErrOutcomeUnknown`. The effect may already
have happened, so retrying could double it. That rule is stated in code, not in
documentation:

```go
// An unknown outcome never does: the effect may already have happened (R15).
func retryable(err error) bool {
    return stepFailed(err) && !errors.Is(err, ErrOutcomeUnknown)
}
```

## Child runs

`StartFor` starts a run against a parent, records the start as the parent's own
action, and links the child so its ending signals the parent under the key of the
call site. `call_depth` records how many `workflow.call` steps lie between a run
and the root, which is what makes the depth visible in the data rather than
inferred.

The `workflow.call` step's id is the key of the call, so a retried call site
returns the child already started instead of starting a second one.

## What a run records

- **Steps**: one row per sequence number with its outcome, result and error. This
  is the journal and the trail at once.
- **Stages**: how far each top-level step of the document has got (`pending`,
  `running`, `waiting`, `succeeded`, `failed`, `skipped`, `cancelled`), with its
  summary and target, for the dashboard.
- **Decisions**: via `judgement.ForRun`, in the order they were made.
- **Approval sequences**: one approval can cover a list of steps, and each step
  runs under its own binding. A sequence that stops marks its later steps "not
  run" rather than leaving them looking skipped.

`RunCounts` reports queued, running, waiting, waiting-approval and parked, and
`RunnerHealth` reports the current worker limit and the last claim failure, which
is what an operator sees on the runners page.

## Where to look

<!-- openwiki: broken internal link [/runs/workflow-vocabulary.md] link "/runs/workflow-vocabulary.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Workflow definitions and the step vocabulary](/runs/workflow-vocabulary.md) for
  the document a run executes.
<!-- openwiki: broken internal link [/runs/agent-execution.md] link "/runs/agent-execution.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Agent execution: the in-process loop and the sandboxed agent](/runs/agent-execution.md)
  for what happens inside an agent step.
<!-- openwiki: broken internal link [/judgement/guards.md] link "/judgement/guards.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Judgement: guards, action types and autonomy](/judgement/guards.md) for the
  decision a step asks for before it acts.
