package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/agentloop"
	"github.com/samcharles93/ai-sdk/chat"
	"github.com/samcharles93/ai-sdk/core"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

type recordingJudge struct {
	mu       sync.Mutex
	level    judgement.Level
	readOnly bool
	keys     []string
	executed int
	err      error
}

func (j *recordingJudge) Assess(_ context.Context, req judgement.Request) (judgement.Decision, error) {
	j.mu.Lock()
	j.keys = append(j.keys, req.Key)
	j.mu.Unlock()
	d := judgement.Decision{
		Key:   req.Key,
		Level: j.level,
		Action: judgement.Action{
			Connector: req.Connector,
			Name:      req.Action,
			Input:     req.Input,
			Digest:    req.Action + ":" + string(req.Input),
		},
	}
	d.Action.Effect.ReadOnly = j.readOnly
	return d, nil
}

func (j *recordingJudge) Execute(_ context.Context, d judgement.Decision, _ jsontext.Value, _ string) (string, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.err != nil {
		return "", j.err
	}
	if !d.Level.Runs() {
		return "", judgement.ErrHeld
	}
	j.executed++
	return `{"status":"ok"}`, nil
}

func (j *recordingJudge) ExecuteApproved(_ context.Context, _ judgement.Decision, _ judgement.Approval, _ jsontext.Value, _ string) (string, error) {
	j.mu.Lock()
	j.executed++
	j.mu.Unlock()
	return `{"status":"approved-ok"}`, nil
}

func (j *recordingJudge) ForRun(context.Context, uuid.UUID) ([]judgement.Decision, error) {
	return nil, nil
}

type codemodeFakeBox struct {
	decls []connectors.Declaration
	delay map[string]time.Duration
}

func (b codemodeFakeBox) Declarations(context.Context) []connectors.Declaration { return b.decls }
func (b codemodeFakeBox) Tool(context.Context, string) (connectors.Tool, bool) {
	return codemodeFakeTool{delay: b.delay}, true
}

type codemodeFakeTool struct {
	connectors.Tool
	delay map[string]time.Duration
}

func (t codemodeFakeTool) Lookup(_ context.Context, name string, input jsontext.Value) (string, bool, error) {
	if d := t.delay[name]; d > 0 {
		time.Sleep(d)
	}
	return string(input), true, nil
}

type codemodeScriptModel struct {
	code        string
	toolReplies []string
}

func (m *codemodeScriptModel) Name() string { return "codemode-fake" }

func (m *codemodeScriptModel) Chat(_ context.Context, req chat.Request) (chat.Response, error) {
	last := req.Messages[len(req.Messages)-1]
	if last.Role == chat.RoleTool {
		m.toolReplies = append(m.toolReplies, last.Content)
		return chat.Response{Role: chat.RoleAssistant, Content: "finished: " + last.Content, FinishReason: "stop"}, nil
	}
	args, _ := json.Marshal(codemodeInput{Code: m.code})
	return chat.Response{
		Role: chat.RoleAssistant, FinishReason: "tool_calls",
		ToolCalls: []chat.ToolCall{{ID: "call-cm", Name: codemodeToolName, Arguments: string(args)}},
	}, nil
}

func (m *codemodeScriptModel) ChatStream(context.Context, chat.Request) (chat.Stream, error) {
	return nil, errors.New("not streamed")
}

