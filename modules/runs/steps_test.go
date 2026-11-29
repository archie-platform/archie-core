package runs

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/chat"

	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// actionJudge decides each action at the level named for it and remembers
// every request, so a test sees what a step asked for.
type actionJudge struct {
	levels map[string]judgement.Level
	fail   error
	// failAction limits fail to the action with this name; empty fails them all.
	failAction string
	// failFor limits fail to this many assessments; zero fails them all.
	failFor   int
	failed    int
	assessed  []judgement.Request
	decisions []judgement.Decision
	executed  int
}

func (j *actionJudge) Assess(_ context.Context, req judgement.Request) (judgement.Decision, error) {
	if j.fail != nil && (j.failAction == "" || j.failAction == req.Action) && (j.failFor == 0 || j.failed < j.failFor) {
		j.failed++
		return judgement.Decision{}, j.fail
	}
	j.assessed = append(j.assessed, req)
	d := judgement.Decision{Key: req.Key, Level: j.levels[req.Action], Action: judgement.Action{
		Connector: req.Connector, Name: req.Action, Input: req.Input, Digest: req.Action,
	}}
	j.decisions = append(j.decisions, d)
	return d, nil
}

func (j *actionJudge) Execute(context.Context, judgement.Decision, jsontext.Value, string) (string, error) {
	j.executed++
	return "done", nil
}

func (j *actionJudge) ExecuteApproved(context.Context, judgement.Decision, judgement.Approval, jsontext.Value, string) (string, error) {
	j.executed++
	return "done", nil
}

func (j *actionJudge) ForRun(context.Context, uuid.UUID) ([]judgement.Decision, error) {
	return j.decisions, nil
}

// askCounter approves every request at once and counts them. failFirst makes
// that many requests fail first, as an approvals store that is briefly down.
type askCounter struct {
	asked     int
	failFirst int
}

func (a *askCounter) Ask(_ context.Context, _ uuid.UUID, _ string, ds []judgement.Decision, _ []governance.PathStep) (approvals.Request, error) {
	a.asked++
	if a.failFirst > 0 {
		a.failFirst--
		return approvals.Request{}, errors.New("approvals unavailable")
	}
	request := approvals.Request{ID: uuid.New(), State: approvals.StatePending, Decision: ds[0]}
	for _, d := range ds {
		request.Actions = append(request.Actions, approvals.Step{
			DecisionID: d.ID, Digest: d.Action.Digest, Level: d.Level.String(),
			Action: d.Action.Connector + " " + d.Action.Name, Target: d.Action.Target.Kind + ":" + d.Action.Target.ID,
		})
	}
	return request, nil
}

func (a *askCounter) Escalate(context.Context, uuid.UUID, int, governance.PathStep) error { return nil }

func (a *askCounter) Expire(context.Context, uuid.UUID) error { return nil }

func (a *askCounter) Answered(context.Context, uuid.UUID) (approvals.Answer, bool, error) {
	return approvals.Answer{}, false, nil
}

func (a *askCounter) Accept(context.Context, uuid.UUID) error { return nil }

func (a *askCounter) Discard(context.Context, uuid.UUID, string) error { return nil }

// onePersonPath sends every request to one person.
type onePersonPath struct{}

func (onePersonPath) WorkflowModelForAlias(context.Context, string) (governance.Model, error) {
	return governance.Model{}, errors.New("no agent in these workflows")
}

func (onePersonPath) AgentProvider(context.Context, governance.Model) (chat.Provider, chat.ModelInfo, error) {
	return nil, chat.ModelInfo{}, errors.New("no agent in these workflows")
}

func (onePersonPath) EscalationPath(context.Context, string, bool) ([]governance.PathStep, error) {
	return []governance.PathStep{{Account: "p"}}, nil
}

func (onePersonPath) RecurrenceThreshold(context.Context) (int, error) { return 0, nil }
func (onePersonPath) AttemptsPerRun(context.Context) (int, error)      { return 1, nil }
func (onePersonPath) SandboxAgentsPerRun(context.Context) (int, error) { return 4, nil }
func (onePersonPath) Instructions(context.Context) (string, error)     { return "", nil }

type notices struct{ sent []deliveries.Notification }

func (n *notices) Notify(_ context.Context, msg deliveries.Notification) error {
	n.sent = append(n.sent, msg)
	return nil
}

