package connectors

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	internalSandbox "github.com/archie-platform/archie-core/modules/connectors/internal/sandbox"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
	"github.com/archie-platform/archie-core/modules/governance"
)

const (
	// PlatformToolName is the reserved tool name under which core's own
	// self-inspection and proposal actions are judged and invoked.
	PlatformToolName = "archie"
	// SandboxToolName is the reserved tool name under which core's sandbox
	// host is judged and invoked.
	SandboxToolName = "sandbox"
	// SandboxStartAction is the judged action name for starting a sandbox.
	SandboxStartAction = "start"
	// ReservedGatewayCredential is the default sealed credential name for the
	// OpenShell gateway token. No package or sandbox ever sees it.
	ReservedGatewayCredential = "openshell-gateway"
)

// SandboxInstallationID is the immutable instance-scoped installation ID
// recorded on judgement decisions for starting a sandbox in core.
var SandboxInstallationID = uuid.MustParse("01960000-0000-7000-8000-000000000116")

// PlatformInstallationID is the immutable instance-scoped installation ID
// recorded on judgement decisions for core platform actions.
var PlatformInstallationID = uuid.MustParse("01960000-0000-7000-8000-000000000177")

// OpenShellConfig configures the OpenShell gateway client for core's sandbox
// host without exposing OpenShell SDK types outside the backend.
type OpenShellConfig struct {
	Address         string
	Workspace       string
	Instance        string
	TokenCredential string
	CAFile          string
	CertFile        string
	KeyFile         string
}

// SandboxConfig configures core's sandbox host.
type SandboxConfig struct {
	Authority    sandbox.ImageAuthority
	ServicesHost string
	MaxLifetime  time.Duration
	OpenShell    *OpenShellConfig
}

// SandboxStatusView is the read-only API view of core's sandbox host.
type SandboxStatusView struct {
	Configured bool                    `json:"configured"`
	Backend    string                  `json:"backend,omitzero"`
	Authority  sandbox.ImageAuthority  `json:"authority,omitzero"`
	Active     []sandbox.ActiveSandbox `json:"active"`
}

// isGatewayCredential reports whether name is reserved for the sandbox gateway
// and must never be handed to any package, MCP server, or sandbox.
func (m *Module) isGatewayCredential(name string) bool {
	if name == ReservedGatewayCredential {
		return true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.gatewayCreds[name]
}

func (m *Module) reserveGatewayCredential(name string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.gatewayCreds == nil {
		m.gatewayCreds = map[string]bool{ReservedGatewayCredential: true}
	}
	m.gatewayCreds[name] = true
}

// SealGatewayToken seals token into the connectors sealed credential store
// under name (default ReservedGatewayCredential) at instance scope and marks
// it reserved so no package or MCP server can ever resolve it.
func (m *Module) SealGatewayToken(ctx context.Context, name, token string) error {
	name = cmp.Or(name, ReservedGatewayCredential)
	if !validName.MatchString(name) {
		return fmt.Errorf("invalid gateway credential name %q", name)
	}
	if token == "" {
		return errors.New("gateway token cannot be empty")
	}
	if m.sealer == nil || m.store == nil {
		return errors.New("sealed credential store is not initialised")
	}
	m.reserveGatewayCredential(name)
	plain, err := json.Marshal(map[string]Field{"token": {Value: token}})
	if err != nil {
		return err
	}
	owner := store.Owner{Scope: store.ScopeInstance}
	sealed, err := m.sealer.Seal(credentialLabel(owner, name, kindBearer), plain)
	if err != nil {
		return fmt.Errorf("seal gateway token: %w", err)
	}
	_, err = m.store.PutCredential(ctx, store.Credential{
		Scope:  owner.Scope,
		Name:   name,
		Kind:   kindBearer,
		Sealed: sealed,
	})
	if err != nil {
		return fmt.Errorf("store gateway token: %w", err)
	}
	return nil
}

// gatewayToken unseals the gateway token from core's sealed credential store.
// It is internal to connectors and never exposed to packages or sandboxes.
func (m *Module) gatewayToken(ctx context.Context, name string) (string, bool, error) {
	if m.sealer == nil || m.store == nil {
		return "", false, nil
	}
	c, ok, err := m.credentialFor(ctx, Scope{}, name)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, nil
	}
	tok, err := m.resolveBearerToken(ctx, c)
	if err != nil {
		return "", false, err
	}
	return tok, true, nil
}

