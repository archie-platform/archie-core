// Package sandbox defines the backend interface and policy types for Archie's
// sandbox host. Backends (for example OpenShell through its gateway, or Docker
// on a host outside Kubernetes) implement Backend without exposing runtime-
// specific types to orchestration.
package sandbox

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Backend starts, monitors, and tears down isolated sandboxes for one host
// runtime. Backends handle workspace acquisition and hand-back (including any
// host-side ownership repair) inside Acquire and Release rather than exposing
// backend-specific operations.
type Backend interface {
	// Acquire starts a sandbox matching spec and waits until it is ready.
	Acquire(ctx context.Context, spec Spec) (Instance, error)
	// Release stops and removes instance and hands back any workspace changes.
	Release(ctx context.Context, instance Instance) (WorkspaceResult, error)
	// Sweep removes sandboxes left behind by an earlier process of this
	// instance that no live step owns.
	Sweep(ctx context.Context) error
}

// Instance is one running sandbox acquired from a Backend.
type Instance interface {
	// ID is the backend-assigned identifier for this sandbox.
	ID() string
	// Exited closes when the sandbox workload stops for any reason.
	Exited() <-chan struct{}
	// ExitDetail describes why the sandbox exited, valid once Exited closes.
	ExitDetail() string
}

// WorkloadKind identifies what runs inside a sandbox.
type WorkloadKind string

const (
	WorkloadAgent  WorkloadKind = "agent"
	WorkloadScript WorkloadKind = "script"
)

// Spec describes one sandbox to acquire and run in terms of image, workload,
// environment, tool set, workspace reference, network policy, and lifetime.
type Spec struct {
	// Image is the container or sandbox image reference from accepted authority.
	Image string `json:"image"`
	// Kind identifies whether the sandbox runs an agent or a script.
	Kind WorkloadKind `json:"kind,omitzero"`
	// Task identifies the run or step owning this sandbox.
	Task string `json:"task,omitzero"`
	// Command overrides the workload entrypoint or command when set.
	Command []string `json:"command,omitzero"`
	// Env holds non-secret environment variables for the sandbox workload.
	Env map[string]string `json:"env,omitzero"`
	// ToolSet lists the declared lookup and action names exposed by Archie's
	// tool endpoint for this sandbox.
	ToolSet []string `json:"tool_set,omitzero"`
	// Workspace describes the repository or scratch workspace attached to the
	// sandbox.
	Workspace WorkspaceSpec `json:"workspace,omitzero"`
	// Network defines the egress, service endpoints, model providers, and
	// credential placeholders allowed inside the sandbox.
	Network NetworkPolicy `json:"network,omitzero"`
	// Lifetime bounds how long the sandbox may run before the backend stops it.
	// Zero lets the backend apply its configured default.
	Lifetime time.Duration `json:"lifetime,omitzero"`
	// Labels carries non-sensitive metadata tags for backend tracking and sweeps.
	Labels map[string]string `json:"labels,omitzero"`
}

// Validate checks structural invariants of s before passing it to a backend.
func (s Spec) Validate() error {
	switch s.Kind {
	case "", WorkloadAgent, WorkloadScript:
	default:
		return fmt.Errorf("unknown sandbox workload kind %q", s.Kind)
	}
	if s.Lifetime < 0 {
		return errors.New("sandbox lifetime cannot be negative")
	}
	for k := range s.Env {
		if k == "" {
			return errors.New("sandbox env contains an empty variable name")
		}
	}
	if err := s.Workspace.validate(); err != nil {
		return err
	}
	return s.Network.validate()
}

// HostOwner identifies the host UID and GID that own a host-bound workspace
// directory so a backend running as another UID repairs ownership on hand-back.
type HostOwner struct {
	UID int `json:"uid"`
	GID int `json:"gid"`
}

// WorkspaceFormat names how workspace changes are handed back from a sandbox.
type WorkspaceFormat string

