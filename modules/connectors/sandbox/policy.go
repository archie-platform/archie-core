package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Policy is the structured action for starting a sandbox. It omits Image by
// design: the sandbox host supplies the image exclusively from its accepted
// authority, never from the action.
type Policy struct {
	Kind        WorkloadKind        `json:"kind,omitzero"`
	Task        string              `json:"task"`
	Command     []string            `json:"command,omitzero"`
	Env         map[string]string   `json:"env,omitzero"`
	ToolSet     []string            `json:"tool_set,omitzero"`
	Egress      []EgressRule        `json:"egress,omitzero"`
	Credentials []CredentialRequest `json:"credentials,omitzero"`
	Workspace   WorkspaceSpec       `json:"workspace,omitzero"`
	Lifetime    Duration            `json:"lifetime,omitzero"`
	Environment string              `json:"environment,omitzero"`
}

// Duration is a time.Duration that travels in a policy as a Go duration string
// such as "10m". encoding/json/v2 has no default representation for a bare
// time.Duration.
//
//nolint:recvcheck // marshalling a policy by value needs a value receiver, and unmarshalling a pointer receiver
type Duration time.Duration

// MarshalJSONTo writes d as a duration string.
func (d Duration) MarshalJSONTo(enc *jsontext.Encoder) error {
	return enc.WriteToken(jsontext.String(time.Duration(d).String()))
}

// UnmarshalJSONFrom reads a duration string.
func (d *Duration) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	var raw string
	if err := json.UnmarshalDecode(dec, &raw); err != nil {
		return err
	}
	parsed, err := time.ParseDuration(raw)
	if err != nil {
		return fmt.Errorf("duration %q: %w", raw, err)
	}
	*d = Duration(parsed)
	return nil
}

// CredentialRequest asks the sandbox host to expose a named credential from
// core's sealed store as an opaque placeholder in EnvVar, valid only on egress
// to Hosts. Real secret values never enter the action or the sandbox.
type CredentialRequest struct {
	Name   string   `json:"name"`
	EnvVar string   `json:"env_var,omitzero"`
	Hosts  []string `json:"hosts"`
}

// ImageAuthority holds the sandbox images accepted by the host. Callers never
// choose an arbitrary image in a sandbox action.
type ImageAuthority struct {
	Agent  string `json:"agent,omitzero"`
	Script string `json:"script,omitzero"`
}

// Resolve returns the accepted image for kind or an error if none is accepted.
func (a ImageAuthority) Resolve(kind WorkloadKind) (string, error) {
	switch kind {
	case "", WorkloadAgent:
		if strings.TrimSpace(a.Agent) == "" {
			return "", errors.New("sandbox host has no accepted agent image")
		}
		return a.Agent, nil
	case WorkloadScript:
		if strings.TrimSpace(a.Script) == "" {
			return "", errors.New("sandbox host has no accepted script image")
		}
		return a.Script, nil
	default:
		return "", fmt.Errorf("unknown sandbox workload kind %q", kind)
	}
}

// ModelEndpoint describes an organisation model provider routed through the
// gateway without exposing its API key to the sandbox.
type ModelEndpoint struct {
	Name           string    `json:"name"`
	Class          string    `json:"class"`
	BaseURL        string    `json:"base_url,omitzero"`
	CredentialID   uuid.UUID `json:"credential_id,omitzero"`
	CredentialName string    `json:"credential_name,omitzero"`
}

// RuntimeEndpoints carries ephemeral runtime endpoints (such as the per-run
// MCP tool endpoint and org model providers) attached when starting a judged
// sandbox, so ephemeral tokens are never recorded in judgement decisions.
type RuntimeEndpoints struct {
	ToolEndpoint   *ServiceEndpoint
	Services       []ServiceEndpoint
	ModelProviders []ModelEndpoint
}

type runtimeEndpointsKey struct{}

// WithRuntimeEndpoints returns ctx carrying ephemeral runtime endpoints for a
// sandbox start.
func WithRuntimeEndpoints(ctx context.Context, eps RuntimeEndpoints) context.Context {
	return context.WithValue(ctx, runtimeEndpointsKey{}, eps)
}

