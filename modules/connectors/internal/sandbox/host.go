package sandbox

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"

	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

// ToolReadOnlyLookup reports whether a named tool is declared read-only.
type ToolReadOnlyLookup func(ctx context.Context, name string) bool

// HostConfig wires a sandbox Host with its backend, image authority, and
// optional OpenShell provider manager / health checks.
type HostConfig struct {
	BackendName string
	Backend     sandbox.Backend
	Providers   *ProviderManager
	Authority   sandbox.ImageAuthority
	ToolCheck   ToolReadOnlyLookup
	HealthCheck func(context.Context) error
	CloseClient func() error
	Log         *slog.Logger
}

// StartRequest asks Host to acquire a sandbox for a judged policy.
type StartRequest struct {
	OrgID     string
	StepKey   string
	Policy    sandbox.Policy
	Endpoints sandbox.RuntimeEndpoints
	Dry       bool
}

// ManagedSandbox is a live sandbox owned by one workflow step.
type ManagedSandbox struct {
	Instance    sandbox.Instance
	Info        sandbox.ActiveSandbox
	ownerKey    string
	releaseOnce sync.Once
}

// Host owns sandbox lifecycle, image authority, gateway credential
// placeholders, and step-scoped ownership tracking.
type Host struct {
	backendName string
	backend     sandbox.Backend
	providers   *ProviderManager
	authority   sandbox.ImageAuthority
	toolCheck   ToolReadOnlyLookup
	healthCheck func(context.Context) error
	closeClient func() error
	log         *slog.Logger

	mu     sync.Mutex
	active map[string]*ManagedSandbox // sandboxID -> ManagedSandbox
	byStep map[string]string          // stepKey -> sandboxID
}

// NewHost builds a sandbox Host from cfg.
func NewHost(cfg HostConfig) (*Host, error) {
	if cfg.Backend == nil {
		return nil, errors.New("sandbox backend is required")
	}
	log := cfg.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Host{
		backendName: cfg.BackendName,
		backend:     cfg.Backend,
		providers:   cfg.Providers,
		authority:   cfg.Authority,
		toolCheck:   cfg.ToolCheck,
		healthCheck: cfg.HealthCheck,
		closeClient: cfg.CloseClient,
		log:         log,
		active:      map[string]*ManagedSandbox{},
		byStep:      map[string]string{},
	}, nil
}

// NewOpenShellHost builds a Host backed by an OpenShell v1.ClientInterface.
func NewOpenShellHost(
	client v1.ClientInterface,
	opts OpenShellOptions,
	authority sandbox.ImageAuthority,
	creds CredentialResolver,
	toolCheck ToolReadOnlyLookup,
	closeClient func() error,
) (*Host, error) {
	if client == nil {
		return nil, errors.New("openshell client is required")
	}
	backend := NewOpenShellBackend(client, opts)
	providers := NewProviderManager(client.Providers(), opts.Workspace, opts.Instance, creds, opts.Log)
	healthCheck := func(ctx context.Context) error {
		h, err := client.Health().Check(ctx)
		if err != nil {
			return err
		}
		if !h.Healthy {
			return errors.New("openshell gateway unhealthy")
		}
		return nil
	}
	return NewHost(HostConfig{
		BackendName: "openshell",
		Backend:     backend,
		Providers:   providers,
		Authority:   authority,
		ToolCheck:   toolCheck,
		HealthCheck: healthCheck,
		CloseClient: closeClient,
		Log:         opts.Log,
	})
}

// Authority returns the host's accepted image authority.
func (h *Host) Authority() sandbox.ImageAuthority { return h.authority }

// BackendName returns the configured backend identifier.
func (h *Host) BackendName() string { return h.backendName }

// Classify evaluates rawPolicy into a Policy, its read-only classification,
// and its action class shape. It verifies the host holds an accepted image for
// the workload kind without letting the action specify an image.
func (h *Host) Classify(ctx context.Context, rawPolicy []byte) (sandbox.Policy, bool, string, error) {
	p, err := sandbox.DecodePolicy(rawPolicy)
	if err != nil {
		return sandbox.Policy{}, false, "", err
	}
	if err := p.Validate(); err != nil {
		return sandbox.Policy{}, false, "", err
	}
	if _, err := h.authority.Resolve(p.Kind); err != nil {
		return sandbox.Policy{}, false, "", err
	}
	ro := p.IsReadOnly(func(name string) bool {
		return h.toolCheck != nil && h.toolCheck(ctx, name)
	})
	return p, ro, p.ActionClass(ro), nil
}

