# Workflow definitions

A workflow is a YAML document: an id, what it declares to whatever starts it,
and an ordered list of steps. Definitions live in the control plane's
`workflow-definitions` resource, and operators edit them on the dashboard's
Workflows page (the Canvas and YAML tabs edit the same document). The shipped
workflows are in `internal/domain/workflow/shipped/`.

The server is the authority. It serves the step vocabulary, including each step
type's settings schema, in the `workflow-definitions` catalogue entry
(`x-step-types`), and validates every definition on save. This file
describes that vocabulary; when they disagree, the catalogue wins.

```yaml
id: implement
repository: required
inputs:
  pr_number: {type: number, required: true}
steps:
  - type: repo.prepare
  - id: plan
    type: agent.run
    settings:
      read_only: true
      mission: |
        Plan this change: {{ task.prompt }}
  - id: build
    type: agent.run
    settings:
      gate: repository
      mission: "Implement it following this plan: {{ steps.plan.summary }}"
  - type: repo.commit
    settings: {message: "{{ task.title }}", push: true, if_empty: complete}
  - type: repo.open-pr
    settings: {body: "{{ steps.build.summary }}"}
```

## The workflow

| Field | Type | Meaning |
|---|---|---|
| `id` | text | The workflow's name. Required, unique. |
| `steps` | list | The steps, run in order. At least one. |
| `repository` | `required` \| `optional` \| `none` | `required` (the default) clones the task's repository into a worktree. `optional` clones one when the run names a repository and uses a scratch workspace otherwise. `none` never clones; the workflow may use only steps that run without a repository. |
| `inputs` | mapping | Named, typed values whatever starts the run must supply: `{type, required}`, where type is `string`, `number`, `bool`, `object`, `array` or `any`. Steps read them as `{{ inputs.<name> }}`. |
| `outputs` | mapping | Named, typed results the run writes once each (same shape as inputs). An `agent.run` step writes one by calling the tool `output__<name>` with `{"value": ...}`; a null value writes nothing. A required output the run never writes, or one of the wrong type, parks the run. The run's API view carries them as `outputs`, and a calling workflow reads them. |
| `profile` | text | The container profile (`[containers.profiles]`) the run's agents use. Resolution happens at dispatch. |
| `identity` | text | The identity every run acts as, whatever started it. Empty runs as the starter. |

## A step

| Field | Type | Meaning |
|---|---|---|
| `type` | text | The step type (below). |
| `id` | text | Names the step so later steps can read its result. Unique in the workflow; letters, digits, `-` and `_`. The run records the step under this name. |
| `settings` | mapping | The step type's settings. String settings may contain references. |
| `when` | condition | Skip the step unless the condition holds. |
| `on_failure` | `park` \| `continue` | `park` (the default) stops the run for an operator. `continue` records the failure and moves on. |
| `retry` | mapping | `attempts` (1 to 10) and `backoff` (a duration such as `30s`). A failed step runs again before `on_failure` applies. |
| `parallel` | mapping | Instead of `type`: named branches, each a list of steps, run at the same time. |
| `decide` | mapping | Instead of `type`: the organisation's decision model chooses one of the step's routes (below). |

### References

Any string setting may contain `{{ path }}`, replaced when the step runs:

| Path | Value |
|---|---|
| `task.title`, `task.body` | The issue or chat request. |
| `task.prompt` | The title and body framed for an agent mission. |
| `task.repository` | `owner/name`. |
| `task.kind` | What the task came from, as prose: `GitHub issue` or `chat-originated task`. |
| `task.issue`, `task.pr` | Issue and pull request numbers. |
| `task.plan` | The plan a `workflow.approve` step handed over (an approved PRD). |
| `task.review` | The review comments a remediation round addresses. |
| `inputs.<name>` | A declared input; the server refuses an undeclared one at save. |
| `steps.<id>.summary` | What an earlier step reported, e.g. an agent's finish summary or a gate's output. |
| `steps.<id>.result.<field>` | A field of an earlier agent's structured result, or an output of an earlier `workflow.call` that waits. At save, the server refuses a field that the agent's `result` schema or the callee's `outputs` does not declare. |

Reference only earlier steps; the server refuses a reference to a later or
unknown step on save. A value that does not exist at run time (for instance, a
step the run skipped) renders empty.

### Conditions

`when` is a reference path, written without braces:

- `steps.assess.result.fit` holds when the value is true, a non-empty string other than `false`, or a non-zero number.
- `!steps.assess.result.fit` holds when it does not.
- `steps.classify.result.workflow == tdd` and `!=` compare the value as text.

### Parallel branches