// ConfigureSandbox wires core's sandbox host from cfg, resolving any gateway
// credentials from core's sealed store.
func (m *Module) ConfigureSandbox(ctx context.Context, cfg SandboxConfig) error {
	if cfg.OpenShell == nil {
		return nil
	}
	osCfg := cfg.OpenShell
	credName := cmp.Or(osCfg.TokenCredential, ReservedGatewayCredential)
	m.reserveGatewayCredential(credName)
	token, found, err := m.gatewayToken(ctx, credName)
	if err != nil {
		return fmt.Errorf("read gateway credential %q: %w", credName, err)
	}
	if !found && osCfg.TokenCredential != "" {
		return fmt.Errorf("gateway credential %q not found in sealed store", credName)
	}
	client, err := internalSandbox.DialOpenShell(internalSandbox.DialConfig{
		Address:  osCfg.Address,
		Token:    token,
		CAFile:   osCfg.CAFile,
		CertFile: osCfg.CertFile,
		KeyFile:  osCfg.KeyFile,
	})
	if err != nil {
		return err
	}
	var maxUptime func() time.Duration
	if cfg.MaxLifetime > 0 {
		d := cfg.MaxLifetime
		maxUptime = func() time.Duration { return d }
	}
	host, err := internalSandbox.NewOpenShellHost(
		client,
		internalSandbox.OpenShellOptions{
			Workspace:    osCfg.Workspace,
			Instance:     cmp.Or(osCfg.Instance, "archie"),
			MaxUptime:    maxUptime,
			ServicesHost: cfg.ServicesHost,
			Log:          m.log,
		},
		cfg.Authority,
		moduleCredentialResolver{m: m},
		m.toolIsReadOnly,
		client.Close,
	)
	if err != nil {
		_ = client.Close()
		return err
	}
	return m.swapSandboxHost(ctx, host)
}

// UseSandboxBackend wires a custom sandbox.Backend (such as a test double) into
// core's sandbox host without exposing backend-specific types.
func (m *Module) UseSandboxBackend(ctx context.Context, backendName string, backend sandbox.Backend, authority sandbox.ImageAuthority) error {
	host, err := internalSandbox.NewHost(internalSandbox.HostConfig{
		BackendName: backendName,
		Backend:     backend,
		Authority:   authority,
		ToolCheck:   m.toolIsReadOnly,
		Log:         m.log,
	})
	if err != nil {
		return err
	}
	return m.swapSandboxHost(ctx, host)
}

func (m *Module) swapSandboxHost(ctx context.Context, next *internalSandbox.Host) error {
	m.mu.Lock()
	prev := m.sandboxHost
	m.sandboxHost = next
	m.mu.Unlock()
	if prev != nil {
		return prev.Close(ctx)
	}
	return nil
}

func (m *Module) currentSandboxHost() *internalSandbox.Host {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.sandboxHost
}

// StartSandbox acquires a sandbox for policy using the host's accepted image
// authority. Callers that enforce judgement go through the "sandbox" tool and
// judgement.Module.
func (m *Module) StartSandbox(
	ctx context.Context,
	orgID, stepKey string,
	policy sandbox.Policy,
	endpoints sandbox.RuntimeEndpoints,
	dry bool,
) (sandbox.StartResult, error) {
	host := m.currentSandboxHost()
	if host == nil {
		return sandbox.StartResult{}, errors.New("sandbox host is not configured")
	}
	managed, err := host.Start(ctx, internalSandbox.StartRequest{
		OrgID:     orgID,
		StepKey:   stepKey,
		Policy:    policy,
		Endpoints: endpoints,
		Dry:       dry,
	})
	if err != nil {
		return sandbox.StartResult{}, err
	}
	return sandbox.StartResult{
		SandboxID:   managed.Info.ID,
		Image:       managed.Info.Image,
		Task:        managed.Info.Task,
		Kind:        managed.Info.Kind,
		ActionClass: managed.Info.ActionClass,
		ReadOnly:    managed.Info.ReadOnly,
	}, nil
}

