package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/archie-platform/archie-core/internal/platform/sandboxagent"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

type fakeRepos struct {
	mu           sync.Mutex
	prepared     []RepoPrepareRequest
	gated        []RepoGateRequest
	committed    []RepoCommitRequest
	openedPRs    []RepoOpenPRRequest
	applied      []RepoApplyWorkspaceRequest
	gateResult   func(RepoGateRequest) (RepoGateResult, error)
	commitResult func(RepoCommitRequest) (RepoCommitResult, error)
	openPRResult RepoOpenPRResult
	workspace    RepoWorkspace
}

func (r *fakeRepos) Prepare(_ context.Context, req RepoPrepareRequest) (RepoWorkspace, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.prepared = append(r.prepared, req)
	ws := r.workspace
	if ws.Branch == "" {
		ws = RepoWorkspace{WorkspaceID: "ws-1", Dir: "/work/repo", Branch: "archie/issue-7", BaseRef: "main", HeadRef: "abc123"}
	}
	return ws, nil
}

func (r *fakeRepos) Gate(_ context.Context, req RepoGateRequest) (RepoGateResult, error) {
	r.mu.Lock()
	r.gated = append(r.gated, req)
	fn := r.gateResult
	r.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return RepoGateResult{Passed: true, Output: "ok"}, nil
}

func (r *fakeRepos) Commit(_ context.Context, req RepoCommitRequest) (RepoCommitResult, error) {
	r.mu.Lock()
	r.committed = append(r.committed, req)
	fn := r.commitResult
	r.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return RepoCommitResult{Committed: true, SHA: "def456", Branch: req.Workspace.Branch, Pushed: req.Push}, nil
}

func (r *fakeRepos) OpenPR(_ context.Context, req RepoOpenPRRequest) (RepoOpenPRResult, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.openedPRs = append(r.openedPRs, req)
	if r.openPRResult.Number != 0 || r.openPRResult.URL != "" {
		return r.openPRResult, nil
	}
	return RepoOpenPRResult{Number: 42, URL: "https://github.test/acme/app/pull/42", Branch: req.Head}, nil
}

func (r *fakeRepos) ApplyWorkspace(_ context.Context, req RepoApplyWorkspaceRequest) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.applied = append(r.applied, req)
	return nil
}

// scriptedSandboxJudge answers each sandbox start with the next scripted
// return_result payload, recording every sandbox policy and non-sandbox action.
type scriptedSandboxJudge struct {
	mu           sync.Mutex
	sandboxes    *fakeSandboxes
	t            *testing.T
	results      []map[string]any
	policies     []sandbox.Policy
	otherActions []judgement.Request
}

func (j *scriptedSandboxJudge) Assess(_ context.Context, req judgement.Request) (judgement.Decision, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	ro := false
	if req.Connector == connectors.SandboxToolName && req.Action == connectors.SandboxStartAction {
		var p sandbox.Policy
		if err := json.Unmarshal(req.Input, &p); err == nil {
			ro = p.Workspace.ReadOnly
		}
	} else {
		j.otherActions = append(j.otherActions, req)
	}
	return judgement.Decision{
		Key:   req.Key,
		Level: judgement.ActQuietly,
		Action: judgement.Action{
			Connector: req.Connector,
			Name:      req.Action,
			Input:     req.Input,
			Digest:    req.Key,
			Effect:    connectors.Effect{ReadOnly: ro},
		},
	}, nil
}

func (j *scriptedSandboxJudge) Execute(ctx context.Context, d judgement.Decision, input jsontext.Value, _ string) (string, error) {
	if d.Action.Connector != connectors.SandboxToolName {
		return d.Action.Connector + " " + d.Action.Name + " ok", nil
	}
	var policy sandbox.Policy
	if err := json.Unmarshal(input, &policy); err != nil {
		return "", err
	}
	j.mu.Lock()
	idx := len(j.policies)
	j.policies = append(j.policies, policy)
	var payload map[string]any
	if idx < len(j.results) {
		payload = j.results[idx]
	}
	j.mu.Unlock()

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
	res, err := cs.CallTool(ctx, &sdk.CallToolParams{Name: "return_result", Arguments: payload})
	if err != nil || res.IsError {
		j.t.Errorf("sandbox return_result[%d] = %v, %+v", idx, err, res)
	}
	id := "sbx-" + policy.Task
	j.sandboxes.mu.Lock()
	j.sandboxes.started = append(j.sandboxes.started, id)
	exited := make(chan struct{})
	close(exited)
	j.sandboxes.exited[id] = exited
	j.sandboxes.mu.Unlock()
	raw, err := json.Marshal(sandbox.StartResult{
		SandboxID: id, Task: policy.Task, ReadOnly: policy.Workspace.ReadOnly, ActionClass: d.Action.Name,
	})
	return string(raw), err
}

