---
type: "Reference"
title: "Chat: sessions, turns and the operator agent"
openwiki_generated: true
verified:
  - by: openwiki/0.9.0
    at: 2026-12-07T07:04:22.667Z
sources:
  - id: openwiki-source-264a349efa16933369acd13c
    resource: repo://internal/platform/prompts/prompts.go
  - id: openwiki-source-f8a57b811affdb3a016a1d8f
    resource: repo://modules/chat/actions.go
  - id: openwiki-source-5f22ec4505c468bd8e63178c
    resource: repo://modules/chat/api.go
  - id: openwiki-source-d0e83146af024e783342faf8
    resource: repo://modules/chat/chat.go
  - id: openwiki-source-03d6340cfe81c4c865e7753a
    resource: repo://modules/chat/guard.go
  - id: openwiki-source-2fbf4fb39eb7b122afa26550
    resource: repo://modules/chat/history.go
  - id: openwiki-source-e8aada3399df1510e0740e13
    resource: repo://modules/chat/prohibited_test.go
  - id: openwiki-source-e17698a58d69a05cce31a7f6
    resource: repo://modules/chat/tools.go
  - id: openwiki-source-3a39df27bab2947a89f57cd5
    resource: repo://modules/chat/turn.go
generated: { by: "pi", at: "2026-12-07T07:04:22.667Z" }
---


# Chat: sessions, turns and the operator agent

`modules/chat` is the conversation between the operator and Archie on the
dashboard. Its package doc states the two properties everything else follows
from: a turn "is stored before it is acknowledged", and "everything it streams
is recorded, so a reader that reconnects replays it and a restart loses nothing
it reported."

The agent answering a turn is not a lesser agent. It uses the same connector
tools and the same judgement a workflow run uses: `Judge` is
`Assess` / `Execute` / `ExecuteApproved`, exactly the engine's interface.

## Sessions and turns

```
session ── turns (ordered by seq)
             ├─ state: queued → running → succeeded | failed | cancelled
             ├─ reply, reasoning, failure text
             └─ recorded events: reasoning, delta, tool, navigate, approval,
                                 action, done, error, cancelled
```

The API is session-shaped:

| Operation | Path |
| --- | --- |
| `list-chat-sessions`, `create-chat-session` | `/api/chat/sessions` |
| `rename-chat-session`, `delete-chat-session` | `/api/chat/sessions/{id}` |
| `list-chat-turns`, `send-chat-turn` | `/api/chat/sessions/{id}/turns` |
| `get-chat-turn`, `cancel-chat-turn` | `/api/chat/turns/{id}` |
| `stream-chat-turn` | `/api/chat/turns/{id}/events` |

`send-chat-turn` answers **202 Accepted**: the message is stored, and the reply
is produced afterwards by the work loop. Nothing waits for a model in the
request path.

## The work loop

`Work` starts by failing every turn a stopped process left running, with a
visible reason ("Archie restarted before this turn finished. Send it again.").
Then it loops:

- **Concurrency is capped** at four turns at once, and turns are claimed from
  the store rather than held in memory.
- **It waits on the next deadline**, not on a tick: after settling held actions
  and starting queued turns it reports how long to sleep until the earliest step
  deadline, or the retry delay after a failure, or a 30-second fallback that
  only covers a row another instance wrote or a wake that arrived while busy.
  `Wake` pokes the loop, so idle costs nothing.
- **Each turn is bounded** at 16 model steps and 10 minutes.

Every turn's writes after the model finishes use `context.WithoutCancel`, so a
cancelled or timed-out turn still records how it ended.

## Acting as the owner, not as the model

`actingAs` builds the request context as the conversation's owner would have it,
reading their **current** memberships. A turn therefore never acts with access
its owner has since lost, and the model never determines whose authority it is
using. `tools` then offers only what that principal may use: discovery makes the
same per-tool decision that invocation makes, so the model is never told about a
tool the person could not call.

Two failure modes are handled explicitly rather than papered over:

- **Tool name collisions are withheld from both.** A connector and an MCP server
  can declare names that collapse to the same tool name; offering one would make
  the model's call ambiguous, so both are hidden.