// TestAgentCodemodeDeterministicKeysAndOutcomeUnknown guards nested idempotency
// keys under Promise.all and ensures ErrOutcomeUnknown cannot be swallowed by
// a script's try/catch block.
func TestAgentCodemodeDeterministicKeysAndOutcomeUnknown(t *testing.T) {
	t.Run("nested idempotency keys follow CallIndex order under Promise.all", func(t *testing.T) {
		decls := []connectors.Declaration{
			{Connector: "ops", Kind: connectors.KindAction, Name: "first", Schema: jsontext.Value(`{"type":"object"}`)},
			{Connector: "ops", Kind: connectors.KindAction, Name: "second", Schema: jsontext.Value(`{"type":"object"}`)},
		}
		judge := &recordingJudge{level: judgement.ActQuietly}
		work := &fakeWork{}
		rc := newContext(t.Context(), work, store.Run{ID: uuid.New()}, uuid.New(), nil)
		model := &codemodeScriptModel{
			code: `return await Promise.all([tools.ops_first({n: 1}), tools.ops_second({n: 2})]);`,
		}
		res, err := rc.Agent(AgentRequest{
			Name: "cm-keys", Provider: model, Model: "m", Prompt: "run both",
			Tools: map[string]*core.Tool{
				codemodeToolName: newCodemodeTool(rc, codemodeFakeBox{decls: decls}, judge, nil, decls, false),
			},
		})
		if err != nil {
			t.Fatalf("Agent: %v", err)
		}
		if !res.Completed {
			t.Fatalf("Completed = false, stop = %s %s", res.StopReason, res.Detail)
		}
		if judge.executed != 2 {
			t.Fatalf("executed = %d, want 2", judge.executed)
		}
		for _, k := range judge.keys {
			if !strings.HasSuffix(k, ":0") && !strings.HasSuffix(k, ":1") {
				t.Fatalf("unexpected nested key %q", k)
			}
		}
		// Replay on a resumed context must produce the exact same nested keys.
		resumed := newContext(t.Context(), &fakeWork{steps: work.steps}, rc.run, uuid.New(), work.steps)
		judge2 := &recordingJudge{level: judgement.ActQuietly}
		if _, err := resumed.Agent(AgentRequest{
			Name: "cm-keys", Provider: &codemodeScriptModel{code: model.code}, Model: "m", Prompt: "run both",
			Tools: map[string]*core.Tool{
				codemodeToolName: newCodemodeTool(resumed, codemodeFakeBox{decls: decls}, judge2, nil, decls, false),
			},
		}); err != nil {
			t.Fatalf("resumed Agent: %v", err)
		}
		if len(judge2.keys) != 0 || judge2.executed != 0 {
			t.Fatalf("resumed run re-executed tools: keys=%v executed=%d", judge2.keys, judge2.executed)
		}
	})

	t.Run("ErrOutcomeUnknown inside try/catch aborts sandbox and stops agent loop", func(t *testing.T) {
		decls := []connectors.Declaration{
			{Connector: "ops", Kind: connectors.KindAction, Name: "restart", Schema: jsontext.Value(`{"type":"object"}`)},
		}
		judge := &recordingJudge{level: judgement.ActQuietly, err: connectors.ErrOutcomeUnknown}
		work := &fakeWork{}
		rc := newContext(t.Context(), work, store.Run{ID: uuid.New()}, uuid.New(), nil)
		model := &codemodeScriptModel{
			code: `try { await tools.ops_restart({}); return "swallowed"; } catch (e) { return "caught: " + e.message; }`,
		}
		res, err := rc.Agent(AgentRequest{
			Name: "cm-unknown", Provider: model, Model: "m", Prompt: "restart",
			Tools: map[string]*core.Tool{
				codemodeToolName: newCodemodeTool(rc, codemodeFakeBox{decls: decls}, judge, nil, decls, false),
			},
		})
		if err != nil {
			t.Fatalf("Agent returned error %v, want StopOutcomeUnknown result", err)
		}
		if res.Completed || res.StopReason != agentloop.StopOutcomeUnknown {
			t.Fatalf("Agent result = %+v, want StopOutcomeUnknown", res)
		}
		if len(model.toolReplies) != 0 {
			t.Fatalf("model saw tool reply %v after ErrOutcomeUnknown", model.toolReplies)
		}
	})
}

// TestAgentCodemodeDryRunAndHeldActions verifies dry-run skipping and held
// action reporting inside codemode.
func TestAgentCodemodeDryRunAndHeldActions(t *testing.T) {
	decls := []connectors.Declaration{
		{Connector: "ops", Kind: connectors.KindLookup, Name: "status", Schema: jsontext.Value(`{"type":"object"}`)},
		{Connector: "ops", Kind: connectors.KindAction, Name: "restart", Schema: jsontext.Value(`{"type":"object"}`)},
	}

	t.Run("dry run judges action without executing", func(t *testing.T) {
		judge := &recordingJudge{level: judgement.ActQuietly}
		work := &fakeWork{}
		rc := newContext(t.Context(), work, store.Run{ID: uuid.New(), Dry: true}, uuid.New(), nil)
		model := &codemodeScriptModel{
			code: `const s = await tools.ops_status({host: "web-1"}); const r = await tools.ops_restart({host: "web-1"}); return {s, r};`,
		}
		res, err := rc.Agent(AgentRequest{
			Name: "cm-dry", Provider: model, Model: "m", Prompt: "check",
			Tools: map[string]*core.Tool{
				codemodeToolName: newCodemodeTool(rc, codemodeFakeBox{decls: decls}, judge, nil, decls, false),
			},
		})
		if err != nil {
			t.Fatalf("Agent: %v", err)
		}
		if !res.Completed || judge.executed != 0 || len(judge.keys) != 1 {
			t.Fatalf("completed=%v executed=%d keys=%v", res.Completed, judge.executed, judge.keys)
		}
		if !strings.Contains(res.Answer, "dry run:") || !strings.Contains(res.Answer, "web-1") {
			t.Fatalf("answer = %q, want lookup + dry run summary", res.Answer)
		}
	})

	t.Run("held action inside codemode reports held status", func(t *testing.T) {
		judge := &recordingJudge{level: judgement.ProposeAndWait}
		work := &fakeWork{}
		rc := newContext(t.Context(), work, store.Run{ID: uuid.New()}, uuid.New(), nil)
		model := &codemodeScriptModel{
			code: `return await tools.ops_restart({host: "web-1"});`,
		}
		res, err := rc.Agent(AgentRequest{
			Name: "cm-held", Provider: model, Model: "m", Prompt: "restart",
			Tools: map[string]*core.Tool{
				codemodeToolName: newCodemodeTool(rc, codemodeFakeBox{decls: decls}, judge, nil, decls, false),
			},
		})
		if err != nil {
			t.Fatalf("Agent: %v", err)
		}
		if !res.Completed || judge.executed != 0 || len(judge.keys) != 1 {
			t.Fatalf("completed=%v executed=%d keys=%v", res.Completed, judge.executed, judge.keys)
		}
		if !strings.Contains(res.Answer, "held at propose_and_wait") {
			t.Fatalf("answer = %q, want held message", res.Answer)
		}
	})
}
