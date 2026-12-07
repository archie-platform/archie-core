---
type: system
title: Approvals and proposals
description: How a judged action that needs a person waits for an answer, how the request is bound to the decision and action digest it was raised for, and how a proposal carries exactly the actions its approver saw so approving it approves nothing else.
tags: [approvals, proposals, autonomy, segregation-of-duties, escalation]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-82d89282a1f04a9a76c5d7e9
    resource: repo://modules/approvals/approvals.go
  - id: openwiki-source-69916a5e3fffdf9757eb6e3c
    resource: repo://modules/approvals/escalation.go
  - id: openwiki-source-e3f002de4bad5f5156b5a826
    resource: repo://modules/governance/path.go
  - id: openwiki-source-145c482ec0f5884f4c5a6a33
    resource: repo://modules/proposals/binding.go
  - id: openwiki-source-590f3a35c4eb4b1dd2a59844
    resource: repo://modules/proposals/proposals.go
  - id: openwiki-source-08c3b5b3ef64ace9522645d9
    resource: repo://modules/runs/proposal.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# Approvals and proposals

Judgement decides an action needs a person. Two modules then hold the work: an
**approval request** stops a run and asks someone to answer it, and a
**proposal** asks someone to approve a change Archie wants to make, together
with the actions that change requires.

Both rest on the same primitive. An approval is a set of bindings, each naming a
decision ID and the digest of the action that decision judged. Anything that
cannot produce a binding cannot count as an approval, and nothing else has to
check.

```
judgement.Decision { ID, Action.Digest, Level }
                              │
approvals.Request ────────────┤ Actions: [{DecisionID, Digest}, ...]
                              │
judgement.Approval { Bindings: [{DecisionID, Digest}], By, ByID, At }
```

## Approvals: the request

A request is raised for one action, a sequence of actions, or a proposed increase
in autonomy. `Kind` distinguishes the action case from the autonomy case,
because no run waits on an autonomy proposal.

`Ask` takes the run ID, the wait key, the judged decisions and the escalation
path, and does the following in one go:

- **Folds the steps.** `buildSteps` takes the strictest judgement level across
  the decisions and ORs the change-request and passkey flags. An escalately
  judged action therefore drags the whole request up to the strictest step.
