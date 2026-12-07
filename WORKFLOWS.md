# Workflow definitions

A workflow is a YAML document: an interface, and an ordered list of steps. The
engine stores, compares and validates it as text, and the step vocabulary is a
closed set of twelve types.

**The server is the authority.** It serves each step type's settings schema in
the `workflow-definitions` catalogue entry (`x-step-types`), generated from the
code, and it validates every document on save. This file describes that
vocabulary; when the two disagree, the schema the server serves wins.

```yaml
inputs:
  event:
    type: object
    required: true
repository: none
steps:
  - id: investigate
    type: agent.run
    settings:
      memory: true
      mission: |
        Investigate the event in the inputs. Report the cause and the evidence.
  - id: approve
    type: approval.wait
  - id: tell
    type: run.notify
```

That is `modules/runs/workflows/investigate.yaml`, the workflow the binary
installs on first start, so it is a working example rather than an illustration.

## The interface

| Field | Type | Meaning |
| --- | --- | --- |
| `inputs` | mapping | Named typed values the starter must supply: `string`, `number`, `bool`, `object`, `array` or `any`, each `{type, required}`. Steps read them as `{{ inputs.<name> }}` |
| `outputs` | mapping | Named typed results the run writes once each, same shape. A calling workflow reads them |
| `repository` | `required` \| `optional` \| `none` | Whether a run needs a repository attached as its input |
| `profile` | text | The agent profile a run's sandbox is built from |
| `identity` | text | The identity every run of this workflow acts as, whatever started it |
| `instructions` | text | The workflow's layer of the instructions every agent step follows |

Input and output names match `^[A-Za-z_][A-Za-z0-9_]*$`.

## A step

| Field | Type | Meaning |
| --- | --- | --- |
| `type` | text | One of the twelve step types below |
| `id` | text | Names the step so later steps can read its result. Lowercase letters and digits joined by hyphens, declared once |
| `settings` | mapping | The step type's settings, decoded strictly: an unknown key is an error |
| `when` | condition | Skip the step unless the condition holds |
| `on_failure` | `park` \| `continue` | `park` (the default) fails the run; `continue` records the failure and moves on |
| `retry` | mapping | `attempts` (1 to 10, counting the first) and `backoff` (a duration such as `30s`) |
| `switch` | mapping | Instead of `type`: choose by a reference's value |
| `decide` | mapping | Instead of `type`: the organisation's decision model chooses |

A step id may not contain a dot: it is read inside a dotted reference, and a dot
would make the reference ambiguous.

## The twelve step types

| Type | Title | Settings |
| --- | --- | --- |
| `agent.run` | Run an agent | `mission`, `memory`, `read_only`, `extra_rules`, `model`, `result` |
| `agent.sandbox` | Run sandboxed agents | `mission`, `tools`, `angles`, `model`, `extra_rules`, `lifetime` |
| `connector.action` | Run a connector action | `connector`, `name`, `input` |
| `approval.wait` | Wait for approval | `covers` |
| `run.notify` | Report the findings | `title` |
| `workflow.sleep` | Wait | `for` |
| `workflow.finish` | Finish | `status`, `detail` |
| `workflow.call` | Call workflow | `workflow`, `inputs`, `wait`, `outputs` |
| `workflow.handoff` | Hand off | `workflow`, `detail` |
| `workflow.approve` | Approval | `plan`, `document`, `then` |
| `message.send` | Send message | `channel`, `chat_id`, `text` |
| `proposal.actions` | Run a proposal's actions | none |

### `agent.run`

Runs an agent in the binary's own process, with the connector lookups and
actions judgement allows it.

| Setting | Meaning |
| --- | --- |
| `mission` | What the step asks the agent to do |
| `memory` | Retrieve previous incidents for the target and store new findings |
| `read_only` | Restrict the agent to read-only tools |
| `extra_rules` | Appended to the agent's system prompt |
| `model` | Organisation model alias; omit for the default |
| `result` | JSON Schema the agent must return, readable at `steps.<id>.result` |

