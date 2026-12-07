# AGENTS.md

Rules for any agent working in this repository. Short on purpose: every rule
here changes a decision. If a rule stops changing decisions, delete it.

## What this is

**archie-core** is event-driven intelligent automation. It matches an event (an
alert, a webhook, a schedule, a chat message, an issue) to a workflow. The
workflow runs an agent, and archie-core judges every action before it runs. The
result lands somewhere for review or action. A repository is an optional input
to a workflow, not the point of the product. A forge is one of many inputs or
outputs; core code never assumes one.

## Layout

Main is becoming one binary, `archie`. The design is ARCHITECTURE.md in the
private sam/archie-product repo, and the work is epic #1977. New work goes
there:

- `cmd/archie` parses flags and calls `internal/app/archie`, the composition
  root.
- Each module is `modules/<name>/`: an API package and an `internal/` directory
  nothing outside the module can import. Modules reach each other only through
  API packages, own their schema and tables, and keep no state only in memory.
- `internal/platform/` holds the few leaf packages every module may use.
- The new code never imports the old services' packages (depguard enforces it).
  Old code moves: `git mv` it into the module that owns it, then adapt it.
  While an old service still imports it, copy it instead, name the source
  path in the commit, and delete the old copy with its service.
  MIGRATION.md in sam/archie-product gives every old package a destination and
  a verdict. Writing a replacement from scratch, or deleting an old package,
  needs the maintainer's verdict on its row. Before building anything an old
  package already does, read that package and carry its behaviour.

### The services the binary replaces

Delete the six services below slice by slice as the binary replaces them,
each only once MIGRATION.md has a verdict for every package it holds. Don't
add features to them; fix them only when a bug blocks work.

Each service is a gRPC contract in `proto/<service>/v1`, generated into
`internal/contracts/<service>/v1`, and one binary in `cmd/` that parses flags
and calls its composition root in `internal/app/<service>`.

| Binary | Serves | Dials |
| --- | --- | --- |
| `archie-state-store` | State Store and Control Plane contracts; owns the task and control-plane tables | PostgreSQL |
| `archie-gateway` | Chat contract; owns the conversation tables | State Store, PostgreSQL |
| `archied` | Daemon contract; scheduling, workflow runs, task containers | State Store, Gateway, Messaging, NATS |
| `archie-messaging` | Messaging contract; external channel frontends | State Store, Gateway |
| `archie-ui` | Dashboard HTTP API (`internal/webui`); the dashboard itself ships from archie-frontend | State Store, Gateway, Daemon, Messaging |
| `archie-agent` | The worker inside each task container | NATS |

Forge, channel and secret-engine contracts are extension boundaries, not
services: a core binary starts the extension as a plugin process and dials it.
`archied` also runs the State Store's backup and restore during a host update.

`internal/domain` holds behaviour and interfaces; `internal/infrastructure`
implements them. Every instruction sent to a model is a file in
`internal/platform/prompts`, read through that package; never inline a prompt in
code. The old `internal/prompts` serves the services until they go.
The dashboard is its own repository, archie-frontend, and ships as its own
image; it reaches this backend only through `/api`, `/oauth2` and `/hooks`.
Workflow YAML and its step vocabulary
are in `WORKFLOWS.md`; the server catalogue is authoritative.

## Authority

When sources disagree, the higher one wins:

1. The maintainer's instruction in this session.
2. This file.
3. The code as it is in the tree.
4. GitHub issues (`gh issue view <n>`): the plan for a piece of work.
5. Everything else (memories, comments, old docs) is a hint. Verify it against
   the code before acting on it.

## Working with the maintainer

- **A clear direction is the go-ahead.** Do it in the same turn. Do not restate
  the plan, offer options, or ask "shall I proceed?". Stop only for destructive
  or outward-facing actions (deleting data, pushing, touching a live host).
- **Push back when it matters.** If a request competes with something clearly
  more urgent, or looks like the wrong call, say so once in a sentence or two.
  A bug that loses work, a failure that shows nothing, a security gap and a
  broken setup path are all more urgent. Suggest whether it belongs in the
  backlog. Then do what the maintainer asked: don't repeat the point or hold
  work back on your own judgement.
- **Post outside the repo only when told.** Chat, tickets and any external
  service get a message only on the maintainer's instruction.
- **Report, don't narrate.** Final replies say what changed, what you verified,
  and anything blocked, in a few lines. No preamble, no recap of the request, no
  closing offers of more help. Leave out what the maintainer can see or infer:
  a clean tree, unpushed commits, a passing gate (commits imply it), and steps
  skipped that the task never asked for. Name a skipped step only when the
  task required it.

## How to decide