// SandboxInstance returns the live sandbox.Instance for id, if active.
func (m *Module) SandboxInstance(id string) (sandbox.Instance, bool) {
	host := m.currentSandboxHost()
	if host == nil {
		return nil, false
	}
	managed, ok := host.Get(id)
	if !ok {
		return nil, false
	}
	return managed.Instance, true
}

// ReleaseSandbox stops and removes sandbox id and returns any workspace changes.
func (m *Module) ReleaseSandbox(ctx context.Context, id string) (sandbox.WorkspaceResult, error) {
	host := m.currentSandboxHost()
	if host == nil {
		return sandbox.WorkspaceResult{}, nil
	}
	return host.Release(ctx, id)
}

// ReleaseStepSandbox releases the sandbox owned by stepKey, if any.
func (m *Module) ReleaseStepSandbox(ctx context.Context, stepKey string) (sandbox.WorkspaceResult, error) {
	host := m.currentSandboxHost()
	if host == nil {
		return sandbox.WorkspaceResult{}, nil
	}
	return host.ReleaseForStep(ctx, stepKey)
}

// SweepSandboxes removes any orphaned sandboxes and gateway providers not owned
// by a live step in this instance.
func (m *Module) SweepSandboxes(ctx context.Context) error {
	host := m.currentSandboxHost()
	if host == nil {
		return nil
	}
	return host.Sweep(ctx)
}

// ActiveSandboxes returns snapshots of currently running sandboxes.
func (m *Module) ActiveSandboxes() []sandbox.ActiveSandbox {
	host := m.currentSandboxHost()
	if host == nil {
		return nil
	}
	return host.Active()
}

// SandboxReady checks whether the configured sandbox backend is reachable.
func (m *Module) SandboxReady(ctx context.Context) error {
	host := m.currentSandboxHost()
	if host == nil {
		return nil
	}
	return host.Ready(ctx)
}

// CloseSandbox releases active sandboxes and closes the gateway client.
func (m *Module) CloseSandbox(ctx context.Context) error {
	m.mu.Lock()
	host := m.sandboxHost
	m.sandboxHost = nil
	m.mu.Unlock()
	if host == nil {
		return nil
	}
	return host.Close(ctx)
}

var unsafeSandboxToolChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

func (m *Module) toolIsReadOnly(ctx context.Context, name string) bool {
	decls := m.Declarations(ctx)
	var matches int
	var readOnly bool
	for _, d := range decls {
		if !declarationMatchesToolName(d, name) {
			continue
		}
		matches++
		readOnly = d.ReadOnly || d.Kind == KindLookup
		if matches > 1 {
			// Fail closed on ambiguous unqualified or normalized names, matching
			// tool endpoint compilation in modules/runs.
			return false
		}
	}
	if matches == 1 {
		return readOnly
	}
	return name == "memory_past_incidents"
}

func declarationMatchesToolName(d Declaration, name string) bool {
	if name == d.Connector+"."+d.Name || name == d.Connector+":"+d.Name || name == d.Name {
		return true
	}
	return name == unsafeSandboxToolChars.ReplaceAllString(d.Connector+"_"+d.Name, "_")
}

// moduleCredentialResolver resolves org-scoped credentials for sandbox gateway
// placeholders while blocking reserved gateway credentials.
type moduleCredentialResolver struct {
	m *Module
}

func (r moduleCredentialResolver) BearerTokenByID(ctx context.Context, orgID string, id uuid.UUID) (string, error) {
	return r.m.BearerTokenByID(WithScope(ctx, Scope{OrgID: orgID}), id)
}

func (r moduleCredentialResolver) BearerTokenByName(ctx context.Context, orgID, name string) (string, error) {
	return r.m.BearerToken(WithScope(ctx, Scope{OrgID: orgID}), name)
}

