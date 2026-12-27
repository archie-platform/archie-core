package chat

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/chat"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
)

type limitSettings struct {
	Settings
	model     governance.Model
	provider  chat.Provider
	limits    governance.ChatLimits
	limitsErr error
}

func (s limitSettings) ChatModelForAlias(context.Context, string) (governance.Model, error) {
	return s.model, nil
}

func (s limitSettings) Instructions(context.Context) (string, error) { return "", nil }

func (s limitSettings) AgentProvider(context.Context, governance.Model) (chat.Provider, chat.ModelInfo, error) {
	return s.provider, chat.ModelInfo{}, nil
}

func (s limitSettings) EscalationPath(context.Context, string, bool) ([]governance.PathStep, error) {
	return []governance.PathStep{{Account: alice}}, nil
}

func (s limitSettings) ChatLimits(context.Context) (governance.ChatLimits, error) {
	if s.limitsErr != nil {
		return governance.ChatLimits{}, s.limitsErr
	}
	return s.limits, nil
}

// scriptedProvider returns a sequence of canned streams and records each
// request it receives.
type scriptedProvider struct {
	steps    [][]chat.Chunk
	requests []chat.Request
}

func (p *scriptedProvider) Name() string { return "scripted" }

func (p *scriptedProvider) Chat(context.Context, chat.Request) (chat.Response, error) {
	return chat.Response{}, errors.New("unexpected non-streaming call")
}

func (p *scriptedProvider) ChatStream(_ context.Context, req chat.Request) (chat.Stream, error) {
	p.requests = append(p.requests, req)
	idx := len(p.requests) - 1
	if idx >= len(p.steps) {
		return &sliceStream{chunks: []chat.Chunk{{Delta: "done", FinishReason: "stop", Done: true}}}, nil
	}
	return &sliceStream{chunks: p.steps[idx]}, nil
}

type sliceStream struct {
	chunks []chat.Chunk
	pos    int
}

func (s *sliceStream) Next(context.Context) (chat.Chunk, error) {
	if s.pos >= len(s.chunks) {
		return chat.Chunk{}, io.EOF
	}
	c := s.chunks[s.pos]
	s.pos++
	return c, nil
}

func (s *sliceStream) Close() error { return nil }

type countingBox struct {
	decls []connectors.Declaration
	tool  *countingTool
}

func (b countingBox) Declarations(context.Context) []connectors.Declaration { return b.decls }
func (b countingBox) Tool(context.Context, string) (connectors.Tool, bool)  { return b.tool, true }

type countingJudge struct {
	Judge
	executed int
}

func (j *countingJudge) Assess(_ context.Context, req judgement.Request) (judgement.Decision, error) {
	return judgement.Decision{Key: req.Key, Level: judgement.ActQuietly}, nil
}

func (j *countingJudge) Execute(context.Context, judgement.Decision, jsontext.Value, string) (string, error) {
	j.executed++
	return "ran", nil
}