- **Sets one deadline for the request** (the sum of the path's step deadlines)
  and a separate deadline for the current step. The request deadline does not
  reset when it escalates.
- **Decides the answer route.** If judgement required a change request and a
  change-request connector is configured, the request opens an external change
  request instead of messaging approvers. Otherwise it goes out as an
  `approval_request` delivery to the current approver.
- **Records who initiated it**, for four-eyes segregation of duties.

The states are `pending`, `approved`, `denied`, `expired` and `discarded`. A
settled request cannot be answered again (`ErrAnswered`), and an approval that
arrives after the deadline is `ErrExpired`, not an approval.

### Who may answer

`channelAnswerer` resolves the channel account that answered, and refuses in
distinct ways so the caller can say something useful:

| Refusal | Meaning |
| --- | --- |
| `ErrUnlinked` | The channel account isn't linked to any account |
| `ErrNotApprover` | The account's access doesn't allow this request |
| `ErrNotSignedIn` | The bootstrap admin token is not a person who may approve |
| `ErrNeedsFreshAuthentication` | The action is irreversible and the answer carried no passkey assertion |
| `ErrSelfApprovalForbidden` | The initiator tried to approve their own action under SoD |

The access check is the same one used everywhere else: `ActionApprove` on the
approval resource, plus `ActionManagePolicies` when the request is an autonomy
proposal or an escalated action, because those change what the organisation
lets Archie do. A refusal is recorded and audited rather than silently dropped,
and `Settle` returns `false` with no error for the cases where retrying the same
answer cannot help (missing, expired, already answered).

### Escalation

An unanswered request advances along `governance.EscalationPath`: the target's
owner first when one is known, then the organisation's default owner, then each
member on the configured escalation path. A member the access policies don't let
approve is left out, so the request never lands with someone who could not
answer it.

`Escalate` sends the next prompt **before** updating the request, with a key
derived from the step number. If the update then fails, retrying with the same
key sends nothing twice and still moves the request on.

`Expire` records a timeout without reducing the action type's autonomy: only an
actual answer teaches the system anything about the approver's tolerance.

### What an answer does

For an action request, the answer carries the bindings and wakes the run waiting
on the key. Denials are counted immediately; approvals are counted only when
execution is imminent, so an approved-then-discarded action does not push the
action type's autonomy up.

Once enough consecutive approvals accumulate, `actionTypes.Approved` returns an
autonomy proposal. That becomes a second kind of request, sent as a message with
no run waiting on it. Raising an autonomy request that then fails to send cancels
the proposal, so a later approval can propose again rather than being blocked by
a stale pending proposal. An approved autonomy proposal that does not actually
loosen the level says so in the answer, rather than implying it worked.

## Proposals: the change

A proposal is a change Archie wants to make, with its evidence. There are five
kinds: an artefact, a root-cause fix, a trigger, a workflow change, and a policy
change.

The invariant is that **a proposal is judged when it is proposed, and shown with
its decisions**. `Propose` judges each action as it records it, so the person
approving sees the exact decisions that will govern execution. That is why the
binding check exists:

```
bind(proposal, actions, decisions) fails when:
  - the proposal isn't approved, or has no answered_at / answered_by_id
  - an action has no recorded decision
  - the recorded decision's level is Never (refused)
  - the action's input no longer hashes to the stored digest
  - the decision's own digest differs from the stored digest
```

Any one failure refuses the whole set: an action changed after it was shown gets
no approval, and so none of the proposal's actions run. "Approving the proposal
approves exactly those actions, which a run then takes once."

`NewProposal` refuses a titleless, summary-less, wrongly named or unparsable
change up front. The same shape of refusal shows up later: `readyToApprove`
refuses an approval that could not be applied, such as a trigger whose name or
workflow name is taken, so the person cannot approve something that will then
fail.

### Who must approve what

`Needs` is decided by kind, not by the proposer:

| Kind | Needs |
| --- | --- |
| policy change | `authority`, a person who may manage policies |
| everything else | `owner`, the person who answers for the target |

`mayAnswer` resolves that through the access evaluator on the proposal resource,
using the owner the judged decisions name.

### Approval is durable even when applying fails

`Approve` answers the proposal, then applies it. If applying fails, the approval
stands: the error is logged and the work loop finishes the approved proposal
later. `apply` dispatches by kind and then waits for the actions to settle
before publishing. Every step of that is idempotent, so a retry after a crash
never repeats an effect.

Rejection requires a reason (`ErrReasonRequired`), and the rejected proposal
stays as the record of why. An irreversible change needs a passkey confirmation
before approval, the same fresh-authentication rule the action path uses.

### Root-cause fixes

The most elaborate kind, because it comes from
<!-- openwiki: broken internal link [/alerts-and-memory.md] link "/alerts-and-memory.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
[incident memory](/alerts-and-memory.md) rather than a person:

- A request for the same target and cause while one is already open does not
  create a second proposal. `refreshOpen` updates the open one with the newer
  evidence and returns it, so a cause that keeps recurring does not flood the
  queue.
- The proposal carries an hourly verification schedule with an end condition and
  a review date, so "fixed" is something the platform checks rather than
  something it asserts.

## The run side

`modules/runs` consumes both. A step that needs approval calls into the approval
module and parks on the run's wait key; the key is what lets a channel answer
resume the right run. A proposal-driven run reads `ApprovedActions`, which
returns the proposal's actions **only while the proposal is approved**, each
already carrying its decision and its single binding. The run then executes each
action against the binding it was handed.

## Where to look

<!-- openwiki: broken internal link [/judgement/guards.md] link "/judgement/guards.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Judgement: guards, action types and autonomy](/judgement/guards.md) for what
  produces a decision and the level that decides whether it can run alone.
<!-- openwiki: broken internal link [/alerts-and-memory.md] link "/alerts-and-memory.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Alert lifecycle, incident memory and deliveries](/alerts-and-memory.md) for
  the incident history that produces root-cause proposals, and the channel that
  carries the request.
<!-- openwiki: broken internal link [/governance/identity-and-access.md] link "/governance/identity-and-access.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Governance, accounts and access control](/governance/identity-and-access.md)
  for `EscalationPath`, the owner lookup and the access evaluator both modules
  call.
