# Product

<!-- impeccable:product-schema 1 -->

## Platform

web

## Users

Archie's audience comes in two stages.

1. **Now: the solo operator.** An infrastructure or IT operations engineer who
   runs their own estate of VMs, containers and on-prem hosts and self-hosts
   Archie. They want day-2 operations handled without babysitting: disks
   filling up, alerts firing, routine maintenance. They use the dashboard on
   desktop and phone, and talk to Archie through chat channels.
2. **Next: the IT operations team.** A team inside an organisation where an
   application owner (recorded in the CMDB) approves production changes on the
   servers that belong to their application. Governance, audit and risk
   controls decide whether the team adopts it.

## Product Purpose

Archie is event-driven agentic automation. It hears an event (an alert, a
webhook, a schedule, a chat message, an issue), works out what it means, decides
what to do, and does the work through an agent. It judges every action before
the action runs, and delivers the result wherever it needs review or action.

Success: an operator connects a source and Archie notices events, acting without
being asked when allowed. It calls the operator in only when policy or risk
requires it, explaining what it found and did.

The loop is Hears, Understands, Decides, Defines, Does, Delivers. The platform
around it Governs, Reports, Assesses, Manages Risk and Invokes Policy.

## Positioning

In order of importance:

1. **Earned, explained autonomy.** Guards (policy, risk and others, each an
   extension) score every action before it runs, and those scores set how much
   the agent may do alone. Autonomy is graded per action, earned from approval
   history, and always explained. Loosening a ceiling always needs approval from
   someone with authority; it never happens automatically.
2. **Proposals from unhandled events.** The operator states intent rather than
   wiring steps. Events that nothing handles become proposals, and workflows
   learn from outcomes. Archie writes, runs and changes its own workflows; the
   operator can view or edit them but should not need to.
3. **Self-hosted operations on VM and on-prem estates.** Archie runs in the
   operator's own environment and acts directly, or through the automation a
   team already has (AAP, Semaphore, ServiceNow).

Archie executes agentic work itself. It is not only a judgement layer, and not
another visual workflow builder in the n8n, Zapier or Make mould.

## Operating Context

- Events arrive from monitoring (for example Alertmanager on Prometheus),
  webhooks, schedules, chat channels and forges. A forge is one source among
  many; a repository is an optional input to a workflow, never the point.
- Results and approval requests go out as events to any channel (Telegram,
  Slack, Discord, email, webhooks, the dashboard chat composer) and come back in.
- An approver can be an operator, a rule, a classifier or an automatic decision.
  Never assume a human approver.
- Channels, forges, connectors, secret engines and guards ship as extensions,
  not in-tree.
- The leading demonstration is proactive day-2 operations: a disk-filling alert
  from Prometheus, investigated and remediated, with the operator told on both a
  chat channel and the dashboard.

## Capabilities and Constraints

- One self-contained binary, `archie`, backed by PostgreSQL. Docker is never
  the only mechanism for isolation or enforcement.
- The dashboard is a Vue single-page app embedded in the binary, used on
  desktop and phone.
- The dashboard is the complete control plane: every configuration and mutable
  setting is editable there. A setting reachable only through a file, flag or
  API is a defect. Secrets are write-only.
- Every request and response of every judge, guard, action, model call,
  delivery and evaluation is recorded for audit, never including credentials.
- Terminology: source, event, workflow, run, step, guard, approval, proposal,
  connector, delivery. "Bindings" is a known-obscure name awaiting a
  replacement.
- Undecided: the replacement for bindings and issue routing in the Decide step;
  how guard scores combine into an autonomy mode; how Deliver works without
  hard-coded outputs.

## Brand Commitments

- Name: Archie. Tagline: "Event-driven Agentic Automation".
- Assets in `assets/brand/`: wordmark (light, dark, mono), mark, app icon,
  social card.
- Interface copy states the problem and the action only. It never explains the
  interface, restates a title, or describes the mechanism behind it.
- Never frame the product around coding or a repository.

## Evidence on Hand

- Live staging deployment of the single binary, with real Prometheus alerts,
  Telegram, Semaphore and host connectors.
- No customers, testimonials, benchmarks, pricing or press exist. Do not
  fabricate any.

## Product Principles

1. **Governance is the product.** Judgement before every action, a full audit
   record, and autonomy that is earned and explained are what make Archie worth
   adopting. Keep them visible, not buried.
2. **Intent, not wiring.** The operator says what they want; Archie defines the
   workflow. Editing is available, never required.
3. **Editor and observer are one live surface.** Workflows are defined,
   connected and watched on the same interactive canvas, updating live as
   events and runs flow through it. Nodes show what they do.
4. **Interrupt only when it matters.** Archie calls the operator in when policy
   or risk requires it, with what it found and what it did, not to report
   routine success.
5. **Everything operable from the dashboard.** No setting needs a server login.
