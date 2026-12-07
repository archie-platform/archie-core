---
type: quality
title: The quality gate and the test strategy
description: What `task check` runs and in what order, why the lint configuration is curated rather than exhaustive, when a change earns a new test, and how the tagged e2e scenario runner drives a deployed instance.
tags: [quality, testing, lint, gate, e2e, ci]
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-846e7f6440c6b75d9f0bb306
    resource: repo://.github/workflows/quality.yml
  - id: openwiki-source-3bea3530072bb2f5acdc3c30
    resource: repo://.golangci.yml
  - id: openwiki-source-a2371d6362e5db4bc834ad03
    resource: repo://CLAUDE.md
  - id: openwiki-source-e92e930259200a33c5c5aad6
    resource: repo://e2e/runner_test.go
  - id: openwiki-source-84bf33f849f2a7d08e3c094c
    resource: repo://Taskfile.yml
  - id: openwiki-source-9db6939f3818bc75933018bc
    resource: repo://tools/go.mod
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---

# The quality gate and the test strategy

`task check` is the whole standard, and CI runs exactly it:

```
task check
 ├─ proto:check       regenerate the contracts, reject any difference
 ├─ db:check          regenerate the sqlc code, reject any difference
 ├─ openapi:check     regenerate api/openapi.yaml, reject any difference
 ├─ build:check       go build -trimpath ./... with CGO disabled
 └─ check:readonly
      ├─ proto:lint   Buf lint and breaking-change check against local main
      ├─ vet          go vet ./...
      ├─ lint         golangci-lint run ./...
      ├─ test         go test -short ./...
      └─ fix:check    go fix -diff ./..., rejecting code go fix would rewrite
```

Two design choices in that list are worth stating.

**Generated output is checked by regenerating it.** `openapi:check` runs
`go run ./cmd/archie openapi > api/openapi.yaml` and then
`git diff --exit-code`. The committed document cannot drift because there is no
second source of truth to drift from.

**Mutations run before the parallel checks.** The generated-output checks are
sequenced first, then `build:check` compiles the tree once so that a cold cache
does not have each parallel check compiling the same packages simultaneously.
CI runs `task check` followed by `git diff --exit-code`, so a check that
regenerates a file is a failure rather than a silent fix.

`task fmt` applies `go fix ./...` and `golangci-lint run --fix ./...`, and
`task wt:check` applies the same fixes to only the packages changed since
`main`. Adopting `task fmt` and `go fix` output as-is is the rule, not reviewing
it.

## The lint configuration

`.golangci.yml` opens with its own justification:

> this repo's gate is `task check`, and archied runs that same gate against its
> own PRs. A linter here is therefore an environmental constraint an agent
> cannot argue its way around — the doctrine CLAUDE.md applies to safety, applied
> to structure. Curated over exhaustive: a noisy gate gets disabled, and a
> disabled gate enforces nothing.

So the configuration is the mechanism by which the architecture is enforced, and
each linter in it is there because it changes a decision. The groups:

| Group | Linters |
| --- | --- |
| Structure and complexity | `cyclop`, `dupl`, `funlen`, `gocognit`, `gocyclo`, `maintidx`, `nestif` |
| Architecture | `depguard`, `importas`, `interfacebloat` |
| Correctness | `bodyclose`, `containedctx`, `contextcheck`, `copyloopvar`, `durationcheck`, `errorlint`, `fatcontext`, `forcetypeassert`, `gosec`, `makezero`, `nilerr`, `nilnesserr`, `noctx`, `reassign`, `recvcheck`, `rowserrcheck`, `sqlclosecheck` |
| Idiom and hygiene | `gocritic`, `godox`, `misspell`, `predeclared`, `sloglint`, `unconvert`, `usestdlibvars`, `usetesting` |

`depguard` carries the module-boundary rules; see
<!-- openwiki: broken internal link [/architecture/repository-layout.md] link "/architecture/repository-layout.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
[Repository layout and module boundaries](/architecture/repository-layout.md).

Several settings carry a comment explaining the number rather than leaving it as
taste:

- `funlen` is 80 lines and 50 statements; `cyclop` 15; `gocognit` 30;
  `maintidx` under 20; `nestif` 5.
- `interfacebloat` is 8, which is what keeps an interface a seam rather than a
  god object.
- `godox` tracks `FIXME`, `TODO`, `HACK` and `BUG`, because tracked work lives in
  GitHub Issues rather than in comments.
- `gosec` excludes four rules with reasons: `G104` (errcheck covers unchecked
  errors), `G115` (integer conversions are bounded where they occur), `G204`
  (running commands is what the tools and workflow steps do), `G304` (file paths
  come from configuration and confined worktrees).
- `sloglint` requires context-scoped logging with snake_case keys, which is the
  same rule the project states as "never the global `slog`".

`max-issues-per-linter: 0` and `max-same-issues: 0` are set because the defaults
"silently truncate, which turns the issue count into a number you cannot track
downward".

### Why the complexity linters skip tests

The exclusions are one rule:

```yaml
- path: _test\.go
  linters: [cyclop, dupl, funlen, gocognit, gocyclo, maintidx]
```

> Table-driven tests are supposed to resemble each other, and splitting one to
> satisfy a complexity budget makes it harder to read. Correctness linters still
> apply to tests.

That distinction is the point: a test is exempt from budgets that exist to keep
production code reviewable, and is not exempt from anything that catches a
mistake. `gosec` applies to tests too, which is why a fixture that has to look
like a secret carries a `//nolint:gosec` saying what it tests.

### Formatting