// chats records the messages a workflow sends. Its only channel that can send
// to a chat is "chat", as a connector declaring the chat delivery would be.
type chats struct{ sent []string }

func (c *chats) Send(_ context.Context, channel, chatID, text, _ string) error {
	if channel != "chat" {
		return fmt.Errorf("connector %q declares no chat delivery", channel)
	}
	c.sent = append(c.sent, channel+"/"+chatID+": "+text)
	return nil
}

// callWork is a worker store whose started child runs end when a test says
// so: until ending is set, a call waiting on its child has nothing to read.
type callWork struct {
	signalAfter
	ending jsontext.Value
}

func (c *callWork) Signalled(ctx context.Context, id uuid.UUID, key string) (jsontext.Value, bool, error) {
	if !strings.HasPrefix(key, callSignalPrefix) {
		return c.signalAfter.Signalled(ctx, id, key)
	}
	return c.ending, c.ending != nil, nil
}

const callSignalPrefix = "call:"

// TestDocumentStepsRun guards the workflow step contract on the engine: a
// step's settings are rendered from the run's inputs and earlier results, its
// condition decides whether it runs, a failure ends the run unless the step
// continues, and every action judgement holds is put to people exactly once,
// by an approval step or before the run ends. The first step that sets an
// outcome ends the run, a failed step parks it, and a parked run retried from a
// step keeps the results of the steps before it. A call starts one child run
// however often the run restarts, and a waiting call resumes from the child's
// ending; a handoff starts the next workflow on the same input; an approval
// delivers the plan and leaves the run waiting; a message is sent once, and
// not at all in a dry run.
func TestDocumentStepsRun(t *testing.T) {
	input := jsontext.Value(`{"event":{"fields":{"host":"web-1"}}}`)
	tests := []struct {
		name       string
		doc        string
		levels     map[string]judgement.Level
		fail       error
		failAction string
		failFirst  int
		// tooDeep starts the run too deep to call another workflow, which fails
		// the step before it journals anything; the depth is back to normal when
		// the run restarts, so re-executing the step succeeds.
		tooDeep bool
		// failFor makes the judge fail that many assessments, then recover.
		failFor int
		// wantWakes is how often the run waits out a retry backoff. Each wait
		// ends with a restart from the saved steps once the wake time has passed.
		wantWakes int
		// retry retries the parked run from the named step once the failure
		// has cleared; the counts below cover both attempts.
		retry        string
		wantState    string
		wantDetail   string
		wantInput    string
		wantAssessed int
		wantAsked    int
		wantExecuted int
		wantNotice   string
		// dry runs the workflow as a dry run.
		dry bool
		// bodies are the stored workflows a step can start.
		bodies map[string]string
		// crash kills the worker as it records its first step, so the run
		// restarts having done that step's effect without recording it.
		crash bool
		// childEnding is how the started child ends: the run is expected to
		// wait for it, and a restart then finds it ended.
		childEnding string
		// wantStarted is the child runs started, in all attempts, and
		// wantChildInput the first one's input.
		wantStarted    int
		wantChildInput string
		// wantSignal is the key the first child run signals when it ends.
		wantSignal string
		wantSent   []string
	}{
		{
			name: "an action's input is rendered from the run's inputs",
			doc: `inputs: {event: {type: object}}
steps:
  - {type: connector.action, settings: {connector: host, name: clean, input: {host: "{{ inputs.event.fields.host }}"}}}
`,
			levels:    map[string]judgement.Level{"clean": judgement.ActQuietly},
			wantInput: `{"host":"web-1"}`, wantAssessed: 1, wantExecuted: 1,
		},
		{
			name: "a step whose condition doesn't hold is skipped",
			doc: `inputs: {event: {type: object}}
steps:
  - {type: connector.action, when: "inputs.event.fields.missing", settings: {connector: host, name: clean}}
`,
		},
		{
			name: "a failing step parks the run and later steps do not run",
			doc: `steps:
  - {type: connector.action, settings: {connector: host, name: clean}}
  - {type: run.notify}
`,
			fail: errors.New("judgement is down"), wantState: store.StateParked, wantDetail: "judgement is down",
		},
		{
			name: "a retry from a step keeps the results of the steps before it",
			doc: `steps:
  - {id: first, type: connector.action, settings: {connector: host, name: clean}}
  - {id: second, type: connector.action, settings: {connector: host, name: restart}}
  - {type: run.notify, settings: {title: "{{ steps.first.summary }} then {{ steps.second.summary }}"}}
`,
			levels: map[string]judgement.Level{"clean": judgement.ActQuietly, "restart": judgement.ActQuietly},
			fail:   errors.New("judgement is down"), failAction: "restart", retry: "second",
			wantState: store.StateSucceeded, wantAssessed: 2, wantExecuted: 2, wantNotice: "done then done",
		},
		{
			name: "a finish step ends the run with its status and detail",
			doc: `steps:
  - {type: workflow.finish, settings: {status: declined, detail: not worth fixing}}
  - {type: run.notify, settings: {title: too late}}
`,
			wantState: store.StateDeclined, wantDetail: "not worth fixing",
		},
		{
			name: "a finish step whose condition does not hold lets the run go on",
			doc: `inputs: {event: {type: object}}
steps:
  - {type: workflow.finish, when: "inputs.event.fields.missing", settings: {status: parked, detail: stop}}
  - {type: run.notify, settings: {title: carried on}}
`,
			wantNotice: "carried on",
		},
		{
			name: "a finish step can leave the run waiting for approval",
			doc: `steps:
  - {type: workflow.finish, settings: {status: waiting_approval, detail: needs a person}}
`,
			wantState: store.StateWaitingApproval, wantDetail: "needs a person",
		},
		{
			name: "a finish step may name the steps before it",
			doc: `steps:
  - {id: clean, type: connector.action, settings: {connector: host, name: clean}}
  - {type: workflow.finish, settings: {detail: "cleaned: {{ steps.clean.summary }}"}}
`,
			levels:       map[string]judgement.Level{"clean": judgement.ActQuietly},
			wantAssessed: 1, wantExecuted: 1, wantState: store.StateSucceeded, wantDetail: "cleaned: done",
		},
		{
			name: "a run that reaches the end of its steps completes with the last summary",
			doc: `steps:
  - {id: clean, type: connector.action, settings: {connector: host, name: clean}}
`,
			levels:       map[string]judgement.Level{"clean": judgement.ActQuietly},
			wantAssessed: 1, wantExecuted: 1, wantState: store.StateSucceeded, wantDetail: "done",
		},
		{
			name: "a failing step that continues lets the run go on",
			doc: `steps:
  - {type: connector.action, on_failure: continue, settings: {connector: host, name: clean}}
  - {type: run.notify, settings: {title: carried on}}
`,
			fail: errors.New("judgement is down"), wantNotice: "carried on",
		},
		{
			name: "an action held after the last approval step is put to people before the run ends",
			doc: `steps:
  - {type: connector.action, settings: {connector: host, name: clean}}
`,
			levels:       map[string]judgement.Level{"clean": judgement.ProposeAndWait},
			wantAssessed: 2, wantAsked: 1, wantExecuted: 1,
		},
		{
			name: "a held action is settled when the last approval step is skipped",
			doc: `inputs: {skip: {type: bool}}
steps:
  - {type: connector.action, settings: {connector: host, name: clean}}
  - {type: approval.wait, when: "inputs.skip"}
`,
			levels:       map[string]judgement.Level{"clean": judgement.ProposeAndWait},
			wantAssessed: 2, wantAsked: 1, wantExecuted: 1,
		},
		{
			name: "an approval that fails and continues is settled before the run ends",
			doc: `steps:
  - {type: connector.action, settings: {connector: host, name: clean}}
  - {type: approval.wait, on_failure: continue}
`,
			levels:       map[string]judgement.Level{"clean": judgement.ProposeAndWait},
			failFirst:    1,
			wantAssessed: 2, wantAsked: 2, wantExecuted: 1,
		},
		{
			name: "a later approval step asks only about what was held since the last",
			doc: `steps:
  - {type: connector.action, settings: {connector: host, name: clean}}
  - {type: approval.wait}
  - {type: connector.action, settings: {connector: host, name: restart}}
  - {type: approval.wait}
`,
			levels:       map[string]judgement.Level{"clean": judgement.ProposeAndWait, "restart": judgement.ProposeAndWait},
			wantAssessed: 4, wantAsked: 2, wantExecuted: 2,
		},
		{
			name: "a call that does not wait starts a child with its inputs and moves on",
			doc: `inputs: {event: {type: object}}
steps:
  - {id: child, type: workflow.call, settings: {workflow: remediate, inputs: {event: inputs.event, mode: fast}}}
  - {type: run.notify, settings: {title: carried on}}
`,
			bodies:      map[string]string{"remediate": "inputs: {event: {type: object}, mode: {type: string}}\nsteps:\n  - type: run.notify\n"},
			wantStarted: 1, wantChildInput: `{"event":{"fields":{"host":"web-1"}},"mode":"fast"}`, wantSignal: "call:child", wantNotice: "carried on",
		},
		{
			name: "a waiting call resumes after a restart without starting a second child",
			doc: `steps:
  - {id: child, type: workflow.call, settings: {workflow: remediate, wait: true}}
  - {type: run.notify, settings: {title: "{{ steps.child.result.verdict }}"}}
`,
			childEnding: `{"state":"succeeded","detail":"","error":"","outputs":{"verdict":"fixed"}}`,
			wantStarted: 1, wantNotice: "fixed",
		},
		{
			name: "a call restarted after the worker died starts the child once",
			doc: `steps:
  - {id: child, type: workflow.call, settings: {workflow: remediate, wait: true}}
  - {type: run.notify, settings: {title: "{{ steps.child.result.verdict }}"}}
`,
			crash:       true,
			childEnding: `{"state":"succeeded","detail":"","error":"","outputs":{"verdict":"fixed"}}`,
			wantStarted: 1, wantNotice: "fixed",
		},
		{
			name: "a waiting call parks the run when the child parks",
			doc: `steps:
  - {id: child, type: workflow.call, settings: {workflow: remediate, wait: true}}
  - {type: run.notify, settings: {title: too late}}
`,
			childEnding: `{"state":"parked","detail":"needs an operator","error":"","outputs":null}`,
			wantStarted: 1, wantState: store.StateParked, wantDetail: "ended parked: needs an operator",
		},
		{
			name: "a call is not started in a dry run",
			doc: `steps:
  - {type: workflow.call, settings: {workflow: remediate, wait: true}}
`,
			dry: true,
		},
		{
			name: "a handoff ends the run and starts the next workflow on the same input",
			doc: `inputs: {event: {type: object}}
steps:
  - {type: workflow.handoff, settings: {workflow: remediate, detail: needs a fix}}
  - {type: run.notify, settings: {title: too late}}
`,
			bodies:      map[string]string{"remediate": "inputs: {event: {type: object}}\nsteps:\n  - type: run.notify\n"},
			wantStarted: 1, wantChildInput: `{"event":{"fields":{"host":"web-1"}}}`, wantDetail: "needs a fix",
		},
		{
			name: "a handoff whose condition does not hold starts nothing",
			doc: `inputs: {event: {type: object}}
steps:
  - {type: workflow.handoff, when: "inputs.event.fields.missing", settings: {workflow: remediate}}
  - {type: run.notify, settings: {title: stayed}}
`,
			wantNotice: "stayed",
		},
		{
			name: "an approval delivers the plan and leaves the run waiting for approval",
			doc: `steps:
  - {type: workflow.approve, settings: {plan: restart the host, then: remediate}}
  - {type: run.notify, settings: {title: too late}}
`,
			wantState: store.StateWaitingApproval, wantDetail: "awaiting go/no-go", wantNotice: "Plan awaiting approval",
		},
		{
			name: "an approval needs a plan",
			doc: `inputs: {event: {type: object}}
steps:
  - {type: workflow.approve, settings: {document: "{{ inputs.event.fields.missing }}", then: remediate}}
`,
			wantState: store.StateParked, wantDetail: "the plan is empty",
		},
		{
			name: "a message is sent with its text rendered",
			doc: `inputs: {event: {type: object}}
steps:
  - {type: message.send, settings: {channel: chat, chat_id: ops, text: "cleaning {{ inputs.event.fields.host }}"}}
`,
			wantSent: []string{"chat/ops: cleaning web-1"},
		},
		{
			name: "a message is not sent in a dry run",
			doc: `steps:
  - {type: message.send, settings: {channel: chat, chat_id: ops, text: hello}}
`,
			dry: true,
		},
		{
			name: "a later step reads an earlier step's result",
			doc: `steps:
  - {id: clean, type: connector.action, settings: {connector: host, name: clean}}
  - {type: run.notify, settings: {title: "cleaned: {{ steps.clean.summary }}"}}
`,
			levels:       map[string]judgement.Level{"clean": judgement.ActQuietly},
			wantAssessed: 1, wantExecuted: 1, wantNotice: "cleaned: done",
		},
		{
			name: "a switch runs the case its value names, and later steps read that case's steps",
			doc: `inputs: {event: {type: object}}
steps:
  - id: route
    switch:
      on: inputs.event.fields.host
      cases:
        web-1:
          - {id: cleaned, type: connector.action, settings: {connector: host, name: clean}}
        db-1:
          - {id: restarted, type: connector.action, settings: {connector: host, name: restart}}
        default:
          - {type: connector.action, settings: {connector: host, name: restart}}
  - {type: run.notify, settings: {title: "cleaned: {{ steps.cleaned.summary }}"}}
`,
			levels:       map[string]judgement.Level{"clean": judgement.ActQuietly, "restart": judgement.ActQuietly},
			wantAssessed: 1, wantExecuted: 1, wantNotice: "cleaned: done",
		},
		{
			name: "a switch with no matching case runs its default case",
			doc: `inputs: {event: {type: object}}
steps:
  - switch:
      on: inputs.event.fields.missing
      cases:
        web-1:
          - {type: connector.action, settings: {connector: host, name: restart}}
        default:
          - {type: run.notify, settings: {title: fallback}}
`,
			wantNotice: "fallback",
		},
		{
			name: "a switch with no matching case and no default runs nothing",
			doc: `inputs: {event: {type: object}}
steps:
  - switch:
      on: inputs.event.fields.missing
      cases:
        web-1:
          - {type: connector.action, settings: {connector: host, name: restart}}
`,
		},
		{
			name: "a finish step in a case ends the run and skips the rest of the case",
			doc: `inputs: {event: {type: object}}
steps:
  - switch:
      on: inputs.event.fields.host
      cases:
        web-1:
          - {type: workflow.finish, settings: {status: declined, detail: not needed}}
          - {type: run.notify, settings: {title: too late}}
  - {type: run.notify, settings: {title: too late}}
`,
			wantState: store.StateDeclined, wantDetail: "not needed",
		},
		{
			name: "a failing step in a case parks the run under the switch",
			doc: `inputs: {event: {type: object}}
steps:
  - id: route
    switch:
      on: inputs.event.fields.host
      cases:
        web-1:
          - {type: connector.action, settings: {connector: host, name: clean}}
`,
			fail: errors.New("judgement is down"), wantState: store.StateParked, wantDetail: "step route: case web-1: judgement is down",
		},
		{
			name: "a failed step retries after its backoff and every attempt is journaled",
			doc: `steps:
  - {id: clean, type: connector.action, retry: {attempts: 3, backoff: 1h}, settings: {connector: host, name: clean}}
  - {type: run.notify, settings: {title: "{{ steps.clean.summary }}"}}
`,
			levels: map[string]judgement.Level{"clean": judgement.ActQuietly},
			fail:   errors.New("judgement is down"), failFor: 2, wantWakes: 2,
			wantAssessed: 1, wantExecuted: 1, wantNotice: "done",
		},
		{
			name: "a step that fails every attempt parks the run",
			doc: `steps:
  - {type: connector.action, retry: {attempts: 2, backoff: 1h}, settings: {connector: host, name: clean}}
  - {type: run.notify}
`,
			fail: errors.New("judgement is down"), wantWakes: 1,
			wantState: store.StateParked, wantDetail: "judgement is down",
		},
		{
			name: "a step that fails every attempt continues when on_failure says so",
			doc: `steps:
  - {type: connector.action, on_failure: continue, retry: {attempts: 2}, settings: {connector: host, name: clean}}
  - {type: run.notify, settings: {title: carried on}}
`,
			fail: errors.New("judgement is down"), wantNotice: "carried on",
		},
		{
			name: "a retry without a backoff runs again at once",
			doc: `steps:
  - {type: connector.action, retry: {attempts: 2}, settings: {connector: host, name: clean}}
`,
			levels: map[string]judgement.Level{"clean": judgement.ActQuietly},
			fail:   errors.New("judgement is down"), failFor: 1, wantAssessed: 1, wantExecuted: 1,
		},
		{
			name: "a retry replays a failure that journaled nothing as that attempt's failure",
			doc: `steps:
  - {type: workflow.call, retry: {attempts: 2, backoff: 1h}, settings: {workflow: remediate}}
`,
			tooDeep: true, wantWakes: 1, wantStarted: 1,
		},
		{
			name: "a step in a case retries after its backoff",
			doc: `inputs: {event: {type: object}}
steps:
  - switch:
      on: inputs.event.fields.host
      cases:
        web-1:
          - {type: connector.action, retry: {attempts: 2, backoff: 1h}, settings: {connector: host, name: clean}}
`,
			levels: map[string]judgement.Level{"clean": judgement.ActQuietly},
			fail:   errors.New("judgement is down"), failFor: 1, wantWakes: 1, wantAssessed: 1, wantExecuted: 1,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			doc, err := ParseDocument(tt.doc)
			if err != nil {
				t.Fatalf("ParseDocument: %v", err)
			}
			judge := &actionJudge{levels: tt.levels, fail: tt.fail, failAction: tt.failAction, failFor: tt.failFor}
			ask := &askCounter{failFirst: tt.failFirst}
			told := &notices{}
			sent := &chats{}
			wf := Deps{Settings: onePersonPath{}, Toolbox: anyBox{}, Judge: judge, Approver: ask, Notifier: told, Messenger: sent}.Compile(doc)
			work := &callWork{arrives: 1}
			work.bodies = tt.bodies
			if work.bodies == nil {
				// The workflow every call in these documents starts.
				work.bodies = map[string]string{"remediate": "steps:\n  - type: run.notify\n"}
			}
			run := store.Run{ID: uuid.New(), Dry: tt.dry}
			if tt.tooDeep {
				run.CallDepth = maxCallDepth
			}
			rc := newContext(t.Context(), work, run, uuid.New(), nil)
			restart := func() {
				rc = newContext(t.Context(), work, run, uuid.New(), slices.Clone(work.steps))
			}
			if tt.crash {
				first := 1
				work.rejectFrom = &first
			}
			_, err = wf(rc, input)
			if tt.crash {
				if !errors.Is(err, store.ErrLeaseLost) {
					t.Fatalf("first run error = %v, want the lease lost", err)
				}
				work.rejectFrom = nil
				restart()
				_, err = wf(rc, input)
			}
			for range tt.wantWakes {
				if !errors.Is(err, errSuspended) {
					t.Fatalf("run error = %v, want it waiting out a backoff", err)
				}
				endBackoff(t, work)
				run.CallDepth = 0
				restart()
				_, err = wf(rc, input)
			}
			if tt.wantWakes > 0 && len(work.wakes) != tt.wantWakes {
				t.Fatalf("run waited %d times, want %d", len(work.wakes), tt.wantWakes)
			}
			if tt.childEnding != "" {
				if !errors.Is(err, errSuspended) {
					t.Fatalf("waiting run error = %v, want it suspended", err)
				}
				work.ending = jsontext.Value(tt.childEnding)
				restart()
				_, err = wf(rc, input)
			}
			if err != nil {
				t.Fatalf("run error = %v", err)
			}
			if tt.retry != "" {
				if rc.ending == nil || rc.ending.State != store.StateParked {
					t.Fatalf("ending = %+v, want the run parked before its retry", rc.ending)
				}
				judge.fail = nil
				kept := stepsBeforeRetry(t, work.steps, tt.retry)
				rc = newContext(t.Context(), work, run, uuid.New(), kept)
				work.steps = kept
				if _, err = wf(rc, input); err != nil {
					t.Fatalf("retry error = %v", err)
				}
			}
			wantState := cmp.Or(tt.wantState, store.StateSucceeded)
			if rc.ending == nil || rc.ending.State != wantState || !strings.Contains(rc.ending.Detail, tt.wantDetail) {
				t.Fatalf("ending = %+v, want %s with detail containing %q", rc.ending, wantState, tt.wantDetail)
			}
			if len(judge.assessed) != tt.wantAssessed || ask.asked != tt.wantAsked || judge.executed != tt.wantExecuted {
				t.Fatalf("assessed %d, asked %d, executed %d; want %d, %d, %d",
					len(judge.assessed), ask.asked, judge.executed, tt.wantAssessed, tt.wantAsked, tt.wantExecuted)
			}
			if tt.wantInput != "" {
				var got, want any
				if err := json.Unmarshal(judge.assessed[0].Input, &got); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(tt.wantInput), &want); err != nil {
					t.Fatal(err)
				}
				if a, b := mustJSON(t, got), mustJSON(t, want); a != b {
					t.Fatalf("action input = %s, want %s", a, b)
				}
			}
			if len(work.started) != tt.wantStarted {
				t.Fatalf("started %d runs, want %d", len(work.started), tt.wantStarted)
			}
			if tt.wantChildInput != "" {
				var got, want any
				if err := json.Unmarshal(work.started[0].Input, &got); err != nil {
					t.Fatal(err)
				}
				if err := json.Unmarshal([]byte(tt.wantChildInput), &want); err != nil {
					t.Fatal(err)
				}
				if a, b := mustJSON(t, got), mustJSON(t, want); a != b {
					t.Fatalf("child input = %s, want %s", a, b)
				}
			}
			if tt.wantSignal != "" && work.started[0].ParentSignal != tt.wantSignal {
				t.Fatalf("child signals %q, want %q", work.started[0].ParentSignal, tt.wantSignal)
			}
			if !slices.Equal(sent.sent, tt.wantSent) {
				t.Fatalf("messages = %q, want %q", sent.sent, tt.wantSent)
			}
			if tt.wantNotice != "" && (len(told.sent) != 1 || told.sent[0].Title != tt.wantNotice) {
				t.Fatalf("notices = %+v, want one titled %q", told.sent, tt.wantNotice)
			}
		})
	}
}

