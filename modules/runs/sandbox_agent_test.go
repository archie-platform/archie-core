package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/samcharles93/ai-sdk/chat"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

type limitedSettings struct {
	onePersonPath
	limit int
}

func (limitedSettings) WorkflowModelForAlias(context.Context, string) (governance.Model, error) {
	return governance.Model{Model: "m", Class: "openai"}, nil
}

func (l limitedSettings) SandboxAgentsPerRun(context.Context) (int, error) { return l.limit, nil }

func (limitedSettings) AgentProvider(context.Context, governance.Model) (chat.Provider, chat.ModelInfo, error) {
	return nil, chat.ModelInfo{}, nil
}

// fakeSandboxes stands in for the sandbox host. Starting a sandbox runs the
// agent's side of the conversation over the real tool endpoint, so the step
// is exercised end to end without a gateway.
type fakeSandboxes struct {
	mu       sync.Mutex
	started  []string
	released []string
	exited   map[string]chan struct{}
}

type fakeInstance struct {
	id     string
	exited chan struct{}
}

func (i fakeInstance) ID() string              { return i.id }
func (i fakeInstance) Exited() <-chan struct{} { return i.exited }
func (i fakeInstance) ExitDetail() string      { return "exit status 0" }
func (f *fakeSandboxes) instance(id string) fakeInstance {
	f.mu.Lock()
	defer f.mu.Unlock()
	return fakeInstance{id: id, exited: f.exited[id]}
}

func (f *fakeSandboxes) SandboxInstance(id string) (sandbox.Instance, bool) {
	return f.instance(id), true
}

func (f *fakeSandboxes) ReleaseSandbox(_ context.Context, id string) (sandbox.WorkspaceResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.released = append(f.released, id)
	return sandbox.WorkspaceResult{}, nil
}

// sandboxJudge judges every sandbox start read-only and acts as the sandbox
// when its start executes: it reads its input, makes one lookup and returns a
// result naming its task.
type sandboxJudge struct {
	actionJudge
	mu        sync.Mutex
	sandboxes *fakeSandboxes
	t         *testing.T
}

func (j *sandboxJudge) Assess(ctx context.Context, req judgement.Request) (judgement.Decision, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	d, err := j.actionJudge.Assess(ctx, req)
	d.Level = judgement.ActQuietly
	d.Action.Effect.ReadOnly = true
	return d, err
}

