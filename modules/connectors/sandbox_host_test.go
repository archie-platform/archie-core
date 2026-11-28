package connectors

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"log/slog"
	"strings"
	"sync"
	"testing"

	"filippo.io/age"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
	"github.com/archie-platform/archie-core/modules/governance"
)

type memCredRegistry struct {
	fakeRegistry
	mu sync.Mutex
}

func (r *memCredRegistry) PutCredential(_ context.Context, c store.Credential) (uuid.UUID, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c.ID == uuid.Nil {
		c.ID = uuid.New()
	}
	for i := range r.creds {
		if r.creds[i].Scope == c.Scope && r.creds[i].OrgID == c.OrgID && r.creds[i].PersonID == c.PersonID && r.creds[i].Name == c.Name {
			c.ID = r.creds[i].ID
			r.creds[i] = c
			return c.ID, nil
		}
	}
	r.creds = append(r.creds, c)
	return c.ID, nil
}

func (r *memCredRegistry) Credentials(context.Context) ([]store.Credential, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]store.Credential, len(r.creds))
	copy(out, r.creds)
	return out, nil
}

// TestGatewayCredentialIsolation guards the sealed store boundary: gateway
// credentials live sealed in core and can be unsealed only by the sandbox host
// wiring, never by packages, MCP servers, BearerToken callers, or API routes.
func TestGatewayCredentialIsolation(t *testing.T) {
	t.Parallel()

	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.New(id.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	reg := &memCredRegistry{}
	m := &Module{
		log:          slog.New(slog.DiscardHandler),
		sealer:       sealer,
		store:        reg,
		gatewayCreds: map[string]bool{ReservedGatewayCredential: true},
	}

	const gwToken = "plainly-fake-openshell-gateway-token" //nolint:gosec // test fixture for gateway token sealing
	if err := m.SealGatewayToken(t.Context(), ReservedGatewayCredential, gwToken); err != nil {
		t.Fatalf("SealGatewayToken: %v", err)
	}

	// Internal sandbox host lookup succeeds.
	got, ok, err := m.gatewayToken(t.Context(), ReservedGatewayCredential)
	if err != nil || !ok || got != gwToken {
		t.Fatalf("gatewayToken = (%q, %v, %v), want (%q, true, nil)", got, ok, err, gwToken)
	}

	// Raw DB row is age-sealed and contains no plaintext token.
	creds, err := reg.Credentials(t.Context())
	if err != nil || len(creds) != 1 {
		t.Fatalf("stored creds = %+v, err=%v", creds, err)
	}
	if strings.Contains(string(creds[0].Sealed), gwToken) {
		t.Fatal("stored sealed credential contains plaintext gateway token")
	}

	// Package secret slot resolution refuses the reserved gateway credential.
	slots, _ := json.Marshal(map[string]string{"api": ReservedGatewayCredential})
	if _, err := m.secrets(t.Context(), store.Installed{Scope: store.ScopeInstance, Credentials: slots}); err == nil {
		t.Fatal("package secrets() resolved gateway credential")
	}

	// MCP server credential resolution refuses the reserved gateway credential.
	if _, _, err := m.mcpCredentials(t.Context(), store.Installed{Scope: store.ScopeInstance, Credentials: slots}, true); err == nil {
		t.Fatal("mcpCredentials() resolved gateway credential")
	}

	// BearerToken* callers cannot read or list the gateway credential.
	if _, err := m.BearerToken(t.Context(), ReservedGatewayCredential); err == nil {
		t.Fatal("BearerToken() returned gateway credential")
	}
	if _, err := m.BearerTokenByID(t.Context(), creds[0].ID); err == nil {
		t.Fatal("BearerTokenByID() returned gateway credential")
	}
	if _, found, err := m.BearerCredentialName(t.Context(), creds[0].ID); err != nil || found {
		t.Fatalf("BearerCredentialName() = (%v, %v), want hidden", found, err)
	}
	if names, err := m.BearerCredentialNames(t.Context()); err != nil || len(names) != 0 {
		t.Fatalf("BearerCredentialNames() = (%v, %v), want empty", names, err)
	}

	// Credential API views never expose the plaintext token.
	ctx := governance.WithPrincipal(t.Context(), governance.Principal{IdentityID: "admin", Kind: governance.KindUser, Org: governance.DefaultOrgID})
	listReply, err := m.listCredentials(ctx, nil)
	if err != nil {
		t.Fatalf("listCredentials: %v", err)
	}
	rawList, _ := json.Marshal(listReply)
	if strings.Contains(string(rawList), gwToken) {
		t.Fatal("listCredentials leaked gateway token")
	}
}

type fakeBackendInst struct {
	id     string
	exited chan struct{}
}

func (i *fakeBackendInst) ID() string              { return i.id }
func (i *fakeBackendInst) Exited() <-chan struct{} { return i.exited }
func (i *fakeBackendInst) ExitDetail() string      { return "" }

type recordingSandboxBackend struct {
	mu       sync.Mutex
	acquired []sandbox.Spec
	released []string
	swept    int
}

func (b *recordingSandboxBackend) Acquire(_ context.Context, spec sandbox.Spec) (sandbox.Instance, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.acquired = append(b.acquired, spec)
	return &fakeBackendInst{id: "sb-1", exited: make(chan struct{})}, nil
}

func (b *recordingSandboxBackend) Release(_ context.Context, inst sandbox.Instance) (sandbox.WorkspaceResult, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.released = append(b.released, inst.ID())
	return sandbox.WorkspaceResult{}, nil
}

func (b *recordingSandboxBackend) Sweep(context.Context) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.swept++
	return nil
}