- **A withdrawn tool ends the turn.** The stream client builds the tool schemas
  once, so `guardedProvider` re-checks the offered set before every model
  request. If a tool is no longer permitted, the turn fails with "this
  conversation's tools changed or are unavailable; send the message again"
  rather than letting the model keep seeing a stale schema.

## What chat refuses outright

Chat will not run a tool whose declaration is `ProhibitedInChat()`: one that
changes privileges, accesses secrets, or never declared its effects. The check
happens twice, on discovery and again on invocation, and it applies to the
organisation owner too, because the reason is the kind of action, not the
person. The refusal text says what to do instead:

> chat can't run that tool: it changes privileges, accesses secrets or doesn't
> declare its effects. Use the dashboard

`TestChatOffersAndRunsOnlyDeclaredHarmlessTools` guards it, including the case
where a call is made against a declaration that was harmless when it was offered.

## Taint: untrusted content tightens the controls

A connector declaration carries a trust level. When a tool whose level is
anything but `Trusted` returns, `taintIfUntrusted` sets the **session's** taint
flag *before* the output reaches the model. Two consequences follow:

1. **Memory writes are refused** in a tainted conversation, so untrusted content
   cannot become a durable "fact". The person can ask again in a fresh
   conversation.
2. **Runnable actions are raised to propose-and-wait** by `taintCeiling`, which
   appends a `taint` verdict and sets the level to `ProposeAndWait`. A refusal
   (`Never`) is left alone: a confirmation never converts a refusal into a
   permit.

Both readings fail closed. An unreadable taint state counts as tainted, and a
failed taint write is an error rather than silently clean output.

## Held actions

When judgement holds an action, `hold` puts it to the first step of the
escalation path and shows the request in the conversation. A decision that
cannot be bound completely, meaning its approval bindings don't cover the whole
action, "is never put to anyone".

Answers arrive through `Signal`, which reports `false` when the ID is not a chat
turn so the caller can pass the answer on to the run waiting for it. The answer
is stored before anything runs, and the work loop runs an approved action once.
Actions move through `waiting`, `approved`, `running`, `succeeded`, `failed`,
`denied`, `expired` or `unknown`.

## Streaming and replay

`stream-chat-turn` is a server-sent event stream **from a cursor**: each frame
carries a `seq` and a type, and the stream ends after `done`, `error` or
`cancelled`.

The replay is real rather than a best effort:

- Streamed text is flushed to the store every 150ms, so a long reply is durable
  while it is still being produced.
- `drain` consumes the whole `FullStream` whatever happens. Its comment is the
  reason: "the stream's writes are synchronous, so it is read to its close
  whatever happens, or the producer stalls." That is the project invariant about
  draining the model stream, and this is where it is implemented.
- A reconnecting reader starts from its cursor and sees what it missed, because
  the frames are rows rather than a live-only channel.

## Building the prompt

The system prompt comes from `prompts.ChatSystem` in `internal/platform/prompts`,
as a file rather than a string in code. Its context is the available tools,
the channel, what page the operator is on, the model name, the session ID, the
memory block, the organisation's standing instructions, and the current time.

History is bounded deliberately. Up to 200 earlier turns are read, then the
middle is replaced by a summary while the newest 20 messages survive, because
they are what the next reply answers. The replay budget comes from the model's
published context window, halved; a model whose window the catalogue doesn't
publish gets an assumed budget of 64,000. Memory is read only if the principal
may read `KindMemory`, and the memory block is built for the turn's owner.

## Where to look

<!-- openwiki: broken internal link [/runs/agent-execution.md] link "/runs/agent-execution.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Agent execution: sandboxes, containers and prompts](/runs/agent-execution.md)
  for the workflow-side agent and the prompts package.
<!-- openwiki: broken internal link [/judgement/guards.md] link "/judgement/guards.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Judgement: guards, action types and autonomy](/judgement/guards.md) for what
  `Assess` returns and what the levels mean.
<!-- openwiki: broken internal link [/approvals-and-proposals.md] link "/approvals-and-proposals.md" is root-absolute, which no real consumer resolves against the repository root (not a coding agent reading the page, not GitHub's Markdown renderer, not a local viewer); use a path relative to this file instead. Fix the href or restore the target, then delete this comment. -->
- [Approvals and proposals](/approvals-and-proposals.md) for the escalation path
  a held action follows.