`gofumpt` (with grouped parameters) and `gci` are the formatters. `goimports` is
deliberately absent, and the comment gives measured numbers: golangci-lint's
goimports formatter builds a fresh `ProcessEnv` per file, so `internal/imports`
re-reads and re-parses the 63 MiB `$GOMODCACHE` module index once per file, about
155ms each and about 135 seconds across this tree, and again on a cold run. A
missing or unused import is a compile error anyway.

`gci` sections are `standard`, `default`, then
`prefix(github.com/archie-platform/archie-core)`, which matches the grouping
already used across the repository.

## When a change earns a test

The default is **no new test**. A test is written only when:

- something actually broke: write the test that reproduces it, see it fail on the
  assertion, then fix; or
- the change alters a seam: State Store SQL semantics (transition guards,
  idempotent dispatch, cancellation), security boundaries (HMAC, grants, path
  confinement, egress, secrets), the workflow step contract, or the
  import-boundary rules.

A test that exists must catch a real regression, survive refactoring, run fast
and be cheap to keep. Never test wiring, constants, defaults, struct shapes,
fakes or call order. Prefer making an invalid state unrepresentable to testing
that the code rejects it.

The mechanics follow from that:

- **Prove it.** Run the new test against the code before the fix and see it fail.
  A test that passes either way proves nothing, so delete it. When a bug can't be
  reproduced deterministically (a race, say), fix it with an API that rules it
  out and add no test.
- **One table per behaviour.** Extend the table instead of adding a second test,
  and say in the comment which regression it guards. The test files read that
  way: `TestChatOffersAndRunsOnlyDeclaredHarmlessTools`,
  `TestSweepWaitsOnTheNextDeadline`, `TestBindingDigestCoversTheWholeAction` all
  name the regression rather than the function.
- **Isolated.** `t.TempDir()` and `t.Setenv`, never host state. A test that
  commits with git sets `GIT_CONFIG_GLOBAL` to `os.DevNull`. No test opens a real
  database or needs Docker: SQL semantics are tested at the interceptor or domain
  level with fakes. Files are written `0o600`, or `0o700` for a script.
- **Shared setup in helpers** in a `_test.go` file, never in production code.

`task test` is `go test -short ./...`; the release gate passes
`TEST_FLAGS=-count=1` so a cached result cannot stand in for a real run. There
are about 370 test files.

## The e2e scenario runner

`e2e/` runs against a **deployed** instance, not a test database, and only under
the `e2e` build tag:

```bash
ARCHIE_E2E_URL=https://<staging> ARCHIE_E2E_TOKEN=<admin token> \
  go test -tags e2e ./e2e/
```

A scenario is a JSON file, so a new scenario is a new file rather than new code.
Each is a list of steps drawn from a fixed set of kinds:

| Step | What it does |
| --- | --- |
| `deliver` | POST a fixture to a webhook path with a bearer token, as a source would |
| `call` | Send any API request, such as creating a workflow or answering an approval |
| `await` | Poll a path until it returns an item that matches |
| `expect` | GET a path once and require that it matches, or with `not`, that it doesn't |

Matching is declarative: `where` maps dotted JSON paths to the text their value
must equal, `*` matches any non-empty value, a path through an array marks the
array with `[]` (`stages[].type`), and conditions under the same array must hold
for one element together.

Values flow forward: `save` maps a name to a field of the response or the matched
item, and any string field accepts `{{name}}` for a value an earlier step saved
and `${NAME}` for an environment variable. `{{nonce}}` is unique to each run, so
the resources a scenario creates don't collide with an earlier run's.

Three operational details make the runner usable rather than flaky:

- **A scenario whose own `env` variables aren't set is skipped**, so the suite
  runs against an instance that only has some of the access the scenarios need.
- **`cleanup` steps run after the scenario even when a step failed**, and cleanup
  gets its own context with a one-minute timeout, because "the test's context is
  done by now". A resource the scenario never created has nothing to delete, so a
  cleanup step pointing at an unresolved path is skipped rather than treated as a
  failure.
- **One authenticated read happens before any scenario**, so a refused token
  fails once instead of failing every scenario's first step.

Each step failure reports the step number, the resolved method and path, and the
scenario's own `check` text, so a failure says what was being proved rather than
only what returned the wrong status. Passing steps log their `check`, so a run's
output reads as the list of properties that held.

The scenarios that ship are `alert-pipeline`, `approval`, `agent` and
`agent-connector`, with `e2e/testdata/alertmanager-firing.json` as the webhook
fixture. `alert-pipeline` needs only a webhook token; `approval` needs a harmless
operation of an installed connector, named through environment variables, which
is why it is skipped on an instance that has no such connector.

## CI

`.github/workflows/quality.yml` runs on every pull request and on pushes to
`main`:

1. Permit unprivileged user namespaces and **verify** they work
   (`unshare --user --map-root-user --net true`), because extensions run in one.
2. Install the pinned tools: `task` v3.48.0, `gofumpt`, the pinned
   `golangci-lint` version from `.golangci-version` (verified against its
   published checksums), and the Buf and protobuf plugins via `tools/proto.sh`.
3. Ensure a local `main` ref exists, because the contract check compares against
   the Git baseline.
4. Run `task check`, then `git diff --exit-code`.

Dependencies that exist only so the tooling can run live in a separate `tools`
module, invoked as `go -C tools tool sqlc generate`, so a generator's
dependencies never reach the shipped binary's `go.mod`.

## Where to look

<!-- openwiki: broken internal link [/architecture/repository-layout.md] link "/architecture/repository-layout.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Repository layout and module boundaries](/architecture/repository-layout.md)
  for the depguard rules the gate enforces.
<!-- openwiki: broken internal link [/operations/deployment.md] link "/operations/deployment.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Deployment, releases and telemetry](/operations/deployment.md) for the
  release workflow, which runs this gate before publishing.