### `agent.sandbox`

Runs one agent per angle in its own sandbox. The sandbox reaches Archie only
through a per-run tool endpoint and reaches a model only through the provider it
is given.

| Setting | Meaning |
| --- | --- |
| `mission` | The task each sandboxed agent performs |
| `tools` | The lookups and actions the agent may call through Archie, by tool name |
| `angles` | One sandboxed agent per angle, each given its angle with the mission. Omit for a single agent |
| `model` | Organisation model alias |
| `extra_rules` | Appended to the agent's system prompt |
| `lifetime` | How long each sandbox may run, between `1m` and `1h`; `10m` when omitted |

Starting a sandbox is itself a judged action, so a refused or held start means no
sandbox exists. In a dry run the start is judged and not executed.

### `connector.action`

Runs one action of a connector, judged before it runs. `connector` and `name`
are required; `input` is the action's input object.

### `approval.wait`

Asks a person, once, to approve the actions judgement held. `covers` names the
step ids the approval covers, in the order they run; each is judged and then run
under its own binding. An empty `covers` asks for the actions held up to that
point.

### `run.notify`

Reports the run's findings and the actions it took to people. `title` overrides
the default title. A dry run records the notification instead of sending it.

### `workflow.sleep`

Suspends the run for `for`, a duration between `1s` and `24h`. The wait is
durable: a restart resumes at the same point rather than waiting again.

### `workflow.finish`

Ends the run. `status` is `completed` (the default), `parked`,
`waiting_approval` or `declined`; `detail` is what the operator reads.

### `workflow.call`

Starts another workflow as a child run. The step needs an `id`: the id is the key
of the call, so a retry returns the child already started rather than starting a
second one.

| Setting | Meaning |
| --- | --- |
| `workflow` | The workflow to start |
| `inputs` | Callee input names mapped to scalar literals or `inputs.<name>` references |
| `wait` | Wait for the child to finish before continuing |
| `outputs` | Callee output names mapped to `outputs.<name>`. Requires `wait: true`, because outputs on a call that does not wait could never be read |

### `workflow.handoff`

Ends the run and starts another workflow on the same input, requeueing the task.

### `workflow.approve`

Asks a person to approve a plan, then runs `then` on that task. `plan` is the
text to decide on, which the next workflow reads as `task.plan`; `document` is
the same plan as structured fields, from which the text is rendered. One of the
two, and `then`, are required.

### `message.send`

Sends `text` to one chat on a messaging channel the organisation owns. `channel`,
`chat_id` and `text` are required. A dry run records the message instead of
sending it.

### `proposal.actions`

Runs the actions of an approved proposal in order, judging each again first. The
first action that does not run stops the rest, which settle as skipped.

## References

Any string setting may contain `{{ path }}`, resolved when the step runs. A
reference that stands alone preserves the referenced value's type, so an object
or array input reaches a step without being stringified.

| Path | Value |
| --- | --- |
| `task.title`, `task.body` | The request that started the run |
| `task.prompt` | The title and body framed for an agent mission |
| `task.repository` | `owner/name` |
| `task.kind` | What the task came from, as prose |
| `task.issue`, `task.pr` | Issue and pull request numbers |
| `task.plan` | The plan a `workflow.approve` step handed over |
| `task.review` | The review comments a remediation round addresses |
| `inputs.<name>` | A declared input |
| `steps.<id>.summary` | What an earlier step reported |
| `steps.<id>.result.<field>` | A field of an earlier step's structured result |

The `task` fields are accepted in any workflow, so a task-oriented document still
saves, and resolve empty where no task started the run.

Three rules are enforced at save, so a bad reference is a save-time error rather
than a run-time surprise:

- an undeclared input is refused;
- only an earlier step may be referenced;
- a result field must be one the step's type declares.

## Conditions

`when` is a reference that must be truthy, optionally negated with `!`, or
compared with `==` or `!=` to a literal:

