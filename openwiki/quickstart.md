---
type: guide
title: "Quickstart: finding your way around Archie"
description: A task-routing map from a question to the page and file that answers it, the core vocabulary in one table, the everyday commands, and the five rules that decide where a change belongs.
tags: [quickstart, orientation, navigation, vocabulary]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-a2371d6362e5db4bc834ad03
    resource: repo://CLAUDE.md
  - id: openwiki-source-06cf4c2a29e472e38e3b264a
    resource: repo://cmd/archie/main.go
  - id: openwiki-source-264a349efa16933369acd13c
    resource: repo://internal/platform/prompts/prompts.go
  - id: openwiki-source-5d5be213a58ef88bc2a53c7b
    resource: repo://modules/governance/access.go
  - id: openwiki-source-b037388e5af971aed9d4548e
    resource: repo://modules/runs/vocabulary.go
  - id: openwiki-source-84bf33f849f2a7d08e3c094c
    resource: repo://Taskfile.yml
  - id: openwiki-source-d07559bf83a00f630084ec15
    resource: repo://WORKFLOWS.md
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# Quickstart: finding your way around Archie

## What this repository is, in one paragraph

`archie-core` is event-driven intelligent automation. An event from a system is
matched to a workflow, the workflow runs an agent, and every action the agent
takes is judged before it runs. The result lands somewhere for review or action.
A repository is one possible input to a workflow, never the point of the product.
Everything ships as one binary, `archie`, built from `cmd/archie`.

## The vocabulary

The terms below are the ones the code and the interface use. Anything else is a
synonym to avoid.

| Term | What it is | Module |
| --- | --- | --- |
| **Source** | Where events arrive: a webhook endpoint with its verification and capture policy | `modules/events` |
| **Event type** | A named kind of event on a source, with a rule and an inferred schema | `modules/events` |
| **Mapping** | Named typed fields read out of a payload at dotted paths | `modules/events` |
| **Trigger** | The binding: source + event type + filter + mapping + workflow + inputs | `modules/events` |
| **Schedule** | A cron, interval or one-shot firing that starts a workflow | `modules/events` |
| **Workflow** | The stages of work, their inputs and outputs, and the agent profile | `modules/runs` |
| **Run** | One execution of a workflow, durable and resumable | `modules/runs` |
| **Step** | One element of a run's work | `modules/runs` |
| **Guard** | Something that sets a ceiling on how autonomously an action may run | `modules/judgement` |
| **Approval** | A person's answer to a held action, bound to the decision it was asked for | `modules/approvals` |
| **Proposal** | A change Archie proposes, judged when proposed and carried with its actions | `modules/proposals` |
| **Connector** | An extension package core runs in-process behind host functions | `modules/connectors` |
| **Delivery** | What Archie told a person, on one channel, retried until accepted | `modules/deliveries` |
| **Alert** | An operational alert followed through one vendor-neutral lifecycle | `modules/alerts` |
| **Note** | A durable thing Archie remembers | `modules/memory` |
| **Artefact** | Anything Archie writes that has versions, drafts and retirement | `modules/proposals/artefacts` |

The same names are the access vocabulary (`KindSource`, `KindTrigger`,
`KindWorkflow`, `KindRun`, `KindApproval`, `KindProposal`, `KindConnector`,
`KindDelivery`, `KindAlert`, `KindNote`, …) in `modules/governance`, which is a
useful cross-check: a concept that has no resource kind cannot be governed.

## Where to look for what