- **Broken comes first.** A bug that blocks or loses work goes ahead of new
  features. Fix the cause. When that's a bigger job, unblock with a small change
  first and file the proper fix rather than stopping there.
- **Cheapest option first.** Before building, consider the smallest change that
  solves the problem, including changing configuration or deleting something.
  A new mechanism (RPC, process, binary, abstraction, config field, tool) is
  fine when it's the right design; say why the smaller option wasn't enough.
- **Delete before adding.** Unused code, dead paths, fallbacks nobody takes and
  features nobody runs get removed, not maintained. Solo project, single user:
  breaking changes need no compatibility shims.
- **Finish before starting.** Prefer completing a half-built feature end to end
  over starting a new one.
- **Modules own their API and tables.** A module reaches another only through
  its API package, never its tables or `internal/`. The only real process
  boundaries are extensions and the runner. A new command is a subcommand of
  `archie`.
- **No compensating tools.** Do not write a linter, checker or generator to
  enforce something a simpler design would make unnecessary. Fix the design.
- **A setting must work end to end.** A config field that parses but has no
  consumer is a bug. Operators edit settings through the control plane (API and
  dashboard), never through a server login.
- **Ask only for real decisions.** Product direction and trade-offs the
  maintainer owns are questions. Anything with a conventional engineering
  answer or an existing pattern in the codebase is not: decide, do it, say
  what you chose.

## Code

- Idiomatic Go. Small functions, explicit errors, no package-level mutable
  state, no god objects. Each feature wires itself; a composition root only
  calls those constructors in order.
- Dependencies point inward: `cmd → app → {domain, infrastructure}`,
  `infrastructure` implements `domain` interfaces, `domain` imports neither.
  `cmd/` parses flags and calls `app`, nothing else.
- Fix invalid state where the code produces it, not with checks where the
  code consumes it.
- Log through the service's injected `*slog.Logger` with the `...Context`
  methods, so lines carry the OpenTelemetry trace id. Never the global `slog`.
- If a fix fails twice, throw the block away and rewrite it simply.
- Comments explain why, not what the code already says. No migration
  history, phase names or issue narration in code.
- Write natural, idiomatic technical English in comments, errors, logs,
  test names, descriptions, prompts and user-facing text. Use conventional
  terminology and normal word order. Avoid invented metaphors, awkward
  possessives, inverted sentences and clever paraphrases. Prefer repeating
  an established term over inventing a synonym.
- Regenerate generated files (protobuf, sqlc) and commit them with the change
  that caused them; never hand-edit them.
- Foreign keys and attribution always reference immutable primary IDs, never
  mutable or non-unique attributes (display names, slugs, emails). Store
  display labels alongside an ID only when you need point-in-time snapshot
  fidelity.

## Tests

The default for a change is no new test. Write one only when:

- something actually broke: write the test that reproduces it, see it fail on
  the assertion, then fix; or
- the change alters one of these seams: State Store SQL semantics (transition
  guards, idempotent dispatch, cancellation), security boundaries (HMAC, grants,
  path confinement, egress, secrets), the workflow step contract, or the
  import-boundary rules.

A test that exists must catch a real regression, survive refactoring, run fast,
and be cheap to keep. Never test wiring, constants, defaults, struct shapes,
fakes, or call order. Prefer making an invalid state unrepresentable to testing
that the code rejects it.

How to write one:

- **Prove it.** Run the new test against the code before the fix and see it
  fail. A test that passes either way proves nothing: delete it. When you
  can't reproduce a bug deterministically (a race, say), fix it with an API
  that rules it out and don't add a test.
- **One table per behaviour.** Extend the table instead of adding a second test.
  Name the test after the behaviour, and say in its comment what regression it
  guards.
- **Same gate as production.** Tests pass golangci-lint, gosec included, with no
  exclusions for test files. Fix what the linter finds. A fixture that has to
  look like a secret (a key the redaction must catch, a URL with a password the
  parser must reject) uses a plainly fake value and a `//nolint:gosec` saying
  what it tests.
- **Isolated.** Use `t.TempDir()` and `t.Setenv`, never host state. A test that
  commits with git sets `GIT_CONFIG_GLOBAL` to `os.DevNull`. No test opens a
  real database or needs Docker: test SQL semantics at the interceptor or domain
  level with fakes. Tests write files `0o600`, or `0o700` for a script.
- **Shared setup in helpers.** When several tests repeat the same setup, put it
  in a helper in a `_test.go` file, never in production code.

## Invariants

These protect users. Do not weaken them without the maintainer's say-so.

