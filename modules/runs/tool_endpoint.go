package runs

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/samcharles93/ai-sdk/agentloop"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/toolendpoint"
)

// ToolFinding records a sandbox attempt to call a tool outside its judged
// policy.
type ToolFinding = toolendpoint.Finding

// ToolCallRecord summarizes one tool call served through a sandbox's MCP tool
// endpoint.
type ToolCallRecord = toolendpoint.CallRecord

// ToolEndpoints serves per-run, token-authenticated MCP endpoints for
// sandboxed steps. Mount it as an http.Handler and call Bind for each sandbox
// step.
type ToolEndpoints struct {
	registry *toolendpoint.Registry
}

// NewToolEndpoints constructs a per-run MCP tool endpoint host.
func NewToolEndpoints(log *slog.Logger, auditRec audit.Recorder) *ToolEndpoints {
	return &ToolEndpoints{
		registry: toolendpoint.NewRegistry(log, auditRec, MarkToolResult),
	}
}

// ServeHTTP authenticates the sandbox's bearer credential and dispatches the
// MCP request to that sandbox's isolated server.
func (t *ToolEndpoints) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	t.registry.ServeHTTP(w, r)
}

// Close revokes every active sandbox tool endpoint.
func (t *ToolEndpoints) Close() {
	t.registry.Close()
}

// ToolEndpointRequest describes the judged policy and run bindings for one
// sandbox step's MCP tool endpoint.
type ToolEndpointRequest struct {
	// Context is the executing run's context. Tool calls are recorded as
	// durable, lease-fenced steps on this run.
	Context *Context
	// Step is the workflow step name owning this sandbox, used to key the
	// step journal and idempotency keys.
	Step string
	// Declarations are the run's pinned connector and MCP declarations.
	Declarations []connectors.Declaration
	// Toolbox resolves declared connectors for execution.
	Toolbox Toolbox
	// Judge assesses and executes actions called through the endpoint.
	Judge Judge
	// Memory optionally serves memory_past_incidents when permitted by
	// AllowedTools.
	Memory Memory
	// AllowedTools is the exact list of tool names permitted by the sandbox's
	// judged policy. An empty slice permits no tools.
	AllowedTools []string
	// ReadOnly restricts the endpoint to read-only tools and refuses mutating
	// tools in AllowedTools.
	ReadOnly bool
	// Lifetime optionally bounds how long the issued credential stays valid.
	Lifetime time.Duration
	// Group, when set, records this binding's calls in the journal it shares
	// with the other bindings of a fanned-out step, instead of one of its own.
	Group *EndpointGroup
	// Local are built-in lookups the endpoint serves in addition to
	// AllowedTools. They are not part of the judged tool set and must not
	// change anything outside the step.
	Local []LocalTool
}

// LocalTool is a lookup the run answers itself, such as handing the sandbox its
// input or taking the result it returns.
type LocalTool struct {
	Name        string
	Description string
	Schema      jsontext.Value
	Run         func(ctx context.Context, input jsontext.Value) (string, error)
}

// EndpointGroup is the journal that the bindings of one fanned-out step share.
// Concurrent bindings can't each claim the run's next positions, so they take
// them from one adapter that numbers every call.
type EndpointGroup struct {
	adapter *runAdapter
}

// NewEndpointGroup opens the shared journal for step.
func NewEndpointGroup(ctx context.Context, rc *Context, step string) (*EndpointGroup, error) {
	adapter, err := newRunAdapter(ctx, rc, step)
	if err != nil {
		return nil, err
	}
	return &EndpointGroup{adapter: adapter}, nil
}

// ToolEndpointBinding is one sandbox step's live MCP endpoint and credential.
// Calling Close or Revoke (or cancelling the bind context) immediately revokes
// the credential and tears down active MCP sessions.
type ToolEndpointBinding struct {
	inner *toolendpoint.Binding
}

// ID returns the unique identifier of this endpoint binding.
func (b *ToolEndpointBinding) ID() string { return b.inner.ID() }

// Token returns the per-sandbox bearer credential for gateway placeholder
// injection.
func (b *ToolEndpointBinding) Token() string { return b.inner.Token() }

// ExpiresAt returns when this binding's credential expires, or zero when it
// expires only on Close, Revoke, or context cancellation.
func (b *ToolEndpointBinding) ExpiresAt() time.Time { return b.inner.ExpiresAt() }