func (m *Module) sandboxAsTool() (Tool, bool) {
	host := m.currentSandboxHost()
	if host == nil {
		return nil, false
	}
	return &sandboxTool{m: m, host: host}, true
}

// sandboxTool adapts the sandbox host to connectors.Tool so judgement.Module
// assesses sandbox policies and executes only judged starts.
type sandboxTool struct {
	m    *Module
	host *internalSandbox.Host
}

func (t *sandboxTool) Installation() Installation {
	return Installation{ID: SandboxInstallationID, Scope: ScopeInstance}
}

func (t *sandboxTool) Lookup(context.Context, string, jsontext.Value) (string, bool, error) {
	return "", false, fmt.Errorf("sandbox: %w", ErrUnknownName)
}

func (t *sandboxTool) Resolve(ctx context.Context, name string, input jsontext.Value) (Resolution, error) {
	if name != SandboxStartAction {
		return Resolution{}, fmt.Errorf("sandbox action %q: %w", name, ErrUnknownName)
	}
	policy, ro, class, err := t.host.Classify(ctx, input)
	if err != nil {
		return Resolution{}, err
	}
	rev := Recoverable
	summary := "start sandbox"
	switch {
	case ro:
		rev = UndoneAutomatically
		summary = "start read-only sandbox"
	case policy.HasExternalWriteEgress():
		rev = Irreversible
		summary = "start sandbox with external egress"
	}
	return Resolution{
		Target: Target{
			Kind:        class,
			ID:          policy.Task,
			Environment: policy.Environment,
			Disposable:  ro || !policy.HasExternalWriteEgress(),
		},
		Effect: Effect{
			ReadOnly:      ro,
			Reversibility: rev,
			Summary:       summary,
			Privileged:    PrivilegedEffects{Declared: true},
		},
	}, nil
}

func (t *sandboxTool) Invoke(ctx context.Context, inv Invocation) (string, error) {
	if inv.Action != SandboxStartAction {
		return "", fmt.Errorf("sandbox action %q: %w", inv.Action, ErrUnknownName)
	}
	policy, err := sandbox.DecodePolicy(inv.Input)
	if err != nil {
		return "", err
	}
	eps, _ := sandbox.RuntimeEndpointsFromContext(ctx)
	orgID := cmp.Or(ScopeFromContext(ctx).OrgID, "default")
	managed, err := t.host.Start(ctx, internalSandbox.StartRequest{
		OrgID:     orgID,
		StepKey:   cmp.Or(inv.IdempotencyKey, policy.Task),
		Policy:    policy,
		Endpoints: eps,
	})
	if err != nil {
		return "", err
	}
	res := sandbox.StartResult{
		SandboxID:   managed.Info.ID,
		Image:       managed.Info.Image,
		Task:        managed.Info.Task,
		Kind:        managed.Info.Kind,
		ActionClass: managed.Info.ActionClass,
		ReadOnly:    managed.Info.ReadOnly,
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func (m *Module) registerSandboxes(api huma.API) {
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindConnector), huma.Operation{
		OperationID: "list-sandboxes", Method: http.MethodGet, Path: "/api/sandboxes",
		Summary: "Inspect core's sandbox host, accepted images, and active sandboxes", Tags: []string{"Sandboxes"},
	}, m.listSandboxes)
}

func (m *Module) listSandboxes(context.Context, *struct{}) (*httpapi.Reply[SandboxStatusView], error) {
	host := m.currentSandboxHost()
	if host == nil {
		return httpapi.OK(SandboxStatusView{Active: []sandbox.ActiveSandbox{}}), nil
	}
	active := host.Active()
	if active == nil {
		active = []sandbox.ActiveSandbox{}
	}
	slices.SortFunc(active, func(a, b sandbox.ActiveSandbox) int {
		return cmp.Or(a.StartedAt.Compare(b.StartedAt), cmp.Compare(a.ID, b.ID))
	})
	return httpapi.OK(SandboxStatusView{
		Configured: true,
		Backend:    host.BackendName(),
		Authority:  host.Authority(),
		Active:     active,
	}), nil
}