| Question | Page | Start reading |
| --- | --- | --- |
| How do I build, test or run it? | this page | `Taskfile.yml` |
<!-- openwiki: broken internal link [/architecture/binary-startup.md] link "/architecture/binary-startup.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| What runs when the binary starts? | [Binary startup](/architecture/binary-startup.md) | `internal/app/archie/run.go` |
<!-- openwiki: broken internal link [/architecture/repository-layout.md] link "/architecture/repository-layout.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| Where may this package import from? | [Repository layout](/architecture/repository-layout.md) | `.golangci.yml` (`depguard`) |
<!-- openwiki: broken internal link [/events/ingestion.md] link "/events/ingestion.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| Where does an event enter? | [Events](/events/ingestion.md) | `modules/events/events.go` |
<!-- openwiki: broken internal link [/runs/engine.md] link "/runs/engine.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| Where does a step run? | [The run engine](/runs/engine.md) | `modules/runs/context.go` |
<!-- openwiki: broken internal link [/runs/workflow-vocabulary.md] link "/runs/workflow-vocabulary.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| Which step types exist? | [Workflow vocabulary](/runs/workflow-vocabulary.md) | `modules/runs/vocabulary.go` |
<!-- openwiki: broken internal link [/runs/agent-execution.md] link "/runs/agent-execution.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| How does an agent reach a tool? | [Agent execution](/runs/agent-execution.md) | `modules/runs/sandbox_agent.go` |
<!-- openwiki: broken internal link [/judgement/guards.md] link "/judgement/guards.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| How is an action judged? | [Judgement](/judgement/guards.md) | `modules/judgement/judgement.go` |
<!-- openwiki: broken internal link [/governance/identity-and-access.md] link "/governance/identity-and-access.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| Who may call this endpoint? | [Governance](/governance/identity-and-access.md) | `modules/governance/engine.go` |
<!-- openwiki: broken internal link [/approvals-and-proposals.md] link "/approvals-and-proposals.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| How does an approval wait? | [Approvals and proposals](/approvals-and-proposals.md) | `modules/approvals/approvals.go` |
<!-- openwiki: broken internal link [/connectors/extensions.md] link "/connectors/extensions.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| How do I add a connector? | [Extensions](/connectors/extensions.md) | `modules/connectors/internal/pkghost` |
<!-- openwiki: broken internal link [/chat/conversations.md] link "/chat/conversations.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| How does the operator chat to it? | [Chat](/chat/conversations.md) | `modules/chat/turn.go` |
<!-- openwiki: broken internal link [/data/postgres.md] link "/data/postgres.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| How do I change the schema? | [PostgreSQL](/data/postgres.md) | `internal/platform/pg/migrations` |
<!-- openwiki: broken internal link [/operations/deployment.md] link "/operations/deployment.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| How do I ship it? | [Deployment](/operations/deployment.md) | `deployments/archie/` |
<!-- openwiki: broken internal link [/quality/gate-and-tests.md] link "/quality/gate-and-tests.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| The gate failed. What does it mean? | [The gate and tests](/quality/gate-and-tests.md) | `Taskfile.yml`, `.golangci.yml` |
<!-- openwiki: broken internal link [/architecture/legacy-services.md] link "/architecture/legacy-services.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
| What is the old multi-service code? | [Legacy services](/architecture/legacy-services.md) | `internal/app/archied` |

## Everyday commands

```bash
task build                       # bin/archie
task test                        # go test -short ./...
task check                       # the gate: CI runs exactly this
task fmt                         # go fix + golangci-lint --fix; adopt the output as-is
task dev                         # archie against the dev database, 127.0.0.1:8484, admin token "dev"
task wt:check                    # fix and check only the packages changed since main

go test -short ./modules/runs -run TestName     # one test
go build ./...                                  # compile everything
go vet ./modules/judgement/...                   # vet one package
```

`task dev:legacy`, `task dist` and `install.sh` still point at commands that no
longer exist. Use `task dev` and `task build`; see
<!-- openwiki: broken internal link [/architecture/legacy-services.md] link "/architecture/legacy-services.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
[Legacy services](/architecture/legacy-services.md) for the full list.

## Six things to know before changing anything

1. **There is one binary.** `cmd/archie` parses flags and calls
   `internal/app/archie`, which wires every module. A new command is a subcommand
   of `archie`, not a new binary.
2. **Modules own their API and their tables.** `modules/<name>` exposes an API
   package and hides everything in its `internal/`. Reach another module through
   its API package only. The new code never imports the old `internal/*` tree, and
   `depguard` fails the build if it tries.
3. **The model never runs git, and an action never runs unjudged.** If your change
   lets something act, it must go through `judgement`, and if it touches a
   repository it goes through the run engine's own steps.
4. **A crash loses no accepted work.** Anything that accepts work stores it before
   acknowledging it, and anything that does work is resumable from what was
   stored. If your change can acknowledge before it stores, it is wrong.
5. **A setting must work end to end.** A config field that parses but has no
   consumer is a bug, and a setting reachable only through a file or a flag is a
   defect: settings belong to a module in the control plane.
6. **Prompts are files.** Every instruction sent to a model lives in
   `internal/platform/prompts`, one file each.

## Where the docs and the code disagree

Two documents predate the deletion of the six services and are useful as history
rather than as description:

- `WORKFLOWS.md` describes step types the engine no longer has (`repo.*`,
  `command.run`, `gate.*`, `forge.*`, `review.*`) and implies parallel steps work.
  The closed vocabulary in `modules/runs/vocabulary.go` is the contract.
- `AGENTS.md` (a symlink to `CLAUDE.md`) still lists the six services as the things
  the binary replaces. They are gone from `cmd/`; their packages remain.

When sources disagree, the maintainer's instruction wins, then `AGENTS.md`, then
the code as it is in the tree, then GitHub issues, then everything else.

## Where to go next

<!-- openwiki: broken internal link [/architecture/repository-layout.md] link "/architecture/repository-layout.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Repository layout and module boundaries](/architecture/repository-layout.md) —
  read first if you are adding anything.
<!-- openwiki: broken internal link [/runs/engine.md] link "/runs/engine.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [The run engine](/runs/engine.md) and
<!-- openwiki: broken internal link [/runs/workflow-vocabulary.md] link "/runs/workflow-vocabulary.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
  [workflow vocabulary](/runs/workflow-vocabulary.md) — the core of what the
  product does.
<!-- openwiki: broken internal link [/judgement/guards.md] link "/judgement/guards.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Judgement](/judgement/guards.md) — the reason to adopt it.
