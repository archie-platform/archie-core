package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/chat"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

type triageFakeModel struct {
	args string
}

func (*triageFakeModel) Name() string { return "triage-fake" }

func (m *triageFakeModel) Chat(_ context.Context, req chat.Request) (chat.Response, error) {
	if req.Messages[len(req.Messages)-1].Role == chat.RoleTool {
		return chat.Response{Role: chat.RoleAssistant, Content: "Classified.", FinishReason: "stop"}, nil
	}
	args := m.args
	if args == "" {
		args = `{"needs_code_change":true,"workflow":"tdd","labels":["bug","checkout"],"reasons":"Reachable with a test."}`
	}
	return chat.Response{
		Role: chat.RoleAssistant, FinishReason: "tool_calls",
		ToolCalls: []chat.ToolCall{{
			ID:        "classify-1",
			Name:      "return_result",
			Arguments: args,
		}},
	}, nil
}

func (*triageFakeModel) ChatStream(context.Context, chat.Request) (chat.Stream, error) {
	return nil, nil
}

type recordingActionJudge struct {
	assessed []judgement.Request
}

func (j *recordingActionJudge) Assess(_ context.Context, req judgement.Request) (judgement.Decision, error) {
	j.assessed = append(j.assessed, req)
	return judgement.Decision{
		Key:    req.Key,
		Level:  judgement.ActQuietly,
		Action: judgement.Action{Connector: req.Connector, Name: req.Action, Input: req.Input},
	}, nil
}

func (j *recordingActionJudge) Execute(_ context.Context, d judgement.Decision, _ jsontext.Value, _ string) (string, error) {
	return d.Action.Connector + " " + d.Action.Name + " ok", nil
}

func (j *recordingActionJudge) ExecuteApproved(context.Context, judgement.Decision, judgement.Approval, jsontext.Value, string) (string, error) {
	return "", nil
}

func (j *recordingActionJudge) ForRun(context.Context, uuid.UUID) ([]judgement.Decision, error) {
	return nil, nil
}