func (j *scriptedSandboxJudge) ExecuteApproved(context.Context, judgement.Decision, judgement.Approval, jsontext.Value, string) (string, error) {
	return "", nil
}

func (j *scriptedSandboxJudge) ForRun(context.Context, uuid.UUID) ([]judgement.Decision, error) {
	return nil, nil
}

type patchSandboxes struct {
	*fakeSandboxes
	patch string
}

func (p *patchSandboxes) ReleaseSandbox(ctx context.Context, id string) (sandbox.WorkspaceResult, error) {
	_, err := p.fakeSandboxes.ReleaseSandbox(ctx, id)
	if p.patch != "" {
		return sandbox.WorkspaceResult{Format: sandbox.WorkspaceFormatPatch, Patch: p.patch}, err
	}
	return sandbox.WorkspaceResult{}, err
}

// TestCodingWorkflowsCheckCleanAgainstVocabulary guards that the shipped coding
// workflows parse cleanly, declare no unresolved template markers, and align
// with the served primitive vocabulary.
func TestCodingWorkflowsCheckCleanAgainstVocabulary(t *testing.T) {
	wantPrims := []string{primRepoPrepare, primRepoGate, primRepoCommit, primRepoOpenPR}
	gotPrims := make([]string, 0, len(Primitives()))
	for _, p := range Primitives() {
		gotPrims = append(gotPrims, p.Name)
	}
	for _, name := range wantPrims {
		if !slices.Contains(gotPrims, name) {
			t.Fatalf("Primitives() missing %q (have %v)", name, gotPrims)
		}
	}
	decls := PrimitiveDeclarations()
	for _, name := range wantPrims {
		if !strings.Contains(decls, name) {
			t.Fatalf("PrimitiveDeclarations() missing %q", name)
		}
	}
	for _, wf := range []struct {
		name string
		body string
	}{
		{ImplementWorkflow, ImplementDocument()},
		{TDDWorkflow, TDDDocument()},
		{FeasibilityWorkflow, FeasibilityDocument()},
	} {
		if strings.Contains(wf.body, "{{") {
			t.Errorf("%s document contains unresolved template syntax", wf.name)
		}
		doc, err := ParseDocument(t.Context(), wf.body)
		if err != nil {
			t.Fatalf("ParseDocument(%s): %v", wf.name, err)
		}
		if doc.Repository != RepositoryRequired {
			t.Errorf("%s repository mode = %q, want required", wf.name, doc.Repository)
		}
		if !doc.Uses.Sandbox {
			t.Errorf("%s does not declare uses.sandbox", wf.name)
		}
	}
}

