# Workflow definitions

A workflow is a JavaScript or TypeScript script that registers a capability
manifest and an async handler via `workflow(spec, fn)`. TypeScript annotations
are stripped with `esbuild`, the `spec` object is evaluated once at save time
without running `fn`, and the compiled handler executes inside a sandboxed
QuickJS-WASI runtime (`ai-sdk/codemode`) with `MaxConcurrency = 1`.

**The server is the authority.** `GET /api/workflow-primitives` serves every
`tools.*` primitive's JSON input/output schemas and TypeScript declarations,
generated from the Go structs in `modules/runs`. Every workflow is validated
when saved or published.

```js
workflow({
  description: "Investigates an infrastructure event, holds any needed actions for approval, and reports findings.",
  inputs: {
    event: { type: "object", required: true },
  },
  repository: "none",
  uses: {
    agents: ["default"],
    memory: true,
  },
}, async () => {
  await tools.agent({
    id: "investigate",
    memory: true,
    mission: "Investigate the event in the inputs and report the cause and evidence.",
  });
  await tools.approval_wait({ id: "approve" });
  await tools.notify({ id: "tell" });
});
```

That is `modules/runs/workflows/investigate.js`, the starter workflow installed
on first boot.

## The specification (`spec`)

`workflow(spec, fn)` rejects unknown fields on `spec`.

| Field | Type | Meaning |
| --- | --- | --- |
| `description` | string | Plain-language summary shown on the workflow view and trigger proposals |
| `inputs` | object | Named typed inputs (`string`, `number`, `bool`, `object`, `array`, `any`), each `{ type, required }`, passed to `fn(inputs)` |
| `outputs` | object | Named typed outputs written once per run, same type schema as `inputs` |
| `repository` | `"required" \| "optional" \| "none"` | Whether a run works on an attached repository worktree (`"required"` when omitted) |
| `profile` | string | Agent sandbox profile name (currently rejected at start until profiles are wired) |
| `identity` | string | Execution identity name (currently rejected at start) |
| `instructions` | string | Workflow-level instructions appended after org standing instructions on agent calls |
| `uses` | object | Closed capability manifest checked at save time and enforced at runtime |

Input and output names must match `^[A-Za-z_][A-Za-z0-9_]*$`.

### Capability manifest (`uses`)

Save-time validation checks connector actions/channels against loaded connector
capabilities, checks model aliases against governance policy, resolves child
workflow IDs (`uses.workflows`), and derives R57 action classes for triggers and
schedules. At runtime, any primitive call outside what `uses` declares fails
and parks the run before touching a dependency.

| Field | Type | Allows |
| --- | --- | --- |
| `agents` | `string[]` | `tools.agent` (and `tools.sandbox` with non-default models) for the named aliases; use `"default"` for the org default model |
| `read_only_agents` | `string[]` | Read-only `tools.agent({ read_only: true })` calls using the named model aliases |
| `actions` | `string[]` | `tools.action` and `tools.approval_wait({ actions })` entries formatted as `"connector:name"` |
| `channels` | `string[]` | `tools.send_message` on the named channel connectors |
| `workflows` | `string[]` | `tools.call_workflow`, `tools.handoff`, and `tools.approve_plan({ then })` targeting the named workflows |
| `repo` | `string[]` | Repository primitives (`"prepare"`, `"gate"`, `"commit"`, `"open_pr"`); forbidden when `repository: "none"` |
| `memory` | `boolean` | `tools.agent({ memory: true })` past-incident lookup and cause recording |
| `sandbox` | `boolean` | `tools.sandbox` calls (uses `"default"` when `uses.agents` is omitted) |
| `decide` | `boolean` | `tools.decide` calls against the org's decision model |
| `proposals` | `boolean` | `tools.proposal_actions` calls |

## Primitives (`tools.*`)

Every primitive call is an async function on `globalThis.tools` accepting an
optional `id` (`^[a-z0-9]+(-[a-z0-9]+)*$`) used for stage naming and retry-from-step
markers. When `id` is omitted, a deterministic stage name (`<primitive>-<callIndex>`)
is assigned.