// TestTriageDocumentParses guards the triage workflow the binary installs: the
// parser accepts it, its mission embeds the triage prompt, and a classification
// runs github add_labels and comment_issue before handing off to the chosen
// coding workflow (or finishing when no code change is needed).
func TestTriageDocumentParses(t *testing.T) {
	body := TriageDocument()
	doc, err := ParseDocument(t.Context(), body)
	if err != nil {
		t.Fatalf("parse the triage workflow: %v", err)
	}
	wantLiteral, err := json.Marshal(strings.TrimSpace(prompts.Triage()))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, string(wantLiteral)) {
		t.Fatal("the classify step's mission does not embed the triage prompt")
	}

	tests := []struct {
		name        string
		modelArgs   string
		wantDetail  string
		wantHandoff string
	}{
		{
			name:        "hands off to the classifier's chosen coding workflow",
			modelArgs:   `{"needs_code_change":true,"workflow":"tdd","labels":["bug","checkout"],"reasons":"Reachable with a test."}`,
			wantDetail:  "triaged to tdd: Reachable with a test.",
			wantHandoff: TDDWorkflow,
		},
		{
			name:       "finishes without handoff when no code change is needed",
			modelArgs:  `{"needs_code_change":false,"labels":["question"],"reasons":"Answered in the docs."}`,
			wantDetail: "triaged: Answered in the docs.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			judge := &recordingActionJudge{}
			deps := Deps{
				Settings: investigateSettings{model: &triageFakeModel{args: tt.modelArgs}},
				Toolbox:  investigateBox{},
				Judge:    judge,
				Approver: &askCounter{},
				Notifier: &notices{},
			}
			work := &callWork{}
			work.bodies = map[string]string{
				TriageWorkflow:      body,
				ImplementWorkflow:   ImplementDocument(),
				TDDWorkflow:         TDDDocument(),
				FeasibilityWorkflow: FeasibilityDocument(),
			}
			run := store.Run{ID: uuid.New(), OrgID: string(governance.DefaultOrgID), WorkflowID: wid(TriageWorkflow), Workflow: TriageWorkflow, Version: 1}
			rc := newContext(t.Context(), work, run, uuid.New(), nil)
			input := jsontext.Value(`{"repository":{"owner":"acme","repo":"app","issue_number":7,"title":"the cart is dropped"}}`)
			if _, err := deps.Compile(doc)(rc, input); err != nil {
				t.Fatalf("run triage workflow: %v", err)
			}
			if rc.ending == nil || rc.ending.State != store.StateSucceeded || rc.ending.Detail != tt.wantDetail {
				t.Fatalf("ending = %+v, want succeeded with detail %q", rc.ending, tt.wantDetail)
			}
			if len(judge.assessed) != 2 {
				t.Fatalf("assessed %d actions, want 2 (add_labels and comment_issue)", len(judge.assessed))
			}
			if judge.assessed[0].Connector != "github" || judge.assessed[0].Action != "add_labels" {
				t.Fatalf("first action = %s %s, want github add_labels", judge.assessed[0].Connector, judge.assessed[0].Action)
			}
			var labelIn map[string]any
			if err := json.Unmarshal(judge.assessed[0].Input, &labelIn); err != nil {
				t.Fatal(err)
			}
			if labelIn["owner"] != "acme" || labelIn["repo"] != "app" || labelIn["number"] != float64(7) {
				t.Fatalf("label input = %#v", labelIn)
			}
			if judge.assessed[1].Connector != "github" || judge.assessed[1].Action != "comment_issue" {
				t.Fatalf("second action = %s %s, want github comment_issue", judge.assessed[1].Connector, judge.assessed[1].Action)
			}
			if tt.wantHandoff == "" {
				if len(work.started) != 0 {
					t.Fatalf("started %d handoff runs, want 0", len(work.started))
				}
				return
			}
			if len(work.started) != 1 {
				t.Fatalf("started %d handoff runs, want 1", len(work.started))
			}
			if work.started[0].WorkflowID != wid(tt.wantHandoff) {
				t.Fatalf("handoff target = %s, want %s (%s)", work.started[0].WorkflowID, wid(tt.wantHandoff), tt.wantHandoff)
			}
			labels, _ := labelIn["labels"].([]any)
			if !slices.Equal(labels, []any{"bug", "checkout"}) {
				t.Fatalf("labels = %v, want [bug checkout]", labelIn["labels"])
			}
		})
	}
}

// TestTriageDocumentPublishes guards the starter install sequence: implement
// and tdd check clean with an empty catalogue, feasibility resolves implement,
// and triage resolves all three coding workflows once installed.
func TestTriageDocumentPublishes(t *testing.T) {
	cat := &shelf{versions: map[string][]string{}, drafts: map[string]bool{}}
	engine := newEngine(nil, &fakeWork{}, slog.New(slog.DiscardHandler), Options{})
	engine.Use(Deps{
		Settings:     policyModels{noDefault: true},
		Capabilities: githubConnector{},
	})
	engine.defs = cat

	order := []struct {
		name string
		body string
	}{
		{ImplementWorkflow, ImplementDocument()},
		{TDDWorkflow, TDDDocument()},
		{FeasibilityWorkflow, FeasibilityDocument()},
		{TriageWorkflow, TriageDocument()},
	}
	for _, wf := range order {
		if err := engine.checkDocument(t.Context(), "default", wf.body); err != nil {
			t.Fatalf("check %s workflow: %v", wf.name, err)
		}
		cat.versions[wf.name] = []string{wf.body}
	}
}

// githubConnector declares the GitHub actions the shipped workflows call, so
// each document is checked against a connector that really offers them.
type githubConnector struct{}

func (githubConnector) Capabilities(_ context.Context, connector string) (connectors.Capabilities, bool, error) {
	if connector != "github" {
		return connectors.Capabilities{}, false, nil
	}
	action := func(name string) connectors.Capability {
		return connectors.Capability{Name: name, Schema: jsontext.Value(`{"type":"object"}`)}
	}
	return connectors.Capabilities{
		Actions: []connectors.Capability{action("add_labels"), action("comment_issue"), action("close_issue")},
	}, true, nil
}
