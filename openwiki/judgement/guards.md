---
type: system
title: "Judgement: guards, action types and autonomy"
description: How a concrete action is judged before it runs, why hard rules refuse first and every guard sets a ceiling, the ten guards compiled into core, and how an action type earns or loses autonomy through people's answers.
tags: [judgement, guards, autonomy, actions, decision]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-6cde722544846ca293cad807
    resource: repo://modules/judgement/autonomy.go
  - id: openwiki-source-03cdc3dc41d5fdb18418b6f0
    resource: repo://modules/judgement/compiled.go
  - id: openwiki-source-38e2f32d8a6c531072fd767e
    resource: repo://modules/judgement/internal/guards/guard/guard.go
  - id: openwiki-source-1da7ec77a51852441c47dc8c
    resource: repo://modules/judgement/internal/guards/policy/policy.go
  - id: openwiki-source-ef87265026aba2d1024e0bc7
    resource: repo://modules/judgement/judgement.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# Judgement: guards, action types and autonomy

`modules/judgement` answers one question and enforces its own answer:

> decides whether a concrete action runs, and runs only the action it judged.
> Hard rules refuse first; every guard then sets a ceiling, and the action runs
> at the lowest one. Each decision is recorded with every verdict, so the run's
> trail and the action type's history can read it.

Two properties are unusual enough to state plainly. An action is a **concrete
operation on a concrete target**, not a category: `Assess` resolves the target
first and judges what came back. And the module does not hand the action to
someone else to run; `Execute` and `ExecuteApproved` are how it runs.

## The five levels

| Level | Meaning |
| --- | --- |
| `ActQuietly` | Run it, say nothing |
| `ActAndTell` | Run it and report it |
| `ProposeAndWait` | Ask a person, then run it on approval |
| `Escalate` | Ask, and the answer also needs policy authority |
| `Never` | Refused; no answer can authorise it |

`Level.Runs()` is true only for `ActQuietly` and `ActAndTell`, so every check
that asks "may this run unattended?" is one call, and the ordering (`Never` is
the highest value) makes `Lowest` a plain minimum.

## Assessing an action

```
Assess(connector, action, input)
 ├─ resolve the target through the connector   → the exact target and its effect
 ├─ build the Action (name, canonical digest, target, effect)
 ├─ decide
 │    ├─ chat prohibition?      → Never, with the rule named
 │    ├─ every hard rule        → Never, with the refusing rule
 │    └─ every guard in parallel, each under its own timeout
 │         └─ level = lowest non-advisory ceiling
 ├─ attach the connector calls made while resolving
 └─ record the decision
```

Judging the same key again returns the recorded decision rather than judging
twice, so a replayed step does not re-ask a guard.

Two details matter in `decide`:

- **A hard rule short-circuits everything.** Its refusal produces a `Never`
  decision with no verdicts at all, because no guard has anything to add to a
  refusal that is already absolute.
- **Advisory verdicts set no ceiling.** Their findings are recorded and shown,
  but they cannot raise the level. That is what lets a guard ship advisory while
  its own evaluation results are still being established.

The level starts at `ProposeAndWait` and is only lowered by actual ceilings. With
no guard setting one, the default is to ask, not to act.

A held action may additionally be marked as needing a change request, and only
when the level is between `ActAndTell` and `Never`, because a change request is a
way to approve and a permitted action needs no approving.

## The ten compiled guards

`CompiledGuards` returns them in a fixed order, each wrapped with the build's
version and digest so a verdict can name which code produced it:

| Guard | What it sets a ceiling on |
| --- | --- |
| `impact` | How much the action reaches: target count, data class, owner |
| `reversibility` | Whether the effect can be undone |
| `precedent` | The level this action type has earned |
| `provenance` | Where the run came from |
| `timing` | Whether the organisation's calendar holds changes now |
| `cost` | Budgets per run and per day |
| `freeze` | Whether the action's class is frozen |
| `integrity` | A deterministic lens over the action's input |
| `policy` | The organisation's plain-language rules, read by a judge model |
| `confidence` | Whether the evidence the agent read supports the action |

They are ordinary Go in `internal/guards/<name>`, and the `compiled-guards` lint
rule confines them to the standard library, the `guard` package and `uuid`. A
guard therefore reaches no database, no other module's API and no network except
through the lookups it was constructed with.

Three of them call a model: `integrity`, `policy` and `confidence`. Their
instructions are files in `internal/platform/prompts/guards`, and each ships an
`eval_result.json`. The `policy` guard's doc states the rule that follows from
it:

> The guard is advisory, its verdicts recorded and no ceiling set, until the
> evaluation result shipped with it shows the judge model passing its threshold.