// TestSandboxToolJudgementAndLifecycle guards the core sandbox host integration:
// "sandbox" resolves via Tool/Installed, read-only tool policies classify as
// read-only actions, action-supplied images are rejected, Invoke supplies the
// host's accepted image and releases cleanly on step release.
func TestSandboxToolJudgementAndLifecycle(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)
	backend := &recordingSandboxBackend{}
	mcpSrv := &Server{
		name: "prom",
		tools: map[string]mcpTool{
			"query": {kind: KindLookup, effect: Effect{ReadOnly: true}},
		},
	}
	hostSrv := &Server{
		name: "host",
		tools: map[string]mcpTool{
			"delete_tmp": {kind: KindAction, effect: Effect{ReadOnly: false, Reversibility: Recoverable}},
		},
	}
	promID := uuid.New()
	hostID := uuid.New()
	m := &Module{
		log:  log,
		host: NewHost(log),
		servers: map[string]*Server{
			promID.String(): mcpSrv,
			hostID.String(): hostSrv,
		},
		idx: newIndex([]store.Installed{
			{ID: promID, Scope: store.ScopeInstance, Name: "prom", Contract: store.ContractMCP, Enabled: true},
			{ID: hostID, Scope: store.ScopeInstance, Name: "host", Contract: store.ContractMCP, Enabled: true},
		}, nil),
	}

	authority := sandbox.ImageAuthority{Agent: "ghcr.io/archie/agent:v1", Script: "ghcr.io/archie/script:v1"}
	if err := m.UseSandboxBackend(t.Context(), "fake", backend, authority); err != nil {
		t.Fatalf("UseSandboxBackend: %v", err)
	}

	tool, ok := m.Tool(t.Context(), SandboxToolName)
	if !ok {
		t.Fatal("Tool(sandbox) = false")
	}
	if _, ok := m.Installed(SandboxInstallationID.String()); !ok {
		t.Fatal("Installed(SandboxInstallationID) = false")
	}

	// Read-only investigation policy resolves as read-only.
	roInput := jsontext.Value(`{"kind":"agent","task":"run-1:investigate","tool_set":["prom.query"],"environment":"non-production"}`)
	roRes, err := tool.Resolve(t.Context(), SandboxStartAction, roInput)
	if err != nil {
		t.Fatalf("Resolve(read-only): %v", err)
	}
	if !roRes.Effect.ReadOnly || !roRes.Target.Disposable {
		t.Fatalf("read-only resolution = %+v, want ReadOnly and Disposable", roRes)
	}

	// Mutating tool + write egress resolves as non-read-only and irreversible.
	rwInput := jsontext.Value(`{"kind":"agent","task":"run-1:mutating","tool_set":["host.delete_tmp"],"egress":[{"host":"api.example.com"}],"environment":"production"}`)
	rwRes, err := tool.Resolve(t.Context(), SandboxStartAction, rwInput)
	if err != nil {
		t.Fatalf("Resolve(mutating): %v", err)
	}
	if rwRes.Effect.ReadOnly || rwRes.Effect.Reversibility != Irreversible || rwRes.Target.Disposable {
		t.Fatalf("mutating resolution = %+v, want non-ReadOnly, Irreversible, non-Disposable", rwRes)
	}
	if roRes.Target.Kind == rwRes.Target.Kind {
		t.Fatalf("read-only and mutating policies share action class %q", roRes.Target.Kind)
	}

	// Image in action input is refused.
	if _, err := tool.Resolve(t.Context(), SandboxStartAction, jsontext.Value(`{"task":"t1","image":"evil:latest"}`)); err == nil {
		t.Fatal("Resolve accepted action-supplied image")
	}

	// Invoke starts the sandbox with the host's accepted image and runtime endpoints.
	ctx := sandbox.WithRuntimeEndpoints(t.Context(), sandbox.RuntimeEndpoints{
		ToolEndpoint: &sandbox.ServiceEndpoint{Name: "mcp", URL: "https://archie.internal/mcp", Token: "step-tok"},
	})
	out, err := tool.Invoke(ctx, Invocation{Action: SandboxStartAction, Input: roInput, IdempotencyKey: "run-1:step-1"})
	if err != nil {
		t.Fatalf("Invoke: %v", err)
	}
	var startRes sandbox.StartResult
	if err := json.Unmarshal([]byte(out), &startRes); err != nil {
		t.Fatalf("decode StartResult: %v", err)
	}
	if startRes.SandboxID != "sb-1" || startRes.Image != authority.Agent || !startRes.ReadOnly {
		t.Fatalf("unexpected StartResult: %+v", startRes)
	}
	if len(backend.acquired) != 1 || backend.acquired[0].Image != authority.Agent {
		t.Fatalf("acquired specs = %+v", backend.acquired)
	}
	if len(m.ActiveSandboxes()) != 1 {
		t.Fatalf("ActiveSandboxes = %d, want 1", len(m.ActiveSandboxes()))
	}

	statusReply, err := m.listSandboxes(t.Context(), nil)
	if err != nil {
		t.Fatalf("listSandboxes: %v", err)
	}
	if !statusReply.Body.Configured || statusReply.Body.Backend != "fake" || len(statusReply.Body.Active) != 1 {
		t.Fatalf("unexpected listSandboxes reply: %+v", statusReply.Body)
	}

	if _, err := m.ReleaseStepSandbox(t.Context(), "run-1:step-1"); err != nil {
		t.Fatalf("ReleaseStepSandbox: %v", err)
	}
	if len(m.ActiveSandboxes()) != 0 {
		t.Fatalf("ActiveSandboxes after release = %d, want 0", len(m.ActiveSandboxes()))
	}
	if err := m.SweepSandboxes(t.Context()); err != nil || backend.swept != 1 {
		t.Fatalf("SweepSandboxes err=%v swept=%d", err, backend.swept)
	}
}