// endBackoff moves the wake time of every saved retry back into the past, as
// the clock would have by the time the run is claimed again.
func endBackoff(t *testing.T, work *callWork) {
	t.Helper()
	for i, s := range work.steps {
		if !strings.HasPrefix(s.Name, "retry:") {
			continue
		}
		var mark retryMark
		if err := json.Unmarshal(s.Output, &mark); err != nil {
			t.Fatal(err)
		}
		mark.WakeAt = time.Now().Add(-time.Minute)
		raw, err := json.Marshal(mark)
		if err != nil {
			t.Fatal(err)
		}
		work.steps[i].Output = raw
	}
}

// declared is the capabilities connectors have declared, by connector name.
type declared map[string]connectors.Capabilities

func (d declared) Capabilities(_ context.Context, connector string) (connectors.Capabilities, bool, error) {
	caps, ok := d[connector]
	return caps, ok, nil
}

// TestSavingChecksConnectorReferences guards the workflow step contract at
// save time: a connector.action or message.send step that names an action,
// input or channel its connector doesn't declare is refused when the workflow
// is saved, not when it runs. An input that holds a reference can't be checked
// until the run starts, so it is skipped.
func TestSavingChecksConnectorReferences(t *testing.T) {
	caps := declared{
		"host": {Actions: []connectors.Capability{{
			Name:   "clean",
			Schema: jsontext.Value(`{"type":"object","properties":{"host":{"type":"string"}},"required":["host"]}`),
		}}},
		"chat": {Deliveries: []connectors.Capability{{Name: "chat_message"}}},
		"mail": {Deliveries: []connectors.Capability{{Name: "message"}}},
	}
	tests := []struct {
		name string
		step string
		want string
	}{
		{name: "a declared action with a matching input is accepted", step: "{type: connector.action, settings: {connector: host, name: clean, input: {host: web-1}}}"},
		{name: "an undeclared action is refused", step: "{type: connector.action, settings: {connector: host, name: reboot}}", want: `steps[0].settings.name: connector "host" declares no action "reboot"`},
		{name: "a connector that never loaded is refused", step: "{type: connector.action, settings: {connector: gone, name: clean}}", want: `steps[0].settings.name: connector "gone" isn't accepted or has never loaded`},
		{name: "an input that fails the schema is refused", step: "{type: connector.action, settings: {connector: host, name: clean, input: {host: 3}}}", want: `steps[0].settings.input: input for action "clean"`},
		{name: "a missing required input is refused", step: "{type: connector.action, settings: {connector: host, name: clean}}", want: "steps[0].settings.input"},
		{name: "an input with a reference is not checked", step: `{type: connector.action, settings: {connector: host, name: clean, input: {other: "{{ inputs.event.fields.host }}"}}}`},
		{name: "a channel that sends to a chat is accepted", step: "{type: message.send, settings: {channel: chat, chat_id: ops, text: hi}}"},
		{name: "a channel with no chat delivery is refused", step: "{type: message.send, settings: {channel: mail, chat_id: ops, text: hi}}", want: `steps[0].settings.channel: channel "mail" isn't an accepted connector that sends messages to a chat`},
		{name: "an unknown channel is refused", step: "{type: message.send, settings: {channel: gone, chat_id: ops, text: hi}}", want: `steps[0].settings.channel: channel "gone"`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			engine := newEngine(nil, &fakeWork{}, slog.New(slog.DiscardHandler), Options{})
			engine.Use(Deps{Settings: onePersonPath{}, Messenger: &chats{}, Capabilities: caps})
			_, err := engine.validateDocument(t.Context(), "inputs: {event: {type: object}}\nsteps:\n  - "+tt.step+"\n")
			switch {
			case tt.want == "" && err != nil:
				t.Fatalf("validateDocument: %v", err)
			case tt.want != "" && (err == nil || !strings.Contains(err.Error(), tt.want)):
				t.Fatalf("validateDocument error = %v, want %q", err, tt.want)
			}
		})
	}
}

