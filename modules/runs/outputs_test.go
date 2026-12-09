package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/chat"

	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// outputModel calls the output tools it is scripted with, then finishes.
type outputModel struct {
	scriptedModel
	omu   sync.Mutex
	calls []chat.ToolCall
	seen  []string
}

func (m *outputModel) Chat(_ context.Context, req chat.Request) (chat.Response, error) {
	m.omu.Lock()
	defer m.omu.Unlock()
	for _, t := range req.Tools {
		m.seen = append(m.seen, t.Name)
	}
	if req.Messages[len(req.Messages)-1].Role == chat.RoleTool {
		return chat.Response{Role: chat.RoleAssistant, Content: "done", FinishReason: "stop"}, nil
	}
	return chat.Response{Role: chat.RoleAssistant, FinishReason: "tool_calls", ToolCalls: m.calls}, nil
}

type outputSettings struct {
	modelSettings
	model *outputModel
}

func (s outputSettings) AgentProvider(context.Context, governance.Model) (chat.Provider, chat.ModelInfo, error) {
	return s.model, chat.ModelInfo{}, nil
}

// TestWorkflowOutputs guards the workflow step contract for outputs: an agent
// writes a declared output through its output tool, the run records it, and a
// required output the run never wrote parks the run instead of letting a
// caller see a success.
func TestWorkflowOutputs(t *testing.T) {
	const doc = `workflow({
  outputs: { verdict: { type: "string", required: true }, score: { type: "number" } },
  uses: { agents: ["fast"] },
}, async () => {
  await tools.agent({ mission: "m", model: "fast" });
});`
	call := func(name, args string) chat.ToolCall {
		return chat.ToolCall{ID: name, Name: outputToolName(name), Arguments: args}
	}
	tests := []struct {
		name        string
		calls       []chat.ToolCall
		wantState   string
		wantDetail  string
		wantOutputs string
	}{
		{
			name:        "a written output is recorded",
			calls:       []chat.ToolCall{call("verdict", `{"value":"fixed"}`), call("score", `{"value":0.5}`)},
			wantState:   store.StateSucceeded,
			wantOutputs: `{"score":0.5,"verdict":"fixed"}`,
		},
		{
			name:       "a required output never written parks the run",
			calls:      []chat.ToolCall{call("score", `{"value":1}`)},
			wantState:  store.StateParked,
			wantDetail: `output "verdict" is required`,
		},
		{
			name:       "a null value leaves a required output unwritten",
			calls:      []chat.ToolCall{call("verdict", `{"value":null}`)},
			wantState:  store.StateParked,
			wantDetail: `output "verdict" is required`,
		},
		{
			name:        "a value of the wrong type is returned to the agent and not recorded",
			calls:       []chat.ToolCall{call("verdict", `{"value":"ok"}`), call("score", `{"value":"high"}`)},
			wantState:   store.StateSucceeded,
			wantOutputs: `{"verdict":"ok"}`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed, err := ParseDocument(t.Context(), doc)
			if err != nil {
				t.Fatal(err)
			}
			model := &outputModel{calls: tt.calls}
			deps := Deps{Settings: outputSettings{modelSettings{name: "x"}, model}, Toolbox: anyBox{}, Judge: &actionJudge{}}
			rc := newContext(t.Context(), &fakeWork{}, store.Run{ID: uuid.New()}, uuid.New(), nil)
			if _, err := deps.Compile(parsed)(rc, jsontext.Value(`{}`)); err != nil {
				t.Fatalf("run: %v", err)
			}
			if rc.ending == nil || rc.ending.State != tt.wantState || !strings.Contains(rc.ending.Detail, tt.wantDetail) {
				t.Fatalf("ending = %+v, want %s with detail containing %q", rc.ending, tt.wantState, tt.wantDetail)
			}
			if tt.wantOutputs != "" {
				var got, want any
				if err := json.Unmarshal(rc.ending.Outputs, &got); err != nil {
					t.Fatalf("outputs %q: %v", rc.ending.Outputs, err)
				}
				if err := json.Unmarshal([]byte(tt.wantOutputs), &want); err != nil {
					t.Fatal(err)
				}
				if mustJSON(t, got) != mustJSON(t, want) {
					t.Fatalf("outputs = %s, want %s", rc.ending.Outputs, tt.wantOutputs)
				}
			}
			if !slices.Contains(model.seen, outputToolName("verdict")) {
				t.Fatalf("the agent was offered %v, want an output tool", model.seen)
			}
		})
	}
}