// TestCodingWorkflowsRun guards the end-to-end execution of feasibility, tdd,
// and implement on the durable JS engine, including read-only and
// test-protected sandboxes, workspace hand-back, inverted TDD gates, commits,
// PR creation, and plan approval handovers.
func TestCodingWorkflowsRun(t *testing.T) {
	baseInput := jsontext.Value(`{"repository":{"owner":"acme","repo":"app","issue_number":7,"title":"Fix cart drop","ref":"main"},"issue_body":"Cart empties on reload"}`)

	t.Run("feasibility approves a PRD for implement", func(t *testing.T) {
		sandboxes := &fakeSandboxes{exited: map[string]chan struct{}{}}
		repos := &fakeRepos{}
		told := &notices{}
		judge := &scriptedSandboxJudge{
			sandboxes: sandboxes, t: t,
			results: []map[string]any{
				{"fit": true, "reasons": "Fits the architecture cleanly."},
				{
					"title":         "Persist cart state",
					"problem":       "Cart resets on reload.",
					"solution":      "Store cart ID in session cookie.",
					"files":         []map[string]any{{"path": "cart.go", "change": "modified", "note": "persist session"}},
					"acceptance":    []string{"Cart survives page reload"},
					"non_goals":     []string{"Multi-device sync"},
					"diff_estimate": "~30 lines across 1 file",
					"risks":         []string{},
				},
			},
		}
		rc := runCodingWorkflow(t, FeasibilityWorkflow, FeasibilityDocument(), baseInput, repos, sandboxes, judge, told)
		if rc.ending == nil || rc.ending.State != store.StateWaitingApproval {
			t.Fatalf("ending = %+v, want waiting_approval", rc.ending)
		}
		if len(judge.policies) != 2 || !judge.policies[0].Workspace.ReadOnly || !judge.policies[1].Workspace.ReadOnly {
			t.Fatalf("expected both feasibility sandboxes to be read-only, got %+v", judge.policies)
		}
		if judge.policies[0].Env[sandboxagent.EnvReadOnly] != "1" || judge.policies[1].Env[sandboxagent.EnvReadOnly] != "1" {
			t.Fatalf("expected ARCHIE_READ_ONLY=1 on feasibility sandboxes")
		}
		if len(told.sent) != 1 || !strings.Contains(told.sent[0].Body, "Persist cart state") {
			t.Fatalf("approval notification = %+v, want PRD body", told.sent)
		}
		if len(judge.otherActions) != 0 {
			t.Fatalf("unexpected actions on accepted feasibility: %+v", judge.otherActions)
		}
	})

	t.Run("feasibility closes and declines a non-fit", func(t *testing.T) {
		sandboxes := &fakeSandboxes{exited: map[string]chan struct{}{}}
		repos := &fakeRepos{}
		judge := &scriptedSandboxJudge{
			sandboxes: sandboxes, t: t,
			results: []map[string]any{{"fit": false, "reasons": "Out of scope for this service."}},
		}
		rc := runCodingWorkflow(t, FeasibilityWorkflow, FeasibilityDocument(), baseInput, repos, sandboxes, judge, &notices{})
		if rc.ending == nil || rc.ending.State != store.StateDeclined || rc.ending.Detail != "Out of scope for this service." {
			t.Fatalf("ending = %+v, want declined with reasons", rc.ending)
		}
		if len(judge.otherActions) != 1 || judge.otherActions[0].Connector != "github" || judge.otherActions[0].Action != "close_issue" {
			t.Fatalf("actions = %+v, want github close_issue", judge.otherActions)
		}
	})

	t.Run("tdd reproduces, proves failure, commits repro, fixes with protected tests, verifies, commits and opens PR", func(t *testing.T) {
		sandboxes := &patchSandboxes{fakeSandboxes: &fakeSandboxes{exited: map[string]chan struct{}{}}, patch: "diff --git a/cart.go b/cart.go\n"}
		repos := &fakeRepos{}
		judge := &scriptedSandboxJudge{
			sandboxes: sandboxes.fakeSandboxes, t: t,
			results: []map[string]any{
				{"summary": "Root cause in cart.go:Reset"},
				{"summary": "Added TestCartReload in cart_test.go"},
				{"summary": "Fixed Reset to keep active cart items."},
			},
		}
		rc := runCodingWorkflow(t, TDDWorkflow, TDDDocument(), baseInput, repos, sandboxes, judge, &notices{})
		if rc.ending == nil || rc.ending.State != store.StateSucceeded {
			t.Fatalf("ending = %+v, want succeeded", rc.ending)
		}
		if len(repos.prepared) != 1 || !repos.prepared[0].Tooling {
			t.Fatalf("prepared = %+v, want 1 prepare with tooling=true", repos.prepared)
		}
		if len(repos.gated) != 3 || !repos.gated[0].Repair || repos.gated[1].Expect != "test-failure" || repos.gated[2].Expect != "pass" {
			t.Fatalf("gates = %+v, want baseline(repair), proof(test-failure), verify(pass)", repos.gated)
		}
		if len(judge.policies) != 3 {
			t.Fatalf("started %d sandboxes, want 3", len(judge.policies))
		}
		if !judge.policies[0].Workspace.ReadOnly || judge.policies[1].Workspace.ReadOnly || judge.policies[2].Workspace.ReadOnly {
			t.Fatalf("read-only flags = [%v %v %v], want [true false false]",
				judge.policies[0].Workspace.ReadOnly, judge.policies[1].Workspace.ReadOnly, judge.policies[2].Workspace.ReadOnly)
		}
		if judge.policies[2].Env[sandboxagent.EnvProtectTests] != "1" {
			t.Fatalf("fix sandbox missing %s=1", sandboxagent.EnvProtectTests)
		}
		if len(repos.applied) != 2 {
			t.Fatalf("applied %d mutable sandbox patches, want 2 (repro and fix)", len(repos.applied))
		}
		if len(repos.committed) != 2 || repos.committed[0].Reference != "Refs" || repos.committed[0].Push || repos.committed[1].Reference != "Fixes" || !repos.committed[1].Push {
			t.Fatalf("commits = %+v, want repro(Refs, push=false) then fix(Fixes, push=true)", repos.committed)
		}
		if len(repos.openedPRs) != 1 || !strings.Contains(repos.openedPRs[0].Body, "Fixed Reset") {
			t.Fatalf("opened PRs = %+v, want 1 with fix summary", repos.openedPRs)
		}
	})

	t.Run("implement plans with approved plan, builds, gates, commits and opens PR", func(t *testing.T) {
		sandboxes := &fakeSandboxes{exited: map[string]chan struct{}{}}
		repos := &fakeRepos{}
		judge := &scriptedSandboxJudge{
			sandboxes: sandboxes, t: t,
			results: []map[string]any{
				{"summary": "Touch cart.go and cart_test.go."},
				{"summary": "Persisted cart across reloads."},
			},
		}
		withPlan := jsontext.Value(`{"repository":{"owner":"acme","repo":"app","issue_number":7,"title":"Persist cart"},"plan":"Use session cookie"}`)
		rc := runCodingWorkflow(t, ImplementWorkflow, ImplementDocument(), withPlan, repos, sandboxes, judge, &notices{})
		if rc.ending == nil || rc.ending.State != store.StateSucceeded {
			t.Fatalf("ending = %+v, want succeeded", rc.ending)
		}
		if !strings.Contains(judge.policies[0].Env[sandboxagent.EnvSystem], "Use session cookie") {
			t.Fatalf("plan step system prompt did not include approved plan")
		}
		if len(repos.committed) != 1 || repos.committed[0].Reference != "Implements" || !repos.committed[0].Push {
			t.Fatalf("commits = %+v, want 1 Implements+push commit", repos.committed)
		}
		if len(repos.openedPRs) != 1 || repos.openedPRs[0].Body != "Persisted cart across reloads." {
			t.Fatalf("opened PRs = %+v, want 1 with build summary", repos.openedPRs)
		}
	})

	t.Run("implement completes without opening a PR when nothing changed", func(t *testing.T) {
		sandboxes := &fakeSandboxes{exited: map[string]chan struct{}{}}
		repos := &fakeRepos{
			commitResult: func(RepoCommitRequest) (RepoCommitResult, error) {
				return RepoCommitResult{Committed: false}, nil
			},
		}
		judge := &scriptedSandboxJudge{
			sandboxes: sandboxes, t: t,
			results: []map[string]any{
				{"summary": "Check cart.go."},
				{"summary": "Already implemented."},
			},
		}
		rc := runCodingWorkflow(t, ImplementWorkflow, ImplementDocument(), baseInput, repos, sandboxes, judge, &notices{})
		if rc.ending == nil || rc.ending.State != store.StateSucceeded || rc.ending.Detail != "no changes to commit" {
			t.Fatalf("ending = %+v, want succeeded with no changes to commit", rc.ending)
		}
		if len(repos.openedPRs) != 0 {
			t.Fatalf("opened %d PRs despite empty commit, want 0", len(repos.openedPRs))
		}
	})
}