const (
	// WorkspaceFormatNone indicates the sandbox had no mutable workspace output.
	WorkspaceFormatNone WorkspaceFormat = ""
	// WorkspaceFormatBundle returns changes as a git bundle (no signing keys in
	// the sandbox; the forge connector applies and pushes outside).
	WorkspaceFormatBundle WorkspaceFormat = "bundle"
	// WorkspaceFormatPatch returns changes as a unified diff or patch.
	WorkspaceFormatPatch WorkspaceFormat = "patch"
	// WorkspaceFormatHost indicates the workspace lives at a host directory
	// handed back with caller ownership intact.
	WorkspaceFormatHost WorkspaceFormat = "host"
)

// WorkspaceSpec describes the workspace a sandbox starts with.
//
// For remote or ephemeral sandboxes, the backend acquires the workspace inside
// the sandbox by shallow-cloning Source at Ref using a proxy-injected read
// credential (never signing or push credentials). For host-backed sandboxes,
// Path names the host workspace directory and HostOwner identifies the caller
// UID/GID to hand it back to on release.
type WorkspaceSpec struct {
	// Source is the repository clone URL or source reference.
	Source string `json:"source,omitzero"`
	// Ref is the branch, tag, or commit to check out.
	Ref string `json:"ref,omitzero"`
	// Base is the base branch or commit changes are diffed or bundled against.
	Base string `json:"base,omitzero"`
	// Depth is the shallow clone depth; zero lets the backend choose.
	Depth int `json:"depth,omitzero"`
	// ReadOnly forbids modifying the workspace inside the sandbox.
	ReadOnly bool `json:"read_only,omitzero"`
	// ReadCredential names the credential placeholder bound in NetworkPolicy
	// for read-only clone access.
	ReadCredential string `json:"read_credential,omitzero"`

	// Path is the host directory when a backend binds a host-managed
	// workspace rather than cloning inside the sandbox.
	Path string `json:"path,omitzero"`
	// HostOwner identifies the host UID/GID of Path when set; the backend folds
	// ownership repair into Release hand-back.
	HostOwner *HostOwner `json:"host_owner,omitzero"`

	// Owner, Repo, Ecosystem, and Persistent carry optional repository cache
	// hints so a backend can attach toolchain or repository caches without
	// orchestration naming backend-specific volume types.
	Owner      string `json:"owner,omitzero"`
	Repo       string `json:"repo,omitzero"`
	Ecosystem  string `json:"ecosystem,omitzero"`
	Persistent bool   `json:"persistent,omitzero"`
}

func (w WorkspaceSpec) validate() error {
	if w.Depth < 0 {
		return errors.New("workspace shallow depth cannot be negative")
	}
	if w.HostOwner != nil && (w.HostOwner.UID < 0 || w.HostOwner.GID < 0) {
		return errors.New("workspace host owner uid and gid must be non-negative")
	}
	return nil
}

// WorkspaceResult carries the workspace state handed back when a sandbox ends
// or is released. Identity and signing never enter a sandbox: changes come back
// as a git bundle, a patch, or a host-owned directory for outside publication.
type WorkspaceResult struct {
	Format  WorkspaceFormat `json:"format,omitzero"`
	Bundle  []byte          `json:"bundle,omitzero"`
	Patch   string          `json:"patch,omitzero"`
	Dir     string          `json:"dir,omitzero"`
	HeadRef string          `json:"head_ref,omitzero"`
	BaseRef string          `json:"base_ref,omitzero"`
}

// NetworkPolicy declares everything a sandbox may reach on the network. An
// empty NetworkPolicy allows no egress.
type NetworkPolicy struct {
	// ToolEndpoint is Archie's per-run MCP tool endpoint served to the sandbox.
	ToolEndpoint *ServiceEndpoint `json:"tool_endpoint,omitzero"`
	// Services lists additional Archie control-plane endpoints (for example
	// legacy worker endpoints during migration).
	Services []ServiceEndpoint `json:"services,omitzero"`
	// ModelProviders lists the model inference endpoints the sandbox reaches
	// through the gateway or proxy.
	ModelProviders []ModelProvider `json:"model_providers,omitzero"`
	// Egress lists extra allowed destinations beyond ToolEndpoint and
	// ModelProviders (default none).
	Egress []EgressRule `json:"egress,omitzero"`
	// Credentials binds placeholder values in the sandbox to allowed hosts so
	// real secrets stay in core or the gateway.
	Credentials []CredentialBinding `json:"credentials,omitzero"`
	// ProxyCAHostPath and ProxyCASandboxPath, when set, supply an egress proxy
	// CA certificate file to the sandbox trust store.
	ProxyCAHostPath    string `json:"proxy_ca_host_path,omitzero"`
	ProxyCASandboxPath string `json:"proxy_ca_sandbox_path,omitzero"`
}