// TestChatTurnTokenBudgets guards the per-turn and daily token budgets:
// MaxTokens is wired into model requests, length truncation ends with a clear
// message, multi-step turns stop once their budget is spent, and an exhausted
// daily token budget fails closed before reaching the provider.
func TestChatTurnTokenBudgets(t *testing.T) {
	fixedNow := time.Date(2026, 12, 27, 10, 15, 0, 0, time.UTC)
	lookupDecl := connectors.Declaration{
		Connector: "pager", Privileged: noPrivilegedEffects, Kind: connectors.KindLookup, Name: "who",
		Schema: jsontext.Value(`{"type":"object"}`),
	}
	tests := []struct {
		name           string
		modelMaxOutput int
		limits         governance.ChatLimits
		preDailyTokens int64
		steps          [][]chat.Chunk
		wantMaxTokens  int
		wantCalls      int
		wantErrPart    string
	}{
		{
			name:           "clamps MaxTokens to model max output when smaller than turn budget",
			modelMaxOutput: 2048,
			limits:         governance.ChatLimits{TurnTokens: 5000, PersonTurnsPerHour: 10, OrgTurnsPerHour: 10, PersonToolCallsPerHour: 10, OrgToolCallsPerHour: 10, PersonTokensPerDay: 50000, OrgTokensPerDay: 50000, EffectsPerTurn: 5},
			steps:          [][]chat.Chunk{{{Delta: "ok", FinishReason: "stop", Usage: &chat.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, Done: true}}},
			wantMaxTokens:  2048,
			wantCalls:      1,
		},
		{
			name:           "clamps MaxTokens to turn budget when model max output is unset",
			modelMaxOutput: 0,
			limits:         governance.ChatLimits{TurnTokens: 1500, PersonTurnsPerHour: 10, OrgTurnsPerHour: 10, PersonToolCallsPerHour: 10, OrgToolCallsPerHour: 10, PersonTokensPerDay: 50000, OrgTokensPerDay: 50000, EffectsPerTurn: 5},
			steps:          [][]chat.Chunk{{{Delta: "ok", FinishReason: "stop", Usage: &chat.Usage{PromptTokens: 10, CompletionTokens: 5, TotalTokens: 15}, Done: true}}},
			wantMaxTokens:  1500,
			wantCalls:      1,
		},
		{
			name:           "length finish reason ends the turn with a clear token budget message",
			modelMaxOutput: 1024,
			limits:         governance.ChatLimits{TurnTokens: 1024, PersonTurnsPerHour: 10, OrgTurnsPerHour: 10, PersonToolCallsPerHour: 10, OrgToolCallsPerHour: 10, PersonTokensPerDay: 50000, OrgTokensPerDay: 50000, EffectsPerTurn: 5},
			steps:          [][]chat.Chunk{{{Delta: "partial", FinishReason: "length", Usage: &chat.Usage{PromptTokens: 100, CompletionTokens: 1024, TotalTokens: 1124}, Done: true}}},
			wantMaxTokens:  1024,
			wantCalls:      1,
			wantErrPart:    "token budget",
		},
		{
			name:           "multi-step turn stops before a second model request when turn budget is spent",
			modelMaxOutput: 4096,
			limits:         governance.ChatLimits{TurnTokens: 500, PersonTurnsPerHour: 10, OrgTurnsPerHour: 10, PersonToolCallsPerHour: 10, OrgToolCallsPerHour: 10, PersonTokensPerDay: 50000, OrgTokensPerDay: 50000, EffectsPerTurn: 5},
			steps: [][]chat.Chunk{
				{
					{ToolCallDeltas: []chat.ToolCallDelta{{Index: 0, ID: "c1", Name: "pager_who", ArgsDelta: `{}`}}, FinishReason: "tool_calls", Usage: &chat.Usage{PromptTokens: 300, CompletionTokens: 250, TotalTokens: 550}, Done: true},
				},
				{
					{Delta: "should never run", FinishReason: "stop", Done: true},
				},
			},
			wantMaxTokens: 500,
			wantCalls:     1,
			wantErrPart:   "token budget",
		},
		{
			name:           "exhausted daily token budget blocks model call before starting",
			modelMaxOutput: 1024,
			limits:         governance.ChatLimits{TurnTokens: 1024, PersonTurnsPerHour: 10, OrgTurnsPerHour: 10, PersonToolCallsPerHour: 10, OrgToolCallsPerHour: 10, PersonTokensPerDay: 1000, OrgTokensPerDay: 5000, EffectsPerTurn: 5},
			preDailyTokens: 1000,
			steps:          [][]chat.Chunk{{{Delta: "nope", FinishReason: "stop", Done: true}}},
			wantCalls:      0,
			wantErrPart:    "daily chat token limit",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session := uuid.New()
			fs := &fakeStore{
				sessions: map[uuid.UUID]store.Session{session: {ID: session, Owner: alice}},
				turns:    map[uuid.UUID]store.Turn{},
				events:   map[uuid.UUID][]store.Event{},
			}
			if tc.preDailyTokens > 0 {
				day := fixedNow.UTC().Truncate(24 * time.Hour)
				_ = fs.AddUsage(t.Context(), "default", alice, store.MetricTokens, day, tc.preDailyTokens)
			}
			prov := &scriptedProvider{steps: tc.steps}
			m := &Module{
				orgID: "default", store: fs, log: slog.New(slog.DiscardHandler), hub: hub.New(),
				clock: func() time.Time { return fixedNow },
			}
			m.Use(Deps{
				People:   fakePeople{alice: person(alice, governance.RoleAdmin)},
				Access:   governance.NewEngine(governance.ShippedOrgPolicies(governance.DefaultOrgID)),
				Settings: limitSettings{model: governance.Model{Model: "test-model", MaxOutputTokens: tc.modelMaxOutput}, provider: prov, limits: tc.limits},
				Toolbox:  countingBox{decls: []connectors.Declaration{lookupDecl}, tool: &countingTool{}},
				Memory:   fakeMemory{},
			})
			turn := store.Turn{ID: uuid.New(), SessionID: session, Owner: alice, Text: "hi"}
			_, _, err := m.generate(t.Context(), turn)
			if tc.wantErrPart == "" {
				if err != nil {
					t.Fatalf("generate() error = %v, want nil", err)
				}
			} else if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.wantErrPart) {
				t.Fatalf("generate() error = %v, want substring %q", err, tc.wantErrPart)
			}
			if len(prov.requests) != tc.wantCalls {
				t.Fatalf("provider calls = %d, want %d", len(prov.requests), tc.wantCalls)
			}
			if tc.wantCalls > 0 && prov.requests[0].MaxTokens != tc.wantMaxTokens {
				t.Fatalf("request MaxTokens = %d, want %d", prov.requests[0].MaxTokens, tc.wantMaxTokens)
			}
		})
	}
}