That is how "a model may influence a ceiling" stays a claim with evidence behind
it rather than a default.

Extension guards are appended after the compiled ones, and each verdict from one
is recorded as its own audit event tied to the package digest that answered.

## Owner comes from one place

`Decision.Owner()` reads the owner from the **impact** guard's verdict, falling
back to the facts it observed. Nothing else can supply it:

> Only the built-in guard's word counts, so an extension can't name who is asked.

That matters because the owner decides who an approval request goes to first. If
any guard could name them, a third-party guard could route an approval to
itself.

## Running only what was judged

`Execute` refuses in a fixed order, and every refusal is a different error so the
caller can tell them apart:

| Condition | Error |
| --- | --- |
| Chat prohibition applies | `ErrRefused` |
| Level is `Never` | `ErrRefused`, naming the refusing rule |
| Level does not run | `ErrHeld at <level>` |
| Input no longer hashes to the judged digest | `ErrAltered` |
| A dry run of an action that changes something | `ErrDryRun` |

`ErrAltered` is the whole reason the digest exists. The connector is invoked with
`Digest` set, and `pkghost` re-checks it, so an action that changed between
judgement and execution is refused on both sides rather than being silently
substituted.

`ExecuteApproved` adds one condition: the approval must cover the decision.
"A refusal still refuses, and an approval that names another decision or another
action runs nothing." The chat prohibition is re-checked here too, so a held chat
action stays prohibited whatever approval it acquired.

A dry run is refused specifically when the effect is not read-only **and** the
target is not disposable. A dry run of a scratch action is therefore allowed to
do its work, which is what makes a dry run useful.

## Failure tightens, it never loosens

`invoke` runs the action and, on failure or an unconfirmable outcome, drops the
action type to `ProposeAndWait` at once, whatever level it ran at. Two exemption
cases are deliberate: a shutdown cancels the call without the action having gone
wrong, and a dry run's failure is not evidence about the action type.

A failed action still returns its output alongside the tightening error, so the
caller keeps what happened.

## How autonomy is earned

An action type groups the actions that share an autonomy level. Its standing is
three values: the level, the approvals counted since the level last changed, and
the level a pending autonomy proposal would set.

```go
func (s standing) after(e event, need int) (next standing, propose bool)
```

The transition table is the whole policy, and it is deliberately asymmetric:

| Event | Effect |
| --- | --- |
| `approved` | Count one. At `need` in a row, propose **one level up**, unless the type is already `ActQuietly` or `Never` and unless a proposal is already pending |
| `denied` | Drop to `max(level, ProposeAndWait)` and reset the count |
| `failed` | Same as denied |
| `proposalApproved` | Take the proposed level, but only if the type has not moved since; reset the count |
| `proposalRefused` | Reset the count, keep the level |

The doc comment states the principle: "Autonomy is lost at once and earned only
through a person: a denial or failure never loosens an action type, and approvals
never loosen it themselves."

So approvals only ever *propose*. The proposal goes to a person as an approval
<!-- openwiki: broken internal link [/approvals-and-proposals.md] link "/approvals-and-proposals.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
request ([approvals](/approvals-and-proposals.md)), with the approvals that
earned it as evidence and a deadline for the answer. An approved proposal that
does not actually loosen the level says so in its reply rather than implying it
worked.

`proposalApproved` checks `s.level == s.proposedLevel+1` because the proposal
"answers the level it was proposed from": an action type that moved since stays
where it is, so a stale proposal cannot lift a type that was tightened while the
question was open.

## What gets recorded

A `Decision` carries the action, its level, every verdict, the observed facts, the
refusing rule if any, whether it needs a change request, the calls made while
resolving and invoking (request and response, credentials removed), and whether
it was a dry run.

Dry decisions "count toward nothing: not spend, not an action type's history",
which is what lets `decide` steps and previews ask for a judgement without
spending autonomy.

`ForRun` returns a run's decisions in order, which is what `memory.Finish` reads
to record an incident's action outcomes and what the run's decision trail shows.

## Where to look

<!-- openwiki: broken internal link [/approvals-and-proposals.md] link "/approvals-and-proposals.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Approvals and proposals](/approvals-and-proposals.md) for what happens at
  `ProposeAndWait` and how an autonomy proposal is answered.
<!-- openwiki: broken internal link [/governance/identity-and-access.md] link "/governance/identity-and-access.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Governance, accounts and access control](/governance/identity-and-access.md)
  for the separate question of whether a person may call an operation at all.
<!-- openwiki: broken internal link [/runs/agent-execution.md] link "/runs/agent-execution.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Agent execution: sandboxes, containers and prompts](/runs/agent-execution.md)
  for where a workflow's actions reach `Assess`.