// RuntimeEndpointsFromContext returns the RuntimeEndpoints attached to ctx.
func RuntimeEndpointsFromContext(ctx context.Context) (RuntimeEndpoints, bool) {
	eps, ok := ctx.Value(runtimeEndpointsKey{}).(RuntimeEndpoints)
	return eps, ok
}

// StartResult is returned when a sandbox starts.
type StartResult struct {
	SandboxID   string       `json:"sandbox_id"`
	Image       string       `json:"image"`
	Task        string       `json:"task"`
	Kind        WorkloadKind `json:"kind"`
	ActionClass string       `json:"action_class"`
	ReadOnly    bool         `json:"read_only"`
}

// ActiveSandbox describes one live sandbox tracked by the sandbox host.
type ActiveSandbox struct {
	ID          string       `json:"id"`
	Task        string       `json:"task"`
	StepKey     string       `json:"step_key,omitzero"`
	Kind        WorkloadKind `json:"kind"`
	Image       string       `json:"image"`
	ActionClass string       `json:"action_class,omitzero"`
	ReadOnly    bool         `json:"read_only,omitzero"`
	StartedAt   time.Time    `json:"started_at"`
}

// DecodePolicy strictly decodes JSON into a Policy, rejecting unknown fields
// such as an action-supplied "image".
func DecodePolicy(raw []byte) (Policy, error) {
	if len(raw) == 0 {
		return Policy{}, errors.New("sandbox policy is empty")
	}
	var p Policy
	if err := json.Unmarshal(raw, &p, json.RejectUnknownMembers(true)); err != nil {
		return Policy{}, fmt.Errorf("decode sandbox policy: %w", err)
	}
	return p, nil
}

// Validate checks structural invariants of p before judgement or start.
func (p Policy) Validate() error {
	switch p.Kind {
	case "", WorkloadAgent, WorkloadScript:
	default:
		return fmt.Errorf("unknown sandbox workload kind %q", p.Kind)
	}
	if strings.TrimSpace(p.Task) == "" {
		return errors.New("sandbox policy task is required")
	}
	if p.Lifetime < 0 {
		return errors.New("sandbox lifetime cannot be negative")
	}
	for k := range p.Env {
		if k == "" {
			return errors.New("sandbox env contains an empty variable name")
		}
	}
	if err := p.Workspace.validate(); err != nil {
		return err
	}
	for i, r := range p.Egress {
		if err := validateEgressRule(r); err != nil {
			return fmt.Errorf("egress[%d]: %w", i, err)
		}
	}
	for i, c := range p.Credentials {
		if err := validateCredentialRequest(c, p.Egress); err != nil {
			return fmt.Errorf("credential[%d]: %w", i, err)
		}
	}
	return nil
}

func validateEgressRule(r EgressRule) error {
	if err := r.validate(); err != nil {
		return err
	}
	if _, _, err := ValidateEgressHost(r.Host, r.Port); err != nil {
		return err
	}
	proto := strings.ToLower(strings.TrimSpace(r.Protocol))
	if (len(r.Methods) > 0 || len(r.Paths) > 0) && proto == "tcp" {
		return errors.New("L7 methods and paths require an HTTP/REST egress rule, not tcp")
	}
	for _, m := range r.Methods {
		if strings.TrimSpace(m) == "" {
			return errors.New("egress method cannot be empty")
		}
	}
	for _, path := range r.Paths {
		if !strings.HasPrefix(path, "/") {
			return fmt.Errorf("egress path %q must start with /", path)
		}
	}
	return nil
}

func validateCredentialRequest(c CredentialRequest, egress []EgressRule) error {
	if strings.TrimSpace(c.Name) == "" {
		return errors.New("name is required")
	}
	if len(c.Hosts) == 0 {
		return errors.New("at least one allowed host is required")
	}
	for _, rawHost := range c.Hosts {
		h, _, err := ValidateEgressHost(rawHost, 0)
		if err != nil {
			return err
		}
		if !egressPermitsHost(egress, h) {
			return fmt.Errorf("host %q is not permitted by the sandbox egress policy", h)
		}
	}
	return nil
}

