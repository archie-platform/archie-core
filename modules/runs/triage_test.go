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

type triageFakeModel struct{}

func (*triageFakeModel) Name() string { return "triage-fake" }

func (*triageFakeModel) Chat(_ context.Context, req chat.Request) (chat.Response, error) {
	if req.Messages[len(req.Messages)-1].Role == chat.RoleTool {
		return chat.Response{Role: chat.RoleAssistant, Content: "Classified.", FinishReason: "stop"}, nil
	}
	return chat.Response{
		Role: chat.RoleAssistant, FinishReason: "tool_calls",
		ToolCalls: []chat.ToolCall{{
			ID:        "classify-1",
			Name:      "return_result",
			Arguments: `{"needs_code_change":true,"workflow":"tdd","labels":["bug","checkout"],"reasons":"Reachable with a test."}`,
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
// runs github add_labels and comment_issue with the repository and verdict inputs.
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
	judge := &recordingActionJudge{}
	deps := Deps{
		Settings: investigateSettings{model: &triageFakeModel{}},
		Toolbox:  investigateBox{},
		Judge:    judge,
		Approver: &askCounter{},
		Notifier: &notices{},
	}
	work := &fakeWork{}
	run := store.Run{ID: uuid.New(), OrgID: string(governance.DefaultOrgID), Workflow: TriageWorkflow, Version: 1}
	rc := newContext(t.Context(), work, run, uuid.New(), nil)
	input := jsontext.Value(`{"repository":{"owner":"acme","repo":"app","issue_number":7,"title":"the cart is dropped"}}`)
	if _, err := deps.Compile(doc)(rc, input); err != nil {
		t.Fatalf("run triage workflow: %v", err)
	}
	if rc.ending == nil || rc.ending.State != store.StateSucceeded || !strings.Contains(rc.ending.Detail, "triaged: Reachable with a test.") {
		t.Fatalf("ending = %+v", rc.ending)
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
	labels, _ := labelIn["labels"].([]any)
	if !slices.Equal(labels, []any{"bug", "checkout"}) {
		t.Fatalf("labels = %v, want [bug checkout]", labelIn["labels"])
	}
	if judge.assessed[1].Connector != "github" || judge.assessed[1].Action != "comment_issue" {
		t.Fatalf("second action = %s %s, want github comment_issue", judge.assessed[1].Connector, judge.assessed[1].Action)
	}
}

// TestTriageDocumentPublishes guards the workflow a first start installs: it is
// checked the way publishing checks it, against an instance whose catalogue
// holds only the workflow itself.
func TestTriageDocumentPublishes(t *testing.T) {
	engine := newEngine(nil, &fakeWork{}, slog.New(slog.DiscardHandler), Options{})
	engine.Use(Deps{
		Settings:     policyModels{noDefault: true},
		Capabilities: githubConnector{},
	})
	engine.defs = nothingNamed{}
	if err := engine.checkDocument(t.Context(), "default", TriageDocument()); err != nil {
		t.Fatalf("check the triage workflow: %v", err)
	}
}

// nothingNamed is a workflow catalogue that holds no workflow, so a document
// that hands off or calls one is refused.
type nothingNamed struct{ definitions }

func (nothingNamed) Named(context.Context, string, string) (store.Identity, error) {
	return store.Identity{}, store.ErrNoWorkflow
}

// githubConnector declares the GitHub actions the triage workflow calls, so the
// document is checked against a connector that really offers them.
type githubConnector struct{}

func (githubConnector) Capabilities(_ context.Context, connector string) (connectors.Capabilities, bool, error) {
	if connector != "github" {
		return connectors.Capabilities{}, false, nil
	}
	action := func(name string) connectors.Capability {
		return connectors.Capability{Name: name, Schema: jsontext.Value(`{"type":"object"}`)}
	}
	return connectors.Capabilities{
		Actions: []connectors.Capability{action("add_labels"), action("comment_issue")},
	}, true, nil
}