// Handler returns an http.Handler serving only this binding with bearer
// authentication and expiry checks.
func (b *ToolEndpointBinding) Handler() http.Handler { return b.inner.Handler() }

// Findings returns any out-of-policy tool call findings recorded during this
// binding.
func (b *ToolEndpointBinding) Findings() []ToolFinding { return b.inner.Findings() }

// Calls returns a summary of all tool calls handled through this binding.
func (b *ToolEndpointBinding) Calls() []ToolCallRecord { return b.inner.Calls() }

// OutcomeUnknown reports whether any mutating action through this binding ended
// with an unconfirmed outcome (R15).
func (b *ToolEndpointBinding) OutcomeUnknown() bool { return b.inner.OutcomeUnknown() }

// Revoke immediately invalidates the binding's credential and closes active
// sessions.
func (b *ToolEndpointBinding) Revoke() { b.inner.Revoke() }

// Close revokes the binding and implements io.Closer.
func (b *ToolEndpointBinding) Close() error { return b.inner.Close() }

// Bind creates an isolated MCP tool endpoint scoped to one sandbox step and
// offering exactly the judged tool set in req.AllowedTools.
func (t *ToolEndpoints) Bind(ctx context.Context, req ToolEndpointRequest) (*ToolEndpointBinding, error) {
	if req.Context == nil {
		return nil, errors.New("tool endpoint requires a run context")
	}
	tools, err := resolveEndpointTools(req)
	if err != nil {
		return nil, err
	}
	adapter, err := endpointAdapter(ctx, req)
	if err != nil {
		return nil, err
	}
	inner, err := t.registry.Bind(ctx, toolendpoint.Config{
		Run:      adapter,
		Step:     req.Step,
		Toolbox:  req.Toolbox,
		Judge:    req.Judge,
		Tools:    tools,
		ReadOnly: req.ReadOnly,
		Lifetime: req.Lifetime,
	})
	if err != nil {
		return nil, err
	}
	return &ToolEndpointBinding{inner: inner}, nil
}

func endpointAdapter(ctx context.Context, req ToolEndpointRequest) (*runAdapter, error) {
	if req.Group != nil {
		return req.Group.adapter, nil
	}
	return newRunAdapter(ctx, req.Context, req.Step)
}

func resolveEndpointTools(req ToolEndpointRequest) ([]toolendpoint.ToolSpec, error) {
	index, ambiguous := indexDeclarations(req.Declarations)
	seen := make(map[string]bool, len(req.AllowedTools))
	specs := make([]toolendpoint.ToolSpec, 0, len(req.AllowedTools))
	for _, allowed := range req.AllowedTools {
		spec, ok, err := lookupAllowedTool(allowed, index, ambiguous, req)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, fmt.Errorf("tool %q is not declared", allowed)
		}
		if seen[spec.ToolName] {
			continue
		}
		if req.ReadOnly && !spec.ReadOnly {
			return nil, fmt.Errorf("tool %q is not read-only", allowed)
		}
		seen[spec.ToolName] = true
		specs = append(specs, spec)
	}
	for _, l := range req.Local {
		if seen[l.Name] {
			return nil, fmt.Errorf("tool %q is already offered", l.Name)
		}
		seen[l.Name] = true
		specs = append(specs, toolendpoint.ToolSpec{
			ToolName: l.Name, Connector: "archie", Name: l.Name, Kind: connectors.KindLookup,
			Description: l.Description, Schema: l.Schema, ReadOnly: true, TrustLevel: connectors.TrustUntrusted,
			LocalLookup: func(ctx context.Context, input jsontext.Value) (string, bool, error) {
				out, err := l.Run(ctx, input)
				return out, err == nil, err
			},
		})
	}
	slices.SortFunc(specs, func(a, b toolendpoint.ToolSpec) int {
		return cmp.Compare(a.ToolName, b.ToolName)
	})
	return specs, nil
}