```yaml
  - id: research
    parallel:
      code: [{id: code, type: agent.run, settings: {mission: ..., read_only: true}}]
      docs: [{id: docs, type: agent.run, settings: {mission: ..., read_only: true}}]
  - type: agent.run
    settings: {mission: "{{ steps.code.summary }} {{ steps.docs.summary }}"}
```

Branches share one worktree, so only read-only `agent.run` and `workflow.call`
steps may run in them. A branch sees the steps before the parallel step and its
own earlier steps, never a sibling's. Every branch's results are visible after
it. Parallel steps do not nest, and need at least two branches.

### Decide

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
  - {type: run.notify, settings: {title: "{{ steps.verdict.result.route }}"}}
```

A decide step judges what should happen next. It never approves anything:
approvals stay with `approval.wait` and the organisation's policy, and a route's
steps are judged like any other steps.

| Field | Meaning |
|---|---|
| `question` | What the model decides. May contain references. |
| `evidence` | What the model is shown, usually a reference to an earlier step. May contain references. |
| `routes` | At least two named routes. The model chooses one and cannot add one. |

A route has a `description` that tells the model when to choose it, and either
`forward: true` (run nothing, continue with the next step) or `steps` (run them,
then continue). To run another workflow, put a `workflow.call` step in `steps`.
A route sees the steps before the decide step and its own earlier steps. Every
route's step ids are visible after the decide step, and an id is declared in one
route only. A route cannot read the decide step's own result.

Later steps read `steps.<id>.result.route` and `steps.<id>.result.confidence`, the model's
probability for the route it chose.

The routes `back`, `parallel`, `fan_out` and `plan` are not supported yet, and
the server refuses a document that sets one.

The decision model is the organisation setting the guards also use
(`/api/settings/decision-model`).
With none set, or when the model fails or answers with a route the step does not
declare, the step fails and parks the run like any failed step. The run records
the full request sent to the model and its response in the step's result, shown
in the run's decision trail with `source: decider`. It records the answer, so a
resumed run takes the same route without asking the model again. Credentials are
never recorded.

### How a run ends

A run ends at the first step that sets an outcome: `workflow.finish`,
`workflow.handoff`, `workflow.approve`, `repo.open-pr`, `repo.commit` with
`if_empty: complete`, or `review.reply`. A run that reaches the end of its steps
completes, with the last step's summary as its detail. A step that fails parks
the run unless it continues on failure.

An operator can retry a parked run from a top-level step instead of from the
start. The run skips the steps before it and keeps their results available to
references. The step's id (else its type) names the resume point, so give an id
to any step whose type appears twice. A run with a repository resumes only on
its pushed branch: work an earlier step did not push is not there.

## Step types

### `agent.run`

_runs without a repository._

| Setting | Type | Meaning |
|---|---|---|
| `extra_rules` | text | Appended to the agent system prompt. |
| `gate` | `repository` \| `test-failure` | Hold the agent to the repository gate before it may finish; test-failure requires the tests to fail. |
| `mission` | text | What the step asks the agent to do. May reference {{ task.* }}, {{ inputs.* }} and {{ steps.<id>.* }}. |
| `protect_tests` | bool | Write-block the repository test files. |
| `read_only` | bool | Restrict the agent to read-only tools. |
| `result` | mapping | A JSON Schema object the agent must return; later steps read it as steps.<id>.result. |
| `model` | text | A model alias configured under Settings > Agent models, such as `fast`. Omit it or use `default` to select the organisation's default agent model. |

### `command.run`

_needs a repository._

| Setting | Type | Meaning |
|---|---|---|
| `level` | `error` \| `warn` | error stops the run on a failing command; warn reports it and continues. |
| `run` | list of mapping | The commands to run in order; the first failure ends the step. |

### `repo.commit`

_needs a repository._

| Setting | Type | Meaning |
|---|---|---|
| `if_empty` | `fail` \| `skip` \| `complete` | fail stops the run, skip moves on, complete closes the issue and ends the run. |
| `message` | text | The commit message. |
| `push` | bool | Push the branch after committing. |
| `reference` | `Fixes` \| `Implements` \| `Refs` | How the commit links to the task issue. |

Hooks never run. go-git creates the commit, and it ignores `.git/hooks` and
`core.hooksPath`; the agent never runs git, so `pre-commit`, `commit-msg` and
`prepare-commit-msg` in the checkout are inert files. A
repository whose rules live only in a hook (a formatter, a secret scanner,
commitlint, a DCO trailer) gets a commit that does not satisfy them. The run
reports success, but the pull request fails the check afterwards. Put the same
commands in `command.run` or the repository gate, which both run in the task
container before this step.

### `repo.open-pr`

_needs a repository._

| Setting | Type | Meaning |
|---|---|---|
| `body` | text | The pull request description. |

### `repo.prepare`

_needs a repository._

| Setting | Type | Meaning |
|---|---|---|
| `branch` | `fresh` \| `task` | fresh starts a new branch from the base; task resumes the branch this task pushed. |

### `repo.tooling`

_needs a repository._

No settings. It runs the repository policy's `tooling` commands, in order, in
the task worktree: the installs a gate needs and the container does not ship
(protoc plugins, linters, generators). A repository that declares none installs
nothing and the step succeeds. Place it after `repo.prepare` and before any
`gate.*` step. A failing install fails the step with the command and its output,
and says the gate did not run, so a missing toolchain is not read as a red
repository.

### `gate.diff-rules`

_needs a repository._

| Setting | Type | Meaning |
|---|---|---|
| `rules` | list of mapping | Patterns the change must not match. |

### `gate.repository`

_needs a repository._

| Setting | Type | Meaning |
|---|---|---|
| `expect` | `pass` \| `test-failure` | pass requires every gate command to pass; test-failure requires the test command to fail. |
| `repair` | bool | Let the builder fix a failing gate before the step fails. |

### `forge.close-issue`

_runs without a repository._

No settings.

### `forge.comment`

_runs without a repository._

| Setting | Type | Meaning |
|---|---|---|
| `body` | text | The comment text. |
| `on` | `issue` \| `pr` | Comment on the issue or the pull request. Empty means issue. |

### `message.send`

_runs without a repository._

Sends text to one chat on a messaging channel the workflow's organisation owns,
and a package's workflow may not send. A test run records the message instead
of sending it.

| Setting | Type | Meaning |
|---|---|---|
| `channel` | text | The messaging channel to send through. |
| `chat_id` | text | The channel's identifier for the chat. |
| `text` | text | The message. The run fills in references. |

A scheduled message is a schedule bound to a workflow whose only step is
`message.send`.

### `workflow.approve`

_runs without a repository._

| Setting | Type | Meaning |
|---|---|---|
| `plan` | text | What the operator decides on; the next workflow reads it as task.plan. |
| `then` | text | The workflow the task runs once approved. |

### `review.reply`

_needs a repository._

| Setting | Type | Meaning |
|---|---|---|
| `body` | text | The reply to the review. |

### `review.start-round`

_needs a repository._

No settings.

### `workflow.call`

_runs without a repository._

| Setting | Type | Meaning |
|---|---|---|
| `inputs` | mapping | Callee input names mapped to scalar literals or `inputs.<name>` references to caller inputs. |
| `outputs` | mapping | Callee output names mapped to `outputs.<name>` references to caller outputs; requires `wait: true`. |
| `wait` | bool | Wait for the child run to finish before continuing. |
| `workflow` | text | The workflow to start as a child run. |

The step must declare an `id`: the step's id is the key of the call it starts,
so a retry of that call site returns the child already started instead of
starting a second one.

### `workflow.finish`

_runs without a repository._

| Setting | Type | Meaning |
|---|---|---|
| `detail` | text | What the operator reads about the outcome. |
| `status` | `completed` \| `parked` \| `waiting_approval` \| `declined` | How the run ends. Empty means completed. |

### `workflow.handoff`

_runs without a repository._

| Setting | Type | Meaning |
|---|---|---|
| `detail` | text | Why the workflow handed off the task. |
| `workflow` | text | The workflow the handoff requeues the task under. |

`command.run` commands are `{name, argv, expect_failure}`: `argv` is the
program and its arguments, and `expect_failure` requires a non-zero exit.

`gate.diff-rules` rules are `{id, level, pattern, path, exclude_path, message}`:
the step requires `level` (`error` blocks, `warn` reports) and `pattern` (an RE2
expression the gate matches against each added line); `path` and `exclude_path`
are RE2 expressions that limit which files the rule applies to.

## What starts a workflow

- **Issues**, by label: the Issue routing setting lists label to workflow rules
  (first match wins) and a default for the rest. It starts as `bug` runs
  `tdd`, `feature` runs `feasibility`, anything else runs `triage`, which
  classifies it and hands off.
- **Event bindings**: a webhook source mapped onto a workflow and its inputs
  (Events page).
- **Schedules**: the scheduler captures each firing on the reserved `schedule`
  source as a `Schedule fired` event (`schedule_id`, `name`, `scheduled_for`,
  `fired_at`). A schedule trigger is a binding on that source using the
  `schedule-fired` mapping, filtered to one `schedule_id`. A firing starts at
  most one task per binding.
- **Playbooks**: a trigger (issue labels) and actions that dispatch
  workflows.
- **Other workflows**: `workflow.call` (a child run), `workflow.handoff` (the
  same task, requeued), `workflow.approve` (once approved).
- **By hand**: the New task form, or Run on the Workflows page.

The canvas Start node lists the triggers of each workflow.