// Start acquires a sandbox for req using the host's accepted image authority
// and placeholder credential bindings.
func (h *Host) Start(ctx context.Context, req StartRequest) (*ManagedSandbox, error) {
	if err := req.Policy.Validate(); err != nil {
		return nil, err
	}
	image, err := h.authority.Resolve(req.Policy.Kind)
	if err != nil {
		return nil, err
	}
	ro := req.Policy.IsReadOnly(func(name string) bool {
		return h.toolCheck != nil && h.toolCheck(ctx, name)
	})
	if req.Dry && !ro {
		return nil, errors.New("dry run cannot start a non-read-only sandbox")
	}
	stepKey := req.StepKey
	if stepKey == "" {
		stepKey = req.Policy.Task
	}
	if err := h.ensureStepAvailable(stepKey); err != nil {
		return nil, err
	}
	spec, acquireCtx, ownerKey, err := h.prepareSpec(ctx, req, image, stepKey)
	if err != nil {
		return nil, err
	}
	inst, err := h.backend.Acquire(acquireCtx, spec)
	if err != nil {
		if h.providers != nil && ownerKey != "" {
			h.providers.Close(ctx, ownerKey)
		}
		return nil, err
	}
	kind := req.Policy.Kind
	if kind == "" {
		kind = sandbox.WorkloadAgent
	}
	managed := &ManagedSandbox{
		Instance: inst,
		ownerKey: ownerKey,
		Info: sandbox.ActiveSandbox{
			ID:          inst.ID(),
			Task:        req.Policy.Task,
			StepKey:     stepKey,
			Kind:        kind,
			Image:       image,
			ActionClass: req.Policy.ActionClass(ro),
			ReadOnly:    ro,
			StartedAt:   time.Now().UTC(),
		},
	}
	h.mu.Lock()
	h.active[inst.ID()] = managed
	h.byStep[stepKey] = inst.ID()
	h.mu.Unlock()
	return managed, nil
}

func (h *Host) ensureStepAvailable(stepKey string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if existing, ok := h.byStep[stepKey]; ok {
		return fmt.Errorf("step %q already owns sandbox %s", stepKey, existing)
	}
	return nil
}

func (h *Host) prepareSpec(
	ctx context.Context,
	req StartRequest,
	image, stepKey string,
) (sandbox.Spec, context.Context, string, error) {
	ownerKey := stepKey
	modelProviders, credBindings, credProviders, err := h.openProviders(ctx, req, ownerKey)
	if err != nil {
		return sandbox.Spec{}, nil, "", err
	}
	egress := req.Policy.Egress
	if req.Dry {
		// Dry runs narrow sandbox egress to the tool endpoint and model provider.
		egress = nil
		credBindings = nil
	}
	spec := sandbox.Spec{
		Image:     image,
		Kind:      req.Policy.Kind,
		Task:      req.Policy.Task,
		Command:   req.Policy.Command,
		Env:       req.Policy.Env,
		ToolSet:   req.Policy.ToolSet,
		Workspace: req.Policy.Workspace,
		Lifetime:  time.Duration(req.Policy.Lifetime),
		Network: sandbox.NetworkPolicy{
			ToolEndpoint:   req.Endpoints.ToolEndpoint,
			Services:       req.Endpoints.Services,
			ModelProviders: modelProviders,
			Egress:         egress,
			Credentials:    credBindings,
		},
	}
	return spec, withProviderBindings(ctx, credProviders), ownerKey, nil
}