// TestToolIsReadOnlyMatching guards read-only classification across qualified,
// underscore-normalized (#117), built-in memory_past_incidents, and ambiguous
// unqualified tool names.
func TestToolIsReadOnlyMatching(t *testing.T) {
	t.Parallel()

	log := slog.New(slog.DiscardHandler)
	promID := uuid.New()
	promEUID := uuid.New()
	hostID := uuid.New()
	m := &Module{
		log:  log,
		host: NewHost(log),
		servers: map[string]*Server{
			promID.String(): {
				name: "prom",
				tools: map[string]mcpTool{
					"query": {kind: KindLookup, effect: Effect{ReadOnly: true}},
				},
			},
			promEUID.String(): {
				name: "prom.eu",
				tools: map[string]mcpTool{
					"metrics": {kind: KindLookup, effect: Effect{ReadOnly: true}},
				},
			},
			hostID.String(): {
				name: "host",
				tools: map[string]mcpTool{
					"query":      {kind: KindAction, effect: Effect{ReadOnly: false, Reversibility: Recoverable}},
					"delete_tmp": {kind: KindAction, effect: Effect{ReadOnly: false, Reversibility: Recoverable}},
				},
			},
		},
		idx: newIndex([]store.Installed{
			{ID: promID, Scope: store.ScopeInstance, Name: "prom", Contract: store.ContractMCP, Enabled: true},
			{ID: promEUID, Scope: store.ScopeInstance, Name: "prom.eu", Contract: store.ContractMCP, Enabled: true},
			{ID: hostID, Scope: store.ScopeInstance, Name: "host", Contract: store.ContractMCP, Enabled: true},
		}, nil),
	}

	cases := []struct {
		name string
		want bool
	}{
		{name: "prom.query", want: true},
		{name: "prom:query", want: true},
		{name: "prom_query", want: true},
		{name: "prom_eu_metrics", want: true},
		{name: "memory_past_incidents", want: true},
		{name: "query", want: false},           // ambiguous across prom (read-only) and host (mutating)
		{name: "host.delete_tmp", want: false}, // mutating action
		{name: "host_delete_tmp", want: false}, // mutating action (normalized)
		{name: "unknown_tool", want: false},
	}
	for _, tc := range cases {
		if got := m.toolIsReadOnly(t.Context(), tc.name); got != tc.want {
			t.Errorf("toolIsReadOnly(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
}