func indexDeclarations(decls []connectors.Declaration) (map[string]toolendpoint.ToolSpec, map[string]bool) {
	index := make(map[string]toolendpoint.ToolSpec, len(decls)*3)
	byName := make(map[string]connectors.Declaration, len(decls))
	ambiguous := make(map[string]bool)
	for _, d := range decls {
		name := toolName(d.Connector, d.Name)
		if _, taken := byName[name]; taken {
			ambiguous[name] = true
			ambiguous[d.Connector+"."+d.Name] = true
			ambiguous[d.Connector+":"+d.Name] = true
			delete(byName, name)
			continue
		}
		byName[name] = d
	}
	for name, d := range byName {
		if ambiguous[name] {
			continue
		}
		spec := toolendpoint.ToolSpec{
			ToolName:    name,
			Connector:   d.Connector,
			Name:        d.Name,
			Ref:         d.Ref(),
			Kind:        d.Kind,
			Description: d.Description,
			Schema:      d.Schema,
			ReadOnly:    d.ReadOnly,
			TrustLevel:  d.TrustLevel,
		}
		index[name] = spec
		index[d.Connector+"."+d.Name] = spec
		index[d.Connector+":"+d.Name] = spec
	}
	return index, ambiguous
}

func lookupAllowedTool(
	allowed string,
	index map[string]toolendpoint.ToolSpec,
	ambiguous map[string]bool,
	req ToolEndpointRequest,
) (toolendpoint.ToolSpec, bool, error) {
	if ambiguous[allowed] {
		return toolendpoint.ToolSpec{}, false, fmt.Errorf("tool %q is ambiguous across connectors", allowed)
	}
	if spec, ok := index[allowed]; ok {
		return spec, true, nil
	}
	if allowed == "memory_past_incidents" && req.Memory != nil {
		memTool := pastIncidentsTool(req.Memory, req.Context.RunID())
		return toolendpoint.ToolSpec{
			ToolName:    memTool.Name,
			Connector:   "memory",
			Name:        memTool.Name,
			Kind:        connectors.KindLookup,
			Description: memTool.Description,
			Schema:      memTool.Parameters,
			ReadOnly:    true,
			TrustLevel:  connectors.TrustUntrusted,
			LocalLookup: func(ctx context.Context, input jsontext.Value) (string, bool, error) {
				out, err := memTool.Execute(ctx, string(input))
				return out, err == nil, err
			},
		}, true, nil
	}
	return toolendpoint.ToolSpec{}, false, nil
}

// runAdapter synchronizes access to *Context and its Journal across concurrent
// MCP HTTP requests while preserving lease-fenced step recording and
// idempotency keys.
type runAdapter struct {
	mu      sync.Mutex
	rc      *Context
	step    string
	journal *Journal[agentloop.Entry]
	nextPos int64
}

func newRunAdapter(ctx context.Context, rc *Context, step string) (*runAdapter, error) {
	j := rc.Journal[agentloop.Entry]("agent:" + step)
	var pos int64
	for {
		e, err := j.Lookup(ctx, pos)
		if err != nil {
			return nil, err
		}
		if e == nil {
			break
		}
		pos++
	}
	return &runAdapter{
		rc:      rc,
		step:    step,
		journal: j,
		nextPos: pos,
	}, nil
}

func (a *runAdapter) RunID() uuid.UUID { return a.rc.RunID() }

func (a *runAdapter) Dry() bool { return a.rc.Dry() }

func (a *runAdapter) runContext(fallback context.Context) context.Context { //nolint:contextcheck // durable run checks and writes belong to the run's lease context, not the HTTP request context
	if rc := a.rc.Context(); rc != nil {
		return rc
	}
	return fallback
}

func (a *runAdapter) NextKey(ctx context.Context) (int64, string, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return 0, "", err
	}
	runCtx := a.runContext(ctx)
	if err := runCtx.Err(); err != nil {
		return 0, "", err
	}
	if err := a.rc.checkCancel(runCtx); err != nil {
		return 0, "", err
	}
	pos := a.nextPos
	a.nextPos++
	key := a.rc.run.ID.String() + ":" + a.step + ":" + strconv.FormatInt(pos, 10)
	return pos, key, nil
}

func (a *runAdapter) Begin(ctx context.Context, key string) (bool, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rc.Begin(a.runContext(ctx), key)
}

func (a *runAdapter) AssessRequest(key, connector, action string, input jsontext.Value) judgement.Request {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rc.request(key, connector, action, input)
}

func (a *runAdapter) MayExecute(d judgement.Decision) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.rc.mayExecute(d)
}

func (a *runAdapter) RecordCall(ctx context.Context, pos int64, entry agentloop.Entry) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.journal.Record(a.runContext(ctx), pos, entry)
}