// TestChatLoopDetectionRefusesConsecutiveIdenticalCalls guards the loop
// breaker: more than two consecutive canonically identical tool calls within a
// turn are refused before reaching the tool, while different inputs reset the
// streak.
func TestChatLoopDetectionRefusesConsecutiveIdenticalCalls(t *testing.T) {
	decl := connectors.Declaration{
		Connector: "pager", Privileged: noPrivilegedEffects, Kind: connectors.KindLookup, Name: "who",
		Schema: jsontext.Value(`{"type":"object"}`),
	}
	type step struct {
		tool    string
		input   string
		wantErr bool
	}
	tests := []struct {
		name        string
		steps       []step
		wantLookups int
	}{
		{
			name: "refuses third consecutive identical canonical connector call",
			steps: []step{
				{tool: "pager_who", input: `{"a":1,"b":2}`, wantErr: false},
				{tool: "pager_who", input: `{ "b": 2, "a": 1 }`, wantErr: false},
				{tool: "pager_who", input: `{"a":1,"b":2}`, wantErr: true},
				{tool: "pager_who", input: `{"b":2,"a":1}`, wantErr: true},
			},
			wantLookups: 2,
		},
		{
			name: "different input resets consecutive identical streak",
			steps: []step{
				{tool: "pager_who", input: `{"a":1}`, wantErr: false},
				{tool: "pager_who", input: `{"a":1}`, wantErr: false},
				{tool: "pager_who", input: `{"a":2}`, wantErr: false},
				{tool: "pager_who", input: `{"a":1}`, wantErr: false},
				{tool: "pager_who", input: `{"a":1}`, wantErr: false},
				{tool: "pager_who", input: `{"a":1}`, wantErr: true},
			},
			wantLookups: 5,
		},
		{
			name: "refuses third consecutive identical builtin call",
			steps: []step{
				{tool: "dashboard_navigate", input: `{"path":"/runs"}`, wantErr: false},
				{tool: "dashboard_navigate", input: `{ "path": "/runs" }`, wantErr: false},
				{tool: "dashboard_navigate", input: `{"path":"/runs"}`, wantErr: true},
			},
			wantLookups: 0,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			session := uuid.New()
			fs := &fakeStore{
				sessions: map[uuid.UUID]store.Session{session: {ID: session, Owner: alice}},
				turns:    map[uuid.UUID]store.Turn{},
				events:   map[uuid.UUID][]store.Event{},
			}
			ct := &countingTool{}
			d := Deps{
				People:  fakePeople{alice: person(alice, governance.RoleAdmin)},
				Access:  governance.NewEngine(governance.ShippedOrgPolicies(governance.DefaultOrgID)),
				Toolbox: countingBox{decls: []connectors.Declaration{decl}, tool: ct},
				Memory:  fakeMemory{},
			}
			m := &Module{orgID: "default", store: fs, log: slog.New(slog.DiscardHandler), hub: hub.New()}
			ctx, err := m.actingAs(t.Context(), d, alice)
			if err != nil {
				t.Fatal(err)
			}
			tools := m.tools(ctx, d, store.Turn{ID: uuid.New(), SessionID: session, Owner: alice})
			for i, st := range tc.steps {
				tool, ok := tools[st.tool]
				if !ok {
					t.Fatalf("step %d: missing tool %q", i, st.tool)
				}
				_, err := tool.Execute(ctx, st.input)
				if (err != nil) != st.wantErr {
					t.Fatalf("step %d (%s %s): err = %v, wantErr = %v", i, st.tool, st.input, err, st.wantErr)
				}
			}
			if ct.lookups != tc.wantLookups {
				t.Fatalf("connector lookups = %d, want %d", ct.lookups, tc.wantLookups)
			}
		})
	}
}