func (j *sandboxJudge) Execute(ctx context.Context, d judgement.Decision, input jsontext.Value, _ string) (string, error) {
	var policy sandbox.Policy
	if err := json.Unmarshal(input, &policy); err != nil {
		return "", err
	}
	eps, _ := sandbox.RuntimeEndpointsFromContext(ctx)
	client := sdk.NewClient(&sdk.Implementation{Name: "sandbox-agent", Version: "1"}, nil)
	cs, err := client.Connect(ctx, &sdk.StreamableClientTransport{
		Endpoint:             eps.ToolEndpoint.URL,
		HTTPClient:           &http.Client{Transport: bearerRoundTripper{token: eps.ToolEndpoint.Token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = cs.Close() }()
	for _, call := range []struct {
		name string
		args map[string]any
	}{
		{taskInputTool, map[string]any{}},
		{"prometheus_query", map[string]any{"expr": "up"}},
		{"return_result", map[string]any{"findings": "findings for " + policy.Task}},
	} {
		res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: call.name, Arguments: call.args})
		if err != nil || res.IsError {
			j.t.Errorf("sandbox call %s = %v, %+v", call.name, err, res)
		}
	}
	id := "sbx-" + policy.Task
	j.sandboxes.mu.Lock()
	j.sandboxes.started = append(j.sandboxes.started, id)
	exited := make(chan struct{})
	close(exited)
	j.sandboxes.exited[id] = exited
	j.sandboxes.mu.Unlock()
	raw, err := json.Marshal(sandbox.StartResult{SandboxID: id, Task: policy.Task, ReadOnly: true, ActionClass: d.Action.Name})
	return string(raw), err
}

// TestSandboxAgentStep guards the sandboxed agent step contract: each agent is
// judged and started separately, its calls through the tool endpoint are
// recorded as steps, the outputs of a fan-out join as one result marked as
// untrusted, every sandbox is released, and a run may not start more agents
// than the organisation's per-run limit allows.
func TestSandboxAgentStep(t *testing.T) {
	tests := []struct {
		name         string
		angles       string
		limit        int
		wantState    string
		wantDetail   string
		wantStarts   int
		wantReturned string
	}{
		{name: "a fan-out of two joins both outputs", angles: `["capacity", "recent changes"]`, limit: 2, wantState: store.StateSucceeded, wantStarts: 2, wantReturned: "2 of 2 sandboxed agents returned a result"},
		{name: "a single agent needs no angle", angles: `[]`, limit: 2, wantState: store.StateSucceeded, wantStarts: 1, wantReturned: "1 of 1 sandboxed agents returned a result"},
		{name: "a limit of two refuses a third agent", angles: `["capacity", "recent changes", "topology"]`, limit: 2, wantState: store.StateParked, wantDetail: "limit of 2 per run"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxes := &fakeSandboxes{exited: map[string]chan struct{}{}}
			judge := &sandboxJudge{sandboxes: sandboxes, t: t}
			endpoints := NewToolEndpoints(slog.New(slog.DiscardHandler), nil)
			t.Cleanup(endpoints.Close)
			srv := httptest.NewServer(endpoints)
			t.Cleanup(srv.Close)
			box := endpointToolbox{
				decls: sampleEndpointDecls(),
				tools: map[string]connectors.Tool{"prometheus": endpointTool{lookupFn: func(context.Context, string, jsontext.Value) (string, bool, error) {
					return "94%", true, nil
				}}},
			}
			doc, err := ParseDocument(t.Context(), `workflow({ repository: "none", uses: { sandbox: true } }, async () => {
  const look = await tools.sandbox({
    id: "look",
    mission: "Investigate the alert.",
    tools: ["prometheus_query"],
    angles: `+tt.angles+`,
  });
  await tools.notify({ title: look.summary });
});`)
			if err != nil {
				t.Fatalf("ParseDocument: %v", err)
			}
			told := &notices{}
			wf := Deps{
				Settings: limitedSettings{limit: tt.limit}, Toolbox: box, Judge: judge, Approver: &askCounter{}, Notifier: told,
				Sandboxes: sandboxes, Endpoints: endpoints, EndpointURL: srv.URL,
			}.Compile(doc)
			work := &fakeWork{}
			rc := newContext(t.Context(), work, store.Run{ID: uuid.New(), OrgID: "org"}, uuid.New(), nil)
			if _, err := wf(rc, jsontext.Value(`{"event":"high cpu"}`)); err != nil {
				t.Fatalf("run error = %v", err)
			}
			if rc.ending == nil || rc.ending.State != tt.wantState || !strings.Contains(rc.ending.Detail, tt.wantDetail) {
				t.Fatalf("ending = %+v, want %s with detail containing %q", rc.ending, tt.wantState, tt.wantDetail)
			}
			if len(sandboxes.started) != tt.wantStarts || len(sandboxes.released) != tt.wantStarts {
				t.Fatalf("started %d and released %d sandboxes, want %d of each", len(sandboxes.started), len(sandboxes.released), tt.wantStarts)
			}
			if tt.wantStarts == 0 {
				return
			}
			starts := 0
			for _, r := range judge.assessed {
				if r.Connector == connectors.SandboxToolName && r.Action == connectors.SandboxStartAction {
					starts++
				}
			}
			if starts != tt.wantStarts {
				t.Fatalf("judged %d sandbox starts, want %d", starts, tt.wantStarts)
			}
			if len(told.sent) != 1 || told.sent[0].Title != tt.wantReturned {
				t.Fatalf("notices = %+v, want one titled %q", told.sent, tt.wantReturned)
			}
			outcomes := recordedOutcomes(t, work)
			if len(outcomes) != tt.wantStarts {
				t.Fatalf("recorded %d outcomes, want %d", len(outcomes), tt.wantStarts)
			}
			for _, o := range outcomes {
				if o.State != "returned" || o.Output == nil || o.Output.Findings != "findings for "+o.Task || len(o.Calls) != 3 || o.Exit != "exit status 0" {
					t.Fatalf("outcome = %+v, want a returned output of its own, three recorded calls and its exit", o)
				}
			}
			if calls := journalEntries(work); calls != 3*tt.wantStarts {
				t.Fatalf("recorded %d tool calls as steps, want %d", calls, 3*tt.wantStarts)
			}
		})
	}
}

// heldStartJudge holds every sandbox start for approval. An approved start must
// carry the tool endpoint, whichever path runs it.
type heldStartJudge struct {
	*sandboxJudge
}

func (j *heldStartJudge) Assess(ctx context.Context, req judgement.Request) (judgement.Decision, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	d, err := j.actionJudge.Assess(ctx, req)
	d.Action.Effect.ReadOnly = true
	return d, err
}