- A crash loses no accepted work, and a restart resumes every run. The service
  that accepts the work acknowledges it only once it is durable. A service
  reports a missing dependency as unhealthy and retries it; that is never a
  reason to exit.
- The model never runs git. Commits and pushes go through the daemon.
- The daemon's own credentials never enter an agent container. Containers get
  task-scoped grants that the daemon revokes when the task ends.
- The events module verifies webhook HMAC before it parses the payload.
- Task briefs go in `<worktree>/.git/task.json`, never the worktree root.
- NATS: task and RPC replies use `msg.Respond`; flush after registering a
  responder; `ARCHIE_TASKS` is a work queue, so never bind overlapping
  consumers.
- Drain `ai-sdk` `FullStream` completely.

## Build and gate

```bash
task build   # binaries into bin/
task test    # go test -short ./...
task check   # the gate

go test -short ./internal/domain/workflow -run TestName  # one test
task dev     # archie with live reload on 127.0.0.1:8484
```

`task proto:generate`, `task db:generate` and `task openapi:generate` write
the committed generated output for `proto/`, `internal/infrastructure/postgres/`
and `api/openapi.yaml`; `task check` runs their check variants and rejects stale
output.

Requires Go 1.27, Task, golangci-lint and Docker. Adopt `task fmt` and
`go fix` output as-is.

- Run the gate before every commit. It is exactly what CI runs:
  `task check && git diff --exit-code`. Never claim a gate result you did not
  just produce on that exact tree; if the gate could not run, say what you did
  verify.
- `main` is protected: direct pushes are rejected, admins included. Work on a
  branch rebased on `origin/main`, push it, and open a pull request with
  `Closes #N` in its body; the issue closes when it merges. Never put
  `Closes #N` in a commit message.
- Commit finished work without asking. Stage only your own paths and commit in
  the same command. Conventional Commits scoped by package, short messages. Push
  the branch as soon as you commit; a local-only commit is not acceptable.
- Never commit binaries, build output, scratch files or `.references/`. Scratch
  goes in `/tmp`.
- Runtime config lives at `${XDG_CONFIG_HOME:-~/.config}/archie/config.toml`.
  The runtime reads nothing in the working tree. Systemd is optional.
- Releases: `RELEASING.md`.

## Issues

Track work as issues on `archie-platform/archie-core`, never in Markdown TODO
files. Dashboard work goes on `archie-platform/archie-frontend`.

```bash
gh issue list --label critical
gh issue view 497
gh issue edit 497 --add-label in-progress --add-assignee @me
gh issue comment 497 --body "what changed, and what was run"
gh issue close 497
```

- An issue is the plan: what is wrong or wanted, and how you know the work is
  complete. Keep it to that.
- Labels carry state: a type (`bug`, `feature`, `task`, `chore`, `epic`,
  `decision`, `discovery`), a priority (`critical`, `high`, `medium`, `low`), `in-progress`
  and `deferred`. Open/closed is the issue state, not a label.
- An epic's children are its sub-issues: add each one as you file it. No
  `epic/<slug>` label.
- Cite the issue number in commits and comments.
- The repository is public: no host names, IPs, paths, PIDs or credentials in
  an issue, a commit or the code.
- File follow-up work you find as an issue. Do not fix it in passing.

## Changing this file

Add a rule only after a real failure it would have prevented, and it must
say which decision it changes. Remove rules that no longer change decisions.
Keep it short enough to read in full every session.

<!-- OPENWIKI:START -->

## OpenWiki

This repository has a generated `openwiki/` evidence index. It is optional just-in-time context, not required startup reading.

- Do not enumerate, preload, or search wikis at task start. Use retrieval when the user asks for it, when unfamiliar architecture or dependency behavior materially affects the task, or when source inspection leaves an important uncertainty. Stop once the question is grounded.
- When those conditions apply and OpenWiki retrieval tools are available, use `openwiki_search` for just-in-time context and `openwiki_read` for the relevant complete sections. If search returns `workspace_required`, ask which listed workspace to use and retry with its ID.
- Use `openwiki_list_workspaces` or `openwiki_list_wikis` when workspace membership itself needs to be discovered.
- If the retrieval tools are unavailable, read `openwiki/quickstart.md` and follow its links to the relevant pages.
- Treat source code and tests as authoritative. A brief's unknowns and review items are verification gaps, not automatic requirements.
- Prefer the narrowest quiet validation that proves the changed behavior. Preserve complete failure output.

Use the repository's documented maintenance process to refresh generated pages after source changes. Check its configuration and completed runs before relying on automatic updates. Do not hand-edit generated OpenWiki pages unless explicitly asked; prefer updating source code/docs and letting OpenWiki regenerate.

<!-- OPENWIKI:END -->