```
steps.assess.result.fit
!steps.assess.result.fit
steps.classify.result.route == fix
```

A value is truthy when it is `true`, a non-empty string other than `"false"`, or
a non-zero number. A reference that does not exist at run time renders empty, so
the step is skipped.

## `switch`

`switch` runs the steps of the case whose key equals the value `on` references,
else the case named `default`, else nothing. It takes `on` and `cases`, and needs
neither `type` nor `settings`.

```yaml
  - switch:
      on: steps.classify.result.route
      cases:
        fix:
          - type: workflow.call
            settings: {workflow: remediate}
        default: []
```

## `decide`

`decide` asks the decision model to choose one of the routes the document
declares. The model cannot add a route, it is told to treat the evidence as data,
and its choice routes the run: it does not approve, authorise or execute
anything.

```yaml
  - id: verdict
    decide:
      question: Is this alert worth a fix now?
      evidence: "{{ steps.investigate.summary }}"
      routes:
        fix:
          description: The cause is clear and a fix is known.
          steps:
            - {type: workflow.call, settings: {workflow: remediate}}
        wait:
          description: The evidence is thin, or the alert is likely to clear.
          forward: true
```

| Field | Meaning |
| --- | --- |
| `question` | What the model decides. May contain references |
| `evidence` | What the model is shown. May contain references |
| `routes` | At least two named routes |

A route has a `description` that tells the model when to choose it, and either
`forward: true` (run nothing, continue) or `steps` (run them, then continue),
never both. Later steps read `steps.<id>.result.route` and
`steps.<id>.result.confidence`.

The routes `back`, `parallel`, `fan_out` and `plan` are not supported yet, and
the server refuses a document that sets one. With no decision model configured,
or when the model answers with a route the step does not declare, the step fails
and parks the run. The full request and response are recorded in the step's
result, so a resumed run takes the same route without asking the model again.

## Parallel steps

A `parallel` step is refused at save: parallel branches are not supported yet.
Use an `agent.sandbox` step with `angles` to run several agents at once.

## How a run ends

A run ends at the first step that sets an outcome: `workflow.finish` with any
status, `workflow.handoff`, `workflow.approve`, or a required output the run never
wrote. A run that reaches the end of its steps completes, with the last step's
summary as its detail.

An action still held when the document ends is put to people before the run
finishes, so nothing judgement held runs unapproved or is silently dropped. A run
a finish step parks, declines or leaves waiting for approval ends as it was told
to.

A step that fails parks the run for an operator, unless it continues on failure.

An operator can retry a parked run from a top-level step instead of from the
start. The run skips the steps before it and keeps their results available to
references. The step's id, else its type, names the resume point, so give an id
to any step whose type appears twice.

## What starts a workflow

- **Event bindings**: a trigger maps a source and event type onto a workflow and
  its inputs.
- **Schedules**: a cron, interval or one-shot schedule starts a workflow. A
  scheduled message is a schedule bound to a workflow whose only step is
  `message.send`.
- **Proposals**: an approved proposal carries the actions it will take, and a run
  executes exactly those.
- **Other workflows**: `workflow.call` starts a child run, `workflow.handoff`
  requeues the same task under another workflow, and `workflow.approve` starts
  `then` once a person approves the plan.
- **By hand**: the dashboard's run action on a workflow.

## A note on this file's history

An earlier version of this document described step types the engine no longer
has: `command.run`, `repo.commit`, `repo.open-pr`, `repo.prepare`,
`repo.tooling`, `gate.diff-rules`, `gate.repository`, `forge.close-issue`,
`forge.comment`, `review.reply` and `review.start-round`. It also implied that
parallel steps work.

Those steps were never carried into the single binary. The engine has no git
operations and no forge client at all: a sandbox clones with a read credential,
and nothing commits or pushes on an agent's behalf. Forge issue intake and review
remediation are archie-core#16 and #169; parallel branches are archie-core#35.
When they land, they land as step types in the vocabulary and appear here from
the served schema.