| Primitive | Summary | Key options |
| --- | --- | --- |
| `tools.agent(opts)` | Run an in-process agent with codemode connector tools | `mission`, `input`, `memory`, `read_only`, `extra_rules`, `model`, `result` |
| `tools.sandbox(opts)` | Run one sandboxed agent per angle with judged tool endpoints | `mission`, `tools`, `angles`, `model`, `extra_rules`, `lifetime`, `read_only`, `protect_tests`, `result` |
| `tools.action(opts)` | Assess a connector action through judgement and run it if unattended | `connector`, `name`, `input` |
| `tools.approval_wait(opts)` | Settle held actions, or judge and approve an explicit `actions` sequence together | `actions` (optional array of `{ connector, name, input }`) |
| `tools.decide(opts)` | Ask the decision model to pick one named route | `question`, `evidence`, `routes` (`name -> description`, at least 2) |
| `tools.sleep(opts)` | Durably suspend the run from `1s` to `24h` | `for` |
| `tools.notify(opts)` | Record incident memory if enabled and send run notification | `title` |
| `tools.send_message(opts)` | Send text through a declared messaging channel | `channel`, `chat_id`, `text` |
| `tools.call_workflow(opts)` | Start a child workflow and optionally wait for its result | `workflow`, `inputs`, `wait` |
| `tools.handoff(opts)` | Complete the current run and enqueue another workflow | `workflow`, `inputs`, `detail` |
| `tools.approve_plan(opts)` | Deliver a plan for go/no-go approval and pause until decided | `plan`, `document`, `then` |
| `tools.proposal_actions(opts)` | Execute actions of an approved proposal in order | `proposal_id` |
| `tools.finish(opts)` | End the run explicitly | `status` (`completed`, `parked`, `waiting_approval`, `declined`), `detail` |
| `tools.set_output(opts)` | Record one declared workflow output | `name`, `value` |
| `tools.repo_prepare(opts)` | Prepare a repository workspace and optional declared tooling | `branch` (`fresh`, `task`), `tooling` |
| `tools.repo_gate(opts)` | Run the repository's quality gate commands | `expect` (`pass`, `test-failure`), `repair` |
| `tools.repo_commit(opts)` | Commit workspace changes outside the model and optionally push | `message`, `reference` (`Fixes`, `Implements`, `Refs`), `push`, `if_empty` (`fail`, `skip`, `complete`) |
| `tools.repo_open_pr(opts)` | Open or update a pull request for the pushed branch | `title`, `body`, `base`, `head` |

## Runtime semantics

- **Deterministic journal replay:** Because QuickJS executes with `MaxConcurrency = 1`,
  primitive calls happen in a deterministic order. Recorded step outcomes (`Context.Step`)
  replay on restart without re-invoking models, connectors, or side effects. Any
  divergence between script control flow and saved journal steps fails with
  `ErrNondeterministic`.
- **Stop signals bypass JS `try/catch`:** Normal step errors reject their JS
  `Promise` and can be caught with `try/catch`; uncaught rejections park the run
  with `step <stage>: <message>`. Engine control signals (`errSuspended` from `sleep`,
  `approval_wait`, or `call_workflow({ wait: true })`; `ErrCancelled`; `ErrLeaseLost`;
  `ErrNondeterministic`) immediately cancel the QuickJS sandbox and propagate out,
  so script `try/catch` blocks cannot swallow a suspension or cancellation.
- **Outcome unknown (R15):** If an action's outcome cannot be confirmed after
  execution begins, `p.stopped` halts subsequent mutating stages so only `tools.notify`
  may report to operators.
- **End-of-run approval settlement:** If unattended/agent/sandbox/action stages leave
  held actions unsettled when the script finishes cleanly (and before a final
  succeeded ending), `approval_wait` settles them automatically. Calling `tools.approval_wait()`
  explicitly settles only actions held since the previous approval step.
- **Outputs:** Workflows can write declared `outputs` via agent `output__*` tools,
  `await tools.set_output({ name, value })`, or returning an object `{ key: value }` from
  the `workflow` handler. Each output can be written once; missing required outputs or
  type mismatches park the run.
- **Dry runs:** A dry run executes the same script with `rc.Dry() == true`: judgement
  assesses every action, read-only lookups run normally, mutating actions are skipped,
  and child starts, sleeps, messages, and notifications are recorded as skipped.
- **Retry from step:** Entering a stage writes `at:<name>` (plain integer step index for
  `store.Retry` SQL) and `kind:<name>` markers, allowing operators to retry a parked run
  from a stage while keeping prior stages' recorded outputs.
