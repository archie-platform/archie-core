package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/chat"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/memory"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// TestCuratorDocumentParses guards the curator pass workflow the binary
// installs: a document the parser refuses fails the boot that installs it, and a
// mission the prompt never reached turns the pass into a one-word instruction.
func TestCuratorDocumentParses(t *testing.T) {
	body := CuratorDocument()
	doc, err := ParseDocument(t.Context(), body)
	if err != nil {
		t.Fatalf("parse the curator pass workflow: %v", err)
	}
	if !slices.Equal(doc.Uses.ReadOnlyAgents, []string{"default"}) || doc.Repository != RepositoryNone {
		t.Fatalf("uses = %+v, repository = %q, want read_only_agents=[default] and repository=none", doc.Uses, doc.Repository)
	}
	want := strings.NewReplacer(`\`, `\\`, "`", "\\`", "${", `\${`).Replace(strings.TrimSpace(prompts.CuratorPass()))
	if !strings.Contains(body, want) {
		t.Fatal("the review step's mission does not contain the curator pass prompt")
	}
}

type fakeRunLister struct {
	runs []RunView
}

func (f fakeRunLister) Recent(context.Context, string, RunFilter) ([]RunView, error) {
	return f.runs, nil
}

type fakeIncidentReader struct {
	incidents []memory.Incident
}

func (f fakeIncidentReader) Recent(context.Context, int) ([]memory.Incident, error) {
	return f.incidents, nil
}

type fakeProposalFiler struct {
	drafts []ProposalDraft
}

func (f *fakeProposalFiler) FileProposal(_ context.Context, draft ProposalDraft) (FiledProposal, error) {
	f.drafts = append(f.drafts, draft)
	return FiledProposal{ID: uuid.New(), Kind: draft.Kind, State: "pending", Title: draft.Title}, nil
}

type platformBox struct {
	tool  connectors.Tool
	decls []connectors.Declaration
}

func (b platformBox) Declarations(context.Context) []connectors.Declaration { return nil }
func (b platformBox) PlatformDeclarations() []connectors.Declaration        { return b.decls }
func (b platformBox) Tool(_ context.Context, ref string) (connectors.Tool, bool) {
	if ref == connectors.PlatformToolName || ref == connectors.PlatformInstallationID.String() {
		return b.tool, true
	}
	return nil, false
}

// platformJudge exercises Resolve and Invoke through the real platform tool
// while recording every assessed action and honouring per-action ceilings.
type platformJudge struct {
	tool     connectors.Tool
	levels   map[string]judgement.Level
	assessed []judgement.Request
}

func (j *platformJudge) Assess(ctx context.Context, req judgement.Request) (judgement.Decision, error) {
	j.assessed = append(j.assessed, req)
	res, err := j.tool.Resolve(ctx, req.Action, req.Input)
	if err != nil {
		return judgement.Decision{}, err
	}
	level := judgement.ActQuietly
	if l, ok := j.levels[req.Action]; ok {
		level = l
	}
	return judgement.Decision{
		ID:       uuid.New(),
		Key:      req.Key,
		Workflow: req.Workflow,
		Level:    level,
		Reason:   "test policy",
		Action: judgement.Action{
			Connector:    req.Connector,
			Installation: j.tool.Installation(),
			Name:         req.Action,
			Input:        req.Input,
			Digest:       connectors.Digest(req.Action, req.Input),
			Target:       res.Target,
			Effect:       res.Effect,
		},
	}, nil
}

func (j *platformJudge) Execute(ctx context.Context, d judgement.Decision, input jsontext.Value, key string) (string, error) {
	if d.Level == judgement.Never {
		return "", fmt.Errorf("%w: refused", judgement.ErrRefused)
	}
	if !d.Level.Runs() {
		return "", judgement.ErrHeld
	}
	return j.tool.Invoke(ctx, connectors.Invocation{
		Action:         d.Action.Name,
		Input:          input,
		IdempotencyKey: key,
		Digest:         d.Action.Digest,
	})
}

func (j *platformJudge) ExecuteApproved(context.Context, judgement.Decision, judgement.Approval, jsontext.Value, string) (string, error) {
	return "", nil
}

func (j *platformJudge) ForRun(context.Context, uuid.UUID) ([]judgement.Decision, error) {
	return nil, nil
}

type curatorScriptModel struct {
	step       int
	code       string
	lastResult string
}

func (*curatorScriptModel) Name() string { return "curator-fake" }

func (m *curatorScriptModel) Chat(_ context.Context, req chat.Request) (chat.Response, error) {
	m.step++
	if m.step == 1 {
		args, _ := json.Marshal(map[string]any{"code": m.code, "summary": "inspect runs, incidents and file proposal"})
		return chat.Response{
			Role: chat.RoleAssistant, FinishReason: "tool_calls",
			ToolCalls: []chat.ToolCall{{ID: "call-1", Name: codemodeToolName, Arguments: string(args)}},
		}, nil
	}
	for _, msg := range req.Messages {
		if msg.Role == chat.RoleTool {
			m.lastResult = msg.Content
		}
	}
	return chat.Response{Role: chat.RoleAssistant, Content: "curator review complete", FinishReason: "stop"}, nil
}

func (*curatorScriptModel) ChatStream(context.Context, chat.Request) (chat.Stream, error) {
	return nil, nil
}

// TestCuratorPassJudgesAndRunsPlatformTools guards #177: a curator-pass run
// sees archie_list_runs, archie_list_incidents and archie_file_proposal on its
// read-only tool set, every call goes through judgement, and a refusal blocks
// filing a proposal.
func TestCuratorPassJudgesAndRunsPlatformTools(t *testing.T) {
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	script := `
const runs = await tools.archie_list_runs({ limit: 10 });
const incidents = await tools.archie_list_incidents({ limit: 10 });
const proposal = await tools.archie_file_proposal({
  kind: "root_cause_fix",
  title: "Fix recurring disk pressure",
  summary: "Two hosts hit disk-pressure in the last 24h.",
  target_kind: "host",
  target_id: "web-1",
  change: { cause: "disk-pressure" },
});
return { runs: runs.length, targets: incidents.map(i => i.target.kind + ":" + i.target.id), proposal_state: proposal.state };
`
	tests := []struct {
		name         string
		levels       map[string]judgement.Level
		wantFiled    int
		wantAssessed []string
		wantInOutput []string
	}{
		{
			name:         "curator pass lists runs, reads cross-target incidents and files a judged proposal",
			wantFiled:    1,
			wantAssessed: []string{PlatformActionListRuns, PlatformActionListIncidents, PlatformActionFileProposal},
			wantInOutput: []string{`"runs":2`, `host:web-1`, `db:pg-1`, `"proposal_state":"pending"`},
		},
		{
			name:         "judgement refusal blocks file_proposal before touching proposals",
			levels:       map[string]judgement.Level{PlatformActionFileProposal: judgement.Never},
			wantFiled:    0,
			wantAssessed: []string{PlatformActionListRuns, PlatformActionListIncidents, PlatformActionFileProposal},
			wantInOutput: []string{"refused"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			filer := &fakeProposalFiler{}
			tool, decls := NewPlatformTool(
				string(governance.DefaultOrgID),
				fakeRunLister{runs: []RunView{
					{ID: uuid.New(), Workflow: "investigate", State: store.StateFailed, Error: "timeout"},
					{ID: uuid.New(), Workflow: "triage", State: store.StateSucceeded},
				}},
				fakeIncidentReader{incidents: []memory.Incident{
					{RunID: uuid.New(), Target: memory.Target{Kind: "host", ID: "web-1"}, At: now, Cause: "disk-pressure", Summary: "var full"},
					{RunID: uuid.New(), Target: memory.Target{Kind: "db", ID: "pg-1"}, At: now.Add(-time.Hour), Cause: "oom", Summary: "killed"},
				}},
				filer,
			)
			judge := &platformJudge{tool: tool, levels: tc.levels}
			model := &curatorScriptModel{code: script}
			deps := Deps{
				Settings: investigateSettings{model: model},
				Toolbox:  platformBox{tool: tool, decls: decls},
				Judge:    judge,
			}
			doc, err := ParseDocument(t.Context(), CuratorDocument())
			if err != nil {
				t.Fatalf("parse curator-pass: %v", err)
			}
			runID := uuid.New()
			run := store.Run{ID: runID, OrgID: string(governance.DefaultOrgID), Workflow: CuratorWorkflow, Version: 1}
			rc := newContext(t.Context(), &fakeWork{}, run, uuid.New(), nil)
			if _, err := deps.Compile(doc)(rc, jsontext.Value(`{}`)); err != nil {
				t.Fatalf("curator-pass run failed: %v", err)
			}
			gotActions := make([]string, 0, len(judge.assessed))
			for _, req := range judge.assessed {
				if req.Connector != connectors.PlatformToolName {
					t.Fatalf("assessed connector = %q, want %q", req.Connector, connectors.PlatformToolName)
				}
				gotActions = append(gotActions, req.Action)
			}
			if !slices.Equal(gotActions, tc.wantAssessed) {
				t.Fatalf("judged actions = %v, want %v", gotActions, tc.wantAssessed)
			}
			if len(filer.drafts) != tc.wantFiled {
				t.Fatalf("filed proposals = %d, want %d", len(filer.drafts), tc.wantFiled)
			}
			if tc.wantFiled > 0 && filer.drafts[0].OriginRunID != runID {
				t.Fatalf("proposal origin_run_id = %s, want %s", filer.drafts[0].OriginRunID, runID)
			}
			for _, sub := range tc.wantInOutput {
				if !strings.Contains(model.lastResult, sub) {
					t.Fatalf("tool result %q missing %q", model.lastResult, sub)
				}
			}
		})
	}
}