// TestChatRateLimitsEnforcedAndFailClosed guards durable per-person and per-org
// turn and tool-call rate limits, and ensures any unavailable usage store or
// settings source fails closed without queueing turns or running tools.
func TestChatRateLimitsEnforcedAndFailClosed(t *testing.T) {
	fixedNow := time.Date(2026, 12, 27, 10, 15, 0, 0, time.UTC)

	t.Run("sendTurn rate limits and fail-closed", func(t *testing.T) {
		tests := []struct {
			name           string
			limits         governance.ChatLimits
			limitsErr      error
			storeErr       error
			preDailyTokens int64
			senders        []string
			wantStatuses   []int
			wantQueued     int
		}{
			{
				name:         "per-person hourly turn limit returns 429 and does not queue",
				limits:       governance.ChatLimits{TurnTokens: 1000, PersonTurnsPerHour: 2, OrgTurnsPerHour: 5, PersonToolCallsPerHour: 10, OrgToolCallsPerHour: 10, PersonTokensPerDay: 50000, OrgTokensPerDay: 50000, EffectsPerTurn: 5},
				senders:      []string{alice, alice, alice},
				wantStatuses: []int{http.StatusAccepted, http.StatusAccepted, http.StatusTooManyRequests},
				wantQueued:   2,
			},
			{
				name:         "per-org hourly turn limit blocks second user with 429",
				limits:       governance.ChatLimits{TurnTokens: 1000, PersonTurnsPerHour: 2, OrgTurnsPerHour: 2, PersonToolCallsPerHour: 10, OrgToolCallsPerHour: 10, PersonTokensPerDay: 50000, OrgTokensPerDay: 50000, EffectsPerTurn: 5},
				senders:      []string{alice, bob, bob},
				wantStatuses: []int{http.StatusAccepted, http.StatusAccepted, http.StatusTooManyRequests},
				wantQueued:   2,
			},
			{
				name:           "exhausted daily token cap blocks sendTurn with 429",
				limits:         governance.ChatLimits{TurnTokens: 1000, PersonTurnsPerHour: 10, OrgTurnsPerHour: 10, PersonToolCallsPerHour: 10, OrgToolCallsPerHour: 10, PersonTokensPerDay: 500, OrgTokensPerDay: 5000, EffectsPerTurn: 5},
				preDailyTokens: 500,
				senders:        []string{alice},
				wantStatuses:   []int{http.StatusTooManyRequests},
				wantQueued:     0,
			},
			{
				name:         "unavailable counting store fails closed with 503 and queues nothing",
				limits:       governance.DefaultChatLimits(),
				storeErr:     errors.New("postgres down"),
				senders:      []string{alice},
				wantStatuses: []int{http.StatusServiceUnavailable},
				wantQueued:   0,
			},
			{
				name:         "unavailable limits settings fail closed with 503 and queue nothing",
				limitsErr:    errors.New("settings unreadable"),
				senders:      []string{alice},
				wantStatuses: []int{http.StatusServiceUnavailable},
				wantQueued:   0,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				aliceSession, bobSession := uuid.New(), uuid.New()
				fs := &fakeStore{
					sessions: map[uuid.UUID]store.Session{
						aliceSession: {ID: aliceSession, Owner: alice},
						bobSession:   {ID: bobSession, Owner: bob},
					},
					turns:  map[uuid.UUID]store.Turn{},
					events: map[uuid.UUID][]store.Event{},
				}
				if tc.preDailyTokens > 0 {
					_ = fs.AddUsage(t.Context(), "default", alice, store.MetricTokens, fixedNow.UTC().Truncate(24*time.Hour), tc.preDailyTokens)
				}
				fs.usageErr = tc.storeErr
				m := &Module{
					orgID: "default", store: fs, log: slog.New(slog.DiscardHandler), hub: hub.New(),
					wake: make(chan struct{}, 1), running: map[uuid.UUID]context.CancelFunc{},
					clock: func() time.Time { return fixedNow },
				}
				m.Use(Deps{Settings: limitSettings{limits: tc.limits, limitsErr: tc.limitsErr}})
				mux := http.NewServeMux()
				m.Register(httpapi.New(mux, "test", headerAuth{}, allowAll{}, nil))
				srv := httptest.NewServer(mux)
				t.Cleanup(srv.Close)

				for i, who := range tc.senders {
					sess := aliceSession
					if who == bob {
						sess = bobSession
					}
					code, body := call(t, srv, who, http.MethodPost, "/api/chat/sessions/"+sess.String()+"/turns", `{"text":"hello"}`)
					if code != tc.wantStatuses[i] {
						t.Fatalf("send %d as %s: status = %d (%s), want %d", i, who, code, body, tc.wantStatuses[i])
					}
				}
				if len(fs.turns) != tc.wantQueued {
					t.Fatalf("queued turns = %d, want %d", len(fs.turns), tc.wantQueued)
				}
			})
		}
	})

	t.Run("tool execution rate limits and fail-closed", func(t *testing.T) {
		decl := connectors.Declaration{
			Connector: "pager", Privileged: noPrivilegedEffects, Kind: connectors.KindLookup, Name: "who",
			Schema: jsontext.Value(`{"type":"object"}`),
		}
		tests := []struct {
			name        string
			limits      governance.ChatLimits
			storeErr    error
			callers     []string
			wantErrAt   int
			wantLookups int
		}{
			{
				name:        "per-person hourly tool-call limit blocks excess calls",
				limits:      governance.ChatLimits{TurnTokens: 1000, PersonTurnsPerHour: 10, OrgTurnsPerHour: 10, PersonToolCallsPerHour: 2, OrgToolCallsPerHour: 5, PersonTokensPerDay: 50000, OrgTokensPerDay: 50000, EffectsPerTurn: 5},
				callers:     []string{alice, alice, alice},
				wantErrAt:   2,
				wantLookups: 2,
			},
			{
				name:        "per-org hourly tool-call limit blocks across users",
				limits:      governance.ChatLimits{TurnTokens: 1000, PersonTurnsPerHour: 10, OrgTurnsPerHour: 10, PersonToolCallsPerHour: 2, OrgToolCallsPerHour: 2, PersonTokensPerDay: 50000, OrgTokensPerDay: 50000, EffectsPerTurn: 5},
				callers:     []string{alice, bob, bob},
				wantErrAt:   2,
				wantLookups: 2,
			},
			{
				name:        "unavailable counting store refuses tool before connector runs",
				limits:      governance.DefaultChatLimits(),
				storeErr:    errors.New("postgres down"),
				callers:     []string{alice},
				wantErrAt:   0,
				wantLookups: 0,
			},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				fs := &fakeStore{
					sessions: map[uuid.UUID]store.Session{},
					turns:    map[uuid.UUID]store.Turn{},
					events:   map[uuid.UUID][]store.Event{},
					usageErr: tc.storeErr,
				}
				ct := &countingTool{}
				d := Deps{
					People:   fakePeople{alice: person(alice, governance.RoleAdmin), bob: person(bob, governance.RoleAdmin)},
					Access:   governance.NewEngine(governance.ShippedOrgPolicies(governance.DefaultOrgID)),
					Settings: limitSettings{limits: tc.limits},
					Toolbox:  countingBox{decls: []connectors.Declaration{decl}, tool: ct},
				}
				m := &Module{
					orgID: "default", store: fs, log: slog.New(slog.DiscardHandler), hub: hub.New(),
					clock: func() time.Time { return fixedNow },
				}
				for i, who := range tc.callers {
					ctx, err := m.actingAs(t.Context(), d, who)
					if err != nil {
						t.Fatal(err)
					}
					_, err = m.call(ctx, d, store.Turn{ID: uuid.New(), SessionID: uuid.New(), Owner: who}, decl, jsontext.Value(`{"n":`+string(rune('0'+i))+`}`))
					if i == tc.wantErrAt {
						if err == nil {
							t.Fatalf("call %d as %s succeeded, want refusal", i, who)
						}
					} else if err != nil {
						t.Fatalf("call %d as %s failed unexpectedly: %v", i, who, err)
					}
				}
				if ct.lookups != tc.wantLookups {
					t.Fatalf("connector lookups = %d, want %d", ct.lookups, tc.wantLookups)
				}
			})
		}
	})
}