// stepsBeforeRetry is what a retry from the named step keeps: the steps
// recorded before it began, and the markers written before it was entered. It
// mirrors store.Retry.
func stepsBeforeRetry(t *testing.T, steps []store.Step, from string) []store.Step {
	t.Helper()
	first, marker := -1, -1
	for _, s := range steps {
		if s.Name == enteredPrefix+from {
			marker = s.Seq
			if err := json.Unmarshal(s.Output, &first); err != nil {
				t.Fatal(err)
			}
		}
	}
	if marker < 0 {
		t.Fatalf("the run never reached step %q", from)
	}
	var kept []store.Step
	for _, s := range steps {
		if (s.Seq < first) || (s.Seq >= markerBase && s.Seq < marker) {
			kept = append(kept, s)
		}
	}
	return kept
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestRecheckingSavedWorkflowsOnCapabilityChange guards the re-check that runs
// when a connector's declarations change: a saved workflow that calls an
// action or channel the connector no longer declares is reported, pathed by
// workflow and step, so the caller can refuse the new declarations. A workflow
// that doesn't reference the connector, or one the new declarations still
// cover, is left alone.
func TestRecheckingSavedWorkflowsOnCapabilityChange(t *testing.T) {
	bodies := map[string]string{
		"triage": "steps:\n  - {type: connector.action, settings: {connector: host, name: clean, input: {host: web-1}}}\n",
		"notify": "steps:\n  - {type: message.send, settings: {channel: chat, chat_id: ops, text: hi}}\n",
		"other":  "steps:\n  - {type: connector.action, settings: {connector: mail, name: send}}\n",
	}
	full := connectors.Capabilities{
		Actions:    []connectors.Capability{{Name: "clean", Schema: jsontext.Value(`{"type":"object","properties":{"host":{"type":"string"}},"required":["host"]}`)}},
		Deliveries: []connectors.Capability{{Name: connectors.DeliveryChatMessage}},
	}
	tests := []struct {
		name      string
		connector string
		caps      connectors.Capabilities
		want      []string
	}{
		{
			name:      "a saved action the connector no longer declares is reported",
			connector: "host",
			caps:      connectors.Capabilities{Deliveries: full.Deliveries},
			want:      []string{`triage.steps[0].settings.name: connector "host" declares no action "clean"`},
		},
		{
			name:      "a saved channel that no longer sends to a chat is reported",
			connector: "chat",
			caps:      connectors.Capabilities{Actions: full.Actions},
			want:      []string{`notify.steps[0].settings.channel: channel "chat" isn't an accepted connector that sends messages to a chat`},
		},
		{
			name:      "declarations that still cover the saved workflows pass",
			connector: "host",
			caps:      full,
		},
		{
			name:      "a connector no saved workflow references passes",
			connector: "gone",
			caps:      connectors.Capabilities{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			problems, err := recheckWorkflows(bodies, tt.connector, tt.caps)
			if err != nil {
				t.Fatalf("recheckWorkflows: %v", err)
			}
			got := make([]string, len(problems))
			for i, p := range problems {
				got[i] = p.String()
			}
			if !slices.Equal(got, tt.want) {
				t.Fatalf("problems = %q, want %q", got, tt.want)
			}
		})
	}
}