func (h *Host) openProviders(
	ctx context.Context,
	req StartRequest,
	ownerKey string,
) ([]sandbox.ModelProvider, []sandbox.CredentialBinding, map[string]string, error) {
	if h.providers != nil {
		modelProviders, err := h.providers.OpenModelProviders(ctx, ownerKey, req.OrgID, req.Endpoints.ModelProviders)
		if err != nil {
			return nil, nil, nil, err
		}
		credBindings, credProviders, err := h.providers.OpenCredentials(ctx, ownerKey, req.OrgID, req.Policy.Credentials)
		if err != nil {
			h.providers.Close(ctx, ownerKey)
			return nil, nil, nil, err
		}
		return modelProviders, credBindings, credProviders, nil
	}
	if len(req.Policy.Credentials) > 0 {
		return nil, nil, nil, errors.New("credential bindings require a gateway provider manager")
	}
	var modelProviders []sandbox.ModelProvider
	for _, mp := range req.Endpoints.ModelProviders {
		if mp.CredentialID != uuidZero || mp.CredentialName != "" {
			return nil, nil, nil, errors.New("keyed model providers require a gateway provider manager")
		}
		host, port, err := ProviderEndpoint(mp.Class, mp.BaseURL)
		if err != nil {
			return nil, nil, nil, err
		}
		modelProviders = append(modelProviders, sandbox.ModelProvider{Name: mp.Name, Host: host, Port: port})
	}
	return modelProviders, nil, nil, nil
}

var uuidZero [16]byte

// Get returns the active ManagedSandbox for id.
func (h *Host) Get(id string) (*ManagedSandbox, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	m, ok := h.active[id]
	return m, ok
}

// Release stops and removes sandbox id, returning any workspace result.
func (h *Host) Release(ctx context.Context, id string) (sandbox.WorkspaceResult, error) {
	h.mu.Lock()
	m, ok := h.active[id]
	if ok {
		delete(h.active, id)
		if m.Info.StepKey != "" && h.byStep[m.Info.StepKey] == id {
			delete(h.byStep, m.Info.StepKey)
		}
	}
	h.mu.Unlock()
	if !ok {
		return sandbox.WorkspaceResult{}, nil
	}
	return h.releaseManaged(ctx, m)
}

// ReleaseForStep releases the sandbox owned by stepKey, if any.
func (h *Host) ReleaseForStep(ctx context.Context, stepKey string) (sandbox.WorkspaceResult, error) {
	h.mu.Lock()
	id := h.byStep[stepKey]
	h.mu.Unlock()
	if id == "" {
		return sandbox.WorkspaceResult{}, nil
	}
	return h.Release(ctx, id)
}

func (h *Host) releaseManaged(ctx context.Context, m *ManagedSandbox) (sandbox.WorkspaceResult, error) {
	var (
		res sandbox.WorkspaceResult
		err error
	)
	m.releaseOnce.Do(func() {
		res, err = h.backend.Release(ctx, m.Instance)
		if h.providers != nil && m.ownerKey != "" {
			h.providers.Close(ctx, m.ownerKey)
		}
	})
	return res, err
}

// Sweep removes any orphaned sandboxes and gateway providers not owned by a
// live step in this process.
func (h *Host) Sweep(ctx context.Context) error {
	var errs []error
	if err := h.backend.Sweep(ctx); err != nil {
		errs = append(errs, err)
	}
	if h.providers != nil {
		if err := h.providers.Sweep(ctx); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// Ready checks whether the sandbox gateway is reachable.
func (h *Host) Ready(ctx context.Context) error {
	if h.healthCheck == nil {
		return nil
	}
	return h.healthCheck(ctx)
}

// Active returns snapshots of all currently active sandboxes.
func (h *Host) Active() []sandbox.ActiveSandbox {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]sandbox.ActiveSandbox, 0, len(h.active))
	for _, m := range h.active {
		out = append(out, m.Info)
	}
	return out
}

// Close releases all active sandboxes and closes the underlying gateway client.
func (h *Host) Close(ctx context.Context) error {
	h.mu.Lock()
	items := make([]*ManagedSandbox, 0, len(h.active))
	for id, m := range h.active {
		items = append(items, m)
		delete(h.active, id)
	}
	clear(h.byStep)
	h.mu.Unlock()

	var errs []error
	for _, m := range items {
		if _, err := h.releaseManaged(ctx, m); err != nil {
			errs = append(errs, err)
		}
	}
	if h.closeClient != nil {
		if err := h.closeClient(); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}