func egressPermitsHost(rules []EgressRule, targetHost string) bool {
	targetHost = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(targetHost), "."))
	for _, r := range rules {
		ruleHost, _, err := ValidateEgressHost(r.Host, r.Port)
		if err != nil {
			continue
		}
		if hostPatternMatches(ruleHost, targetHost) {
			return true
		}
	}
	return false
}

func hostPatternMatches(pattern, host string) bool {
	if pattern == host {
		return true
	}
	if suffix, ok := strings.CutPrefix(pattern, "*."); ok {
		prefix, matched := strings.CutSuffix(host, "."+suffix)
		return matched && prefix != "" && !strings.Contains(prefix, ".")
	}
	return false
}

// ValidateEgressHost validates an egress host ("host" or "host:port", or
// single-label wildcard "*.example.com") and rejects IP addresses and loopback.
func ValidateEgressHost(entry string, defaultPort int) (string, int, error) {
	entry = strings.TrimSpace(entry)
	host, port := entry, defaultPort
	if port == 0 {
		port = 443
	}
	if h, p, err := net.SplitHostPort(entry); err == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return "", 0, fmt.Errorf("egress host %q: port must be 1 to 65535", entry)
		}
		host, port = h, n
	}
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "" || net.ParseIP(host) != nil || host == "localhost" {
		return "", 0, fmt.Errorf("egress host %q: want a non-loopback DNS name", entry)
	}
	if err := validateDNSLabels(entry, host); err != nil {
		return "", 0, err
	}
	return host, port, nil
}

func validateDNSLabels(entry, host string) error {
	labels := strings.Split(host, ".")
	for i, label := range labels {
		if label == "" || (strings.Contains(label, "*") && (i != 0 || label != "*")) {
			return fmt.Errorf("egress host %q: a wildcard must be the whole first label", entry)
		}
	}
	if labels[0] == "*" && len(labels) < 3 {
		return fmt.Errorf("egress host %q: a wildcard host needs at least three labels", entry)
	}
	return nil
}

// IsReadOnly reports whether p describes a read-only sandbox policy (SPEC §5).
// A sandbox is read-only only when its workspace is absent or read-only, every
// declared tool in ToolSet is read-only, any extra egress is strictly read-only
// HTTP methods, and no external write credentials are attached.
func (p Policy) IsReadOnly(toolReadOnly func(string) bool) bool {
	if (p.Workspace.Source != "" || p.Workspace.Path != "") && !p.Workspace.ReadOnly {
		return false
	}
	for _, tool := range p.ToolSet {
		if toolReadOnly == nil || !toolReadOnly(tool) {
			return false
		}
	}
	for _, r := range p.Egress {
		if !egressRuleReadOnly(r) {
			return false
		}
	}
	return p.credentialsReadOnly()
}

func (p Policy) credentialsReadOnly() bool {
	if len(p.Credentials) == 0 {
		return true
	}
	if !p.Workspace.ReadOnly || p.Workspace.ReadCredential == "" || len(p.Egress) == 0 {
		return false
	}
	for _, c := range p.Credentials {
		if c.Name != p.Workspace.ReadCredential {
			return false
		}
	}
	return true
}

// HasExternalWriteEgress reports whether p permits outbound network access or
// credentials that could mutate external state outside the disposable sandbox.
func (p Policy) HasExternalWriteEgress() bool {
	for _, r := range p.Egress {
		if !egressRuleReadOnly(r) {
			return true
		}
	}
	for _, c := range p.Credentials {
		if !p.Workspace.ReadOnly || c.Name != p.Workspace.ReadCredential {
			return true
		}
	}
	return false
}

func egressRuleReadOnly(r EgressRule) bool {
	proto := strings.ToLower(strings.TrimSpace(r.Protocol))
	if proto != "" && proto != "rest" && proto != "http" && proto != "https" {
		return false
	}
	if len(r.Methods) == 0 {
		return false
	}
	for _, m := range r.Methods {
		switch strings.ToUpper(strings.TrimSpace(m)) {
		case "GET", "HEAD", "OPTIONS":
		default:
			return false
		}
	}
	return true
}