func (j *heldStartJudge) ExecuteApproved(ctx context.Context, d judgement.Decision, _ judgement.Approval, input jsontext.Value, key string) (string, error) {
	if eps, ok := sandbox.RuntimeEndpointsFromContext(ctx); !ok || eps.ToolEndpoint == nil {
		j.t.Error("an approved sandbox start ran without a tool endpoint")
		return "", errors.New("no tool endpoint")
	}
	return j.Execute(ctx, d, input, key)
}

// answeredWork answers every approval wait with the same payload.
type answeredWork struct {
	fakeWork
	payload string
}

func (w *answeredWork) Signalled(context.Context, uuid.UUID, string) (jsontext.Value, bool, error) {
	return jsontext.Value(w.payload), true, nil
}

// TestSandboxAgentHeldStart guards the sandbox start that judgement holds for
// approval: the step waits for the answer and, once approved, starts the agent
// with its tool endpoint. A denied start fails the step with the reason, and no
// path starts a sandbox without its endpoint, such as the end-of-run approval.
func TestSandboxAgentHeldStart(t *testing.T) {
	tests := []struct {
		name       string
		answer     string
		wantStarts int
		wantErr    string
	}{
		{name: "an approved start runs the agent with its tool endpoint", answer: `{"approved":true,"by":"Sam"}`, wantStarts: 1},
		{name: "a denied start fails the step and names the held start", answer: `{"approved":false,"by":"Sam"}`, wantErr: "held sandbox start was denied"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sandboxes := &fakeSandboxes{exited: map[string]chan struct{}{}}
			judge := &heldStartJudge{&sandboxJudge{
				levels:    map[string]judgement.Level{connectors.SandboxStartAction: judgement.ProposeAndWait},
				sandboxes: sandboxes, t: t,
			}}
			endpoints := NewToolEndpoints(slog.New(slog.DiscardHandler), nil)
			t.Cleanup(endpoints.Close)
			srv := httptest.NewServer(endpoints)
			t.Cleanup(srv.Close)
			box := endpointToolbox{
				decls: sampleEndpointDecls(),
				tools: map[string]connectors.Tool{"prometheus": endpointTool{lookupFn: func(context.Context, string, jsontext.Value) (string, bool, error) {
					return "94%", true, nil
				}}},
			}
			doc, err := ParseDocument(t.Context(), `workflow({ repository: "none", uses: { sandbox: true } }, async () => {
  const look = await tools.sandbox({
    id: "look",
    mission: "Investigate the alert.",
    tools: ["prometheus_query"],
  });
  await tools.notify({ title: look.summary });
});`)
			if err != nil {
				t.Fatalf("ParseDocument: %v", err)
			}
			wf := Deps{
				Settings: limitedSettings{limit: 2}, Toolbox: box, Judge: judge, Approver: &askCounter{}, Notifier: &notices{},
				Sandboxes: sandboxes, Endpoints: endpoints, EndpointURL: srv.URL,
			}.Compile(doc)
			work := &answeredWork{payload: tt.answer}
			rc := newContext(t.Context(), work, store.Run{ID: uuid.New(), OrgID: "org"}, uuid.New(), nil)
			_, err = wf(rc, jsontext.Value(`{"event":"high cpu"}`))
			if len(sandboxes.started) != tt.wantStarts {
				t.Fatalf("started %d sandboxes, want %d (run error %v)", len(sandboxes.started), tt.wantStarts, err)
			}
			if tt.wantErr == "" {
				if err != nil || rc.ending == nil || rc.ending.State != store.StateSucceeded {
					t.Fatalf("run = %v, ending %+v, want it to succeed", err, rc.ending)
				}
				return
			}
			if rc.ending == nil || !strings.Contains(rc.ending.Detail, tt.wantErr) {
				t.Fatalf("ending = %+v, error %v, want detail containing %q", rc.ending, err, tt.wantErr)
			}
		})
	}
}

func recordedOutcomes(t *testing.T, work *fakeWork) []sandboxOutcome {
	t.Helper()
	work.mu.Lock()
	defer work.mu.Unlock()
	for _, s := range work.steps {
		if strings.HasPrefix(s.Name, "sandbox-output:") {
			var out []sandboxOutcome
			if err := json.Unmarshal(s.Output, &out); err != nil {
				t.Fatalf("decode outcomes: %v", err)
			}
			return out
		}
	}
	t.Fatal("no sandbox output step recorded")
	return nil
}

func journalEntries(work *fakeWork) int {
	work.mu.Lock()
	defer work.mu.Unlock()
	var n int
	for _, s := range work.steps {
		if strings.HasPrefix(s.Name, "journal:agent:") {
			n++
		}
	}
	return n
}