func (p NetworkPolicy) validate() error {
	if p.ToolEndpoint != nil {
		if err := p.ToolEndpoint.validate(); err != nil {
			return fmt.Errorf("tool_endpoint: %w", err)
		}
	}
	for i, s := range p.Services {
		if err := s.validate(); err != nil {
			return fmt.Errorf("service[%d]: %w", i, err)
		}
	}
	for i, m := range p.ModelProviders {
		if err := m.validate(); err != nil {
			return fmt.Errorf("model_provider[%d]: %w", i, err)
		}
	}
	for i, r := range p.Egress {
		if err := r.validate(); err != nil {
			return fmt.Errorf("egress[%d]: %w", i, err)
		}
	}
	for i, c := range p.Credentials {
		if err := c.validate(); err != nil {
			return fmt.Errorf("credential[%d]: %w", i, err)
		}
	}
	if (p.ProxyCAHostPath == "") != (p.ProxyCASandboxPath == "") {
		return errors.New("proxy CA host and sandbox paths must be set together")
	}
	return nil
}

func (m ModelProvider) validate() error {
	if strings.TrimSpace(m.Host) == "" {
		return errors.New("host is required")
	}
	if m.Port < 1 || m.Port > 65535 {
		return fmt.Errorf("port %d out of range 1..65535", m.Port)
	}
	return nil
}

func (r EgressRule) validate() error {
	if strings.TrimSpace(r.Host) == "" {
		return errors.New("host is required")
	}
	if r.Port < 0 || r.Port > 65535 {
		return fmt.Errorf("port %d out of range 0..65535", r.Port)
	}
	return nil
}

func (c CredentialBinding) validate() error {
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("name is required")
	}
	if c.Placeholder == "" {
		return errors.New("placeholder is required")
	}
	if len(c.Hosts) == 0 {
		return errors.New("at least one allowed host is required")
	}
	return nil
}

// ServiceEndpoint describes an Archie-hosted service endpoint reachable from
// the sandbox.
type ServiceEndpoint struct {
	Name           string `json:"name"`
	URL            string `json:"url"`
	Token          string `json:"token,omitzero"`
	CAPEM          []byte `json:"ca_pem,omitzero"`
	SkipTLSInspect bool   `json:"skip_tls_inspect,omitzero"`
	Binary         string `json:"binary,omitzero"`
}

func (e ServiceEndpoint) validate() error {
	if strings.TrimSpace(e.Name) == "" {
		return errors.New("name is required")
	}
	if strings.TrimSpace(e.URL) == "" {
		return errors.New("url is required")
	}
	return nil
}

// ModelProvider describes a model provider routed through a gateway or proxy.
type ModelProvider struct {
	Name    string `json:"name,omitzero"`
	Gateway string `json:"gateway,omitzero"`
	Host    string `json:"host"`
	Port    int    `json:"port"`
}

// EgressRule allows outbound access to a host and optional port/L7 rules.
type EgressRule struct {
	Host              string   `json:"host"`
	Port              int      `json:"port,omitzero"`
	Protocol          string   `json:"protocol,omitzero"`
	Methods           []string `json:"methods,omitzero"`
	Paths             []string `json:"paths,omitzero"`
	AllowEncodedSlash bool     `json:"allow_encoded_slash,omitzero"`
	Binaries          []string `json:"binaries,omitzero"`
}

// CredentialBinding binds a sandbox placeholder to the hosts allowed to
// receive the real credential from the gateway or proxy.
type CredentialBinding struct {
	Name        string   `json:"name"`
	EnvVar      string   `json:"env_var,omitzero"`
	Placeholder string   `json:"placeholder"`
	Hosts       []string `json:"hosts"`
}