// TestChatEffectBoundsAndCancelledCircuitBreaker guards cumulative mutating
// effect bounds per turn and ensures cancelled turns stay stopped without
// running further model requests or tools.
func TestChatEffectBoundsAndCancelledCircuitBreaker(t *testing.T) {
	t.Run("cumulative mutating effect bound per turn", func(t *testing.T) {
		actionDecl := connectors.Declaration{
			Connector: "pager", Privileged: noPrivilegedEffects, Kind: connectors.KindAction, Name: "page",
			Schema: jsontext.Value(`{"type":"object"}`),
		}
		lookupDecl := connectors.Declaration{
			Connector: "pager", Privileged: noPrivilegedEffects, Kind: connectors.KindLookup, Name: "who",
			Schema: jsontext.Value(`{"type":"object"}`),
		}
		session := uuid.New()
		fs := &fakeStore{
			sessions: map[uuid.UUID]store.Session{session: {ID: session, Owner: alice}},
			turns:    map[uuid.UUID]store.Turn{},
			events:   map[uuid.UUID][]store.Event{},
		}
		ct := &countingTool{}
		judge := &countingJudge{}
		limits := governance.DefaultChatLimits()
		limits.EffectsPerTurn = 2
		d := Deps{
			People:   fakePeople{alice: person(alice, governance.RoleAdmin)},
			Access:   governance.NewEngine(governance.ShippedOrgPolicies(governance.DefaultOrgID)),
			Settings: limitSettings{limits: limits},
			Toolbox:  countingBox{decls: []connectors.Declaration{actionDecl, lookupDecl}, tool: ct},
			Judge:    judge,
			Memory:   fakeMemory{},
		}
		m := &Module{orgID: "default", store: fs, log: slog.New(slog.DiscardHandler), hub: hub.New()}
		ctx, err := m.actingAs(t.Context(), d, alice)
		if err != nil {
			t.Fatal(err)
		}
		tools := m.tools(ctx, d, store.Turn{ID: uuid.New(), SessionID: session, Owner: alice})

		// First two distinct mutating calls run; the third is refused before Judge.Execute.
		if _, err := tools["pager_page"].Execute(ctx, `{"id":1}`); err != nil {
			t.Fatalf("first action = %v, want nil", err)
		}
		if _, err := tools["pager_page"].Execute(ctx, `{"id":2}`); err != nil {
			t.Fatalf("second action = %v, want nil", err)
		}
		if _, err := tools["pager_page"].Execute(ctx, `{"id":3}`); err == nil {
			t.Fatal("third mutating action succeeded past the per-turn effect bound")
		}
		if _, err := tools["memory_save"].Execute(ctx, `{"text":"another write"}`); err == nil {
			t.Fatal("mutating memory write succeeded past the per-turn effect bound")
		}
		if judge.executed != 2 {
			t.Fatalf("judge executed %d times, want 2", judge.executed)
		}
		// Read-only lookups still work even after the mutating effect bound is reached.
		if _, err := tools["pager_who"].Execute(ctx, `{"id":1}`); err != nil {
			t.Fatalf("read-only lookup after effect bound = %v, want nil", err)
		}
		if ct.lookups != 1 {
			t.Fatalf("lookup count = %d, want 1", ct.lookups)
		}
	})

	t.Run("cancelled turn stays stopped and executes nothing", func(t *testing.T) {
		session := uuid.New()
		turnID := uuid.New()
		fs := &fakeStore{
			sessions: map[uuid.UUID]store.Session{session: {ID: session, Owner: alice}},
			turns: map[uuid.UUID]store.Turn{
				turnID: {ID: turnID, SessionID: session, Owner: alice, State: stateRunning, Cancel: true},
			},
			events: map[uuid.UUID][]store.Event{},
		}
		prov := &scriptedProvider{steps: [][]chat.Chunk{{{Delta: "should not run", FinishReason: "stop", Done: true}}}}
		ct := &countingTool{}
		lookupDecl := connectors.Declaration{
			Connector: "pager", Privileged: noPrivilegedEffects, Kind: connectors.KindLookup, Name: "who",
			Schema: jsontext.Value(`{"type":"object"}`),
		}
		d := Deps{
			People:   fakePeople{alice: person(alice, governance.RoleAdmin)},
			Access:   governance.NewEngine(governance.ShippedOrgPolicies(governance.DefaultOrgID)),
			Settings: limitSettings{model: governance.Model{Model: "test-model"}, provider: prov, limits: governance.DefaultChatLimits()},
			Toolbox:  countingBox{decls: []connectors.Declaration{lookupDecl}, tool: ct},
			Memory:   fakeMemory{},
		}
		m := &Module{
			orgID: "default", store: fs, log: slog.New(slog.DiscardHandler), hub: hub.New(),
			running: map[uuid.UUID]context.CancelFunc{},
		}
		m.Use(d)
		// Even when cancel was recorded by another instance so parent ctx is still
		// live, answer must stop before calling the model.
		m.answer(t.Context(), fs.turns[turnID])
		if got := fs.turns[turnID].State; got != stateCancelled {
			t.Fatalf("cancelled turn state = %q, want %q", got, stateCancelled)
		}
		if len(prov.requests) != 0 {
			t.Fatalf("cancelled turn sent %d model requests, want 0", len(prov.requests))
		}
		// A tool call with a cancelled context refuses before reaching the connector.
		cancelledCtx, cancel := context.WithCancel(t.Context())
		actingCtx, err := m.actingAs(cancelledCtx, d, alice)
		if err != nil {
			t.Fatal(err)
		}
		cancel()
		if _, err := m.call(actingCtx, d, fs.turns[turnID], lookupDecl, jsontext.Value(`{}`)); err == nil {
			t.Fatal("tool call succeeded on a cancelled context")
		}
		if ct.lookups != 0 {
			t.Fatalf("cancelled tool ran %d times, want 0", ct.lookups)
		}
	})
}