func runCodingWorkflow(t *testing.T, name, body string, input jsontext.Value, repos *fakeRepos, sandboxes Sandboxes, judge Judge, told *notices) *Context {
	t.Helper()
	doc, err := ParseDocument(t.Context(), body)
	if err != nil {
		t.Fatalf("ParseDocument(%s): %v", name, err)
	}
	endpoints := NewToolEndpoints(slog.New(slog.DiscardHandler), nil)
	t.Cleanup(endpoints.Close)
	srv := httptest.NewServer(endpoints)
	t.Cleanup(srv.Close)
	wf := Deps{
		Settings: limitedSettings{limit: 4}, Toolbox: anyBox{}, Judge: judge, Approver: &askCounter{}, Notifier: told,
		Sandboxes: sandboxes, Endpoints: endpoints, EndpointURL: srv.URL, Repos: repos,
	}.Compile(doc)
	work := &callWork{}
	run := store.Run{ID: uuid.New(), OrgID: string(governance.DefaultOrgID), WorkflowID: wid(name), Workflow: name, Version: 1, Input: input}
	rc := newContext(t.Context(), work, run, uuid.New(), nil)
	if _, err := wf(rc, input); err != nil {
		t.Fatalf("run %s: %v", name, err)
	}
	return rc
}

// TestRepoPrimitivesEnforceUsesAndContracts guards save-time and runtime
// enforcement for uses.repo and the repo_* primitive contracts (failing gates,
// empty commit handling, and dry runs).
func TestRepoPrimitivesEnforceUsesAndContracts(t *testing.T) {
	parseInvalid := []struct {
		name string
		src  string
		want string
	}{
		{
			name: "unknown repo operation",
			src:  `workflow({ repository: "required", uses: { repo: ["push"] } }, async () => {});`,
			want: "unknown repository operation",
		},
		{
			name: "repo operations forbidden when repository is none",
			src:  `workflow({ repository: "none", uses: { repo: ["prepare"] } }, async () => {});`,
			want: "when repository is none",
		},
		{
			name: "duplicate repo operation",
			src:  `workflow({ repository: "required", uses: { repo: ["commit", "commit"] } }, async () => {});`,
			want: "twice",
		},
	}
	for _, tt := range parseInvalid {
		t.Run("parse/"+tt.name, func(t *testing.T) {
			_, err := ParseDocument(t.Context(), tt.src)
			var inv *InvalidError
			if !errors.As(err, &inv) || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("ParseDocument error = %v, want *InvalidError containing %q", err, tt.want)
			}
		})
	}

	repoInput := jsontext.Value(`{"repository":{"owner":"acme","repo":"app","title":"Fix"}}`)
	runtimeCases := []struct {
		name      string
		doc       string
		dry       bool
		gateRes   RepoGateResult
		commitRes RepoCommitResult
		wantState string
		wantErr   string
		wantCalls int
	}{
		{
			name:      "undeclared repo_commit is refused before calling Repos",
			doc:       `workflow({ repository: "required", uses: { repo: ["prepare"] } }, async () => { await tools.repo_commit({ message: "hi" }); });`,
			wantState: store.StateParked, wantErr: `uses.repo`, wantCalls: 0,
		},
		{
			name:      "failing gate parks the run with gate output",
			doc:       `workflow({ repository: "required", uses: { repo: ["gate"] } }, async () => { await tools.repo_gate({ expect: "test-failure" }); });`,
			gateRes:   RepoGateResult{Passed: false, Output: "all tests passed"},
			wantState: store.StateParked, wantErr: "expected to fail", wantCalls: 1,
		},
		{
			name:      "empty commit fails by default",
			doc:       `workflow({ repository: "required", uses: { repo: ["commit"] } }, async () => { await tools.repo_commit({ message: "fix" }); });`,
			commitRes: RepoCommitResult{Committed: false},
			wantState: store.StateParked, wantErr: "no changes to commit", wantCalls: 1,
		},
		{
			name:      "dry run skips mutating repo primitives",
			doc:       `workflow({ repository: "required", uses: { repo: ["prepare", "gate", "commit", "open_pr"] } }, async () => { await tools.repo_prepare({}); await tools.repo_gate({}); await tools.repo_commit({ message: "fix", push: true }); await tools.repo_open_pr({ body: "summary" }); });`,
			dry:       true,
			wantState: store.StateSucceeded, wantCalls: 0,
		},
	}
	for _, tt := range runtimeCases {
		t.Run("runtime/"+tt.name, func(t *testing.T) {
			doc, err := ParseDocument(t.Context(), tt.doc)
			if err != nil {
				t.Fatalf("ParseDocument: %v", err)
			}
			repos := &fakeRepos{
				gateResult:   func(RepoGateRequest) (RepoGateResult, error) { return tt.gateRes, nil },
				commitResult: func(RepoCommitRequest) (RepoCommitResult, error) { return tt.commitRes, nil },
			}
			wf := Deps{Settings: onePersonPath{}, Repos: repos}.Compile(doc)
			rc := newContext(t.Context(), &fakeWork{}, store.Run{ID: uuid.New(), OrgID: "org", Input: repoInput, Dry: tt.dry}, uuid.New(), nil)
			if _, err := wf(rc, repoInput); err != nil {
				t.Fatalf("run error = %v", err)
			}
			if rc.ending == nil || rc.ending.State != tt.wantState || !strings.Contains(rc.ending.Detail, tt.wantErr) {
				t.Fatalf("ending = %+v, want %s containing %q", rc.ending, tt.wantState, tt.wantErr)
			}
			gotCalls := len(repos.prepared) + len(repos.gated) + len(repos.committed) + len(repos.openedPRs)
			if gotCalls != tt.wantCalls {
				t.Fatalf("repo host calls = %d, want %d", gotCalls, tt.wantCalls)
			}
		})
	}
}