type canonicalShape struct {
	Kind        WorkloadKind        `json:"kind"`
	Tools       []string            `json:"tools,omitzero"`
	Egress      []EgressRule        `json:"egress,omitzero"`
	Credentials []CredentialRequest `json:"credentials,omitzero"`
	Workspace   string              `json:"workspace"`
	ReadOnly    bool                `json:"read_only"`
}

// ActionClass returns the deterministic action-type class string representing
// the shape of p (SPEC §5: tool set, egress, credentials, workspace mode, and
// workload kind). Task and Lifetime do not alter the class.
func (p Policy) ActionClass(readOnly bool) string {
	kind := p.Kind
	if kind == "" {
		kind = WorkloadAgent
	}
	tools := uniqueSorted(p.ToolSet)
	egress := canonicalEgress(p.Egress)
	creds := canonicalCredentials(p.Credentials)
	wsMode := workspaceMode(p.Workspace)
	access := "rw"
	if readOnly {
		access = "ro"
	}
	shape := canonicalShape{
		Kind:        kind,
		Tools:       tools,
		Egress:      egress,
		Credentials: creds,
		Workspace:   wsMode,
		ReadOnly:    readOnly,
	}
	raw, _ := json.Marshal(shape, json.Deterministic(true))
	sum := sha256.Sum256(raw)
	return fmt.Sprintf("%s:%s:tools=%d:egress=%d:creds=%d:ws=%s#%s",
		kind, access, len(tools), len(egress), len(creds), wsMode, hex.EncodeToString(sum[:6]))
}

func workspaceMode(w WorkspaceSpec) string {
	if w.Source == "" && w.Path == "" {
		return "none"
	}
	if w.ReadOnly {
		return "ro"
	}
	return "rw"
}

func uniqueSorted(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		out = append(out, item)
	}
	slices.Sort(out)
	return out
}

func canonicalEgress(rules []EgressRule) []EgressRule {
	if len(rules) == 0 {
		return nil
	}
	out := make([]EgressRule, len(rules))
	for i, r := range rules {
		host, port, err := ValidateEgressHost(r.Host, r.Port)
		if err != nil {
			host = strings.ToLower(strings.TrimSpace(r.Host))
			port = r.Port
		}
		methods := make([]string, len(r.Methods))
		for j, m := range r.Methods {
			methods[j] = strings.ToUpper(strings.TrimSpace(m))
		}
		slices.Sort(methods)
		paths := slices.Clone(r.Paths)
		slices.Sort(paths)
		bins := slices.Clone(r.Binaries)
		slices.Sort(bins)
		out[i] = EgressRule{
			Host:              host,
			Port:              port,
			Protocol:          strings.ToLower(strings.TrimSpace(r.Protocol)),
			Methods:           methods,
			Paths:             paths,
			AllowEncodedSlash: r.AllowEncodedSlash,
			Binaries:          bins,
		}
	}
	slices.SortFunc(out, func(a, b EgressRule) int {
		if c := strings.Compare(a.Host, b.Host); c != 0 {
			return c
		}
		if a.Port != b.Port {
			return a.Port - b.Port
		}
		return strings.Compare(a.Protocol, b.Protocol)
	})
	return out
}

func canonicalCredentials(reqs []CredentialRequest) []CredentialRequest {
	if len(reqs) == 0 {
		return nil
	}
	out := make([]CredentialRequest, len(reqs))
	for i, c := range reqs {
		hosts := slices.Clone(c.Hosts)
		for j := range hosts {
			hosts[j] = strings.ToLower(strings.TrimSpace(hosts[j]))
		}
		slices.Sort(hosts)
		out[i] = CredentialRequest{Name: c.Name, EnvVar: c.EnvVar, Hosts: hosts}
	}
	slices.SortFunc(out, func(a, b CredentialRequest) int {
		return strings.Compare(a.Name, b.Name)
	})
	return out
}
