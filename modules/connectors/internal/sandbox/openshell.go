// Package sandbox implements Archie's core sandbox host and its NVIDIA
// OpenShell backend behind modules/connectors/sandbox.Backend.
package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/ai-openshell/sdk-go/openshell/v1/types"

	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

const (
	// InstanceLabel marks the sandboxes and gateway providers one archie
	// instance owns so instances sharing a gateway never remove each other's.
	InstanceLabel = "archie.instance"
	// TaskLabel identifies the task or step owning a sandbox.
	TaskLabel = "archie.task"

	// agentBinary is the archie binary the agent image carries; an agent
	// sandbox runs it as `archie agent`.
	agentBinary = "/usr/local/bin/archie"
	anyBinary   = "/**"

	defaultPollInterval  = 2 * time.Second
	sandboxRemoveTimeout = 30 * time.Second
)

var (
	writablePaths = []string{"/tmp", "/var/tmp", "/root", "/home", "/dev/null"}
	readOnlyPaths = []string{"/usr", "/lib", "/lib64", "/bin", "/sbin", "/etc", "/opt", "/proc", "/dev/urandom"}
)

type providerBindingsKey struct{}

func withProviderBindings(ctx context.Context, bindings map[string]string) context.Context {
	if len(bindings) == 0 {
		return ctx
	}
	return context.WithValue(ctx, providerBindingsKey{}, bindings)
}

func providerBindingsFromContext(ctx context.Context) map[string]string {
	m, _ := ctx.Value(providerBindingsKey{}).(map[string]string)
	return m
}

// OpenShellOptions configure an OpenShellBackend.
type OpenShellOptions struct {
	Workspace    string
	Instance     string
	MaxUptime    func() time.Duration
	Poll         time.Duration
	ServicesHost string
	Log          *slog.Logger
}

// OpenShellBackend implements sandbox.Backend against an OpenShell gateway.
type OpenShellBackend struct {
	client       v1.ClientInterface
	workspace    string
	instance     string
	maxUptime    func() time.Duration
	poll         time.Duration
	servicesHost string
	log          *slog.Logger

	mu   sync.Mutex
	live map[string]*openShellInstance
}

// NewOpenShellBackend returns an OpenShellBackend backed by client.
func NewOpenShellBackend(client v1.ClientInterface, opts OpenShellOptions) *OpenShellBackend {
	b := &OpenShellBackend{
		client:       client,
		workspace:    opts.Workspace,
		instance:     opts.Instance,
		maxUptime:    opts.MaxUptime,
		poll:         opts.Poll,
		servicesHost: opts.ServicesHost,
		log:          opts.Log,
		live:         map[string]*openShellInstance{},
	}
	if b.workspace == "" {
		b.workspace = "default"
	}
	if b.poll <= 0 {
		b.poll = defaultPollInterval
	}
	if b.maxUptime == nil {
		b.maxUptime = func() time.Duration { return 0 }
	}
	if b.log == nil {
		b.log = slog.New(slog.DiscardHandler)
	}
	return b
}

type openShellInstance struct {
	name   string
	exited chan struct{}
	detail string
	once   sync.Once
	stop   context.CancelFunc
	done   chan struct{}
}

func (s *openShellInstance) ID() string              { return s.name }
func (s *openShellInstance) Exited() <-chan struct{} { return s.exited }

func (s *openShellInstance) ExitDetail() string {
	select {
	case <-s.exited:
		return s.detail
	default:
		return ""
	}
}

// Acquire creates a sandbox matching spec and waits until it is ready.
func (b *OpenShellBackend) Acquire(ctx context.Context, spec sandbox.Spec) (sandbox.Instance, error) {
	if err := spec.Validate(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(spec.Image) == "" {
		return nil, errors.New("sandbox image is required")
	}
	osSpec, err := b.buildSpec(ctx, spec)
	if err != nil {
		return nil, err
	}
	name, err := sandboxName()
	if err != nil {
		return nil, err
	}
	if _, err := b.client.Sandboxes().Create(ctx, b.workspace, name, osSpec); err != nil {
		return nil, fmt.Errorf("create sandbox %s: %w", name, err)
	}
	if _, err := b.client.Sandboxes().WaitReady(ctx, b.workspace, name); err != nil {
		tail := b.logTail(ctx, name)
		b.remove(ctx, name)
		return nil, fmt.Errorf("sandbox %s not ready: %w%s", name, err, tail)
	}
	lifetime := spec.Lifetime
	if lifetime <= 0 {
		lifetime = b.maxUptime()
	}
	watchCtx, stop := context.WithCancel(context.WithoutCancel(ctx))
	inst := &openShellInstance{
		name:   name,
		exited: make(chan struct{}),
		stop:   stop,
		done:   make(chan struct{}),
	}
	b.mu.Lock()
	b.live[name] = inst
	b.mu.Unlock()
	go b.watch(watchCtx, inst, lifetime)
	b.log.InfoContext(ctx, "sandbox started", "sandbox", name, "task", spec.Task)
	return inst, nil
}

// Release stops watching inst and removes its sandbox from the gateway.
func (b *OpenShellBackend) Release(ctx context.Context, inst sandbox.Instance) (sandbox.WorkspaceResult, error) {
	if inst == nil {
		return sandbox.WorkspaceResult{}, nil
	}
	name := inst.ID()
	b.mu.Lock()
	tracked, ok := b.live[name]
	delete(b.live, name)
	b.mu.Unlock()

	if !ok {
		if oi, isOS := inst.(*openShellInstance); isOS {
			tracked = oi
		}
	}
	if tracked != nil {
		tracked.stop()
		<-tracked.done
	}
	b.remove(ctx, name)
	b.log.InfoContext(ctx, "sandbox released", "sandbox", name)
	return sandbox.WorkspaceResult{}, nil
}

// Sweep removes every sandbox owned by this instance that no live step in this
// process currently owns.
func (b *OpenShellBackend) Sweep(ctx context.Context) error {
	pager, err := b.client.Sandboxes().List(b.workspace, v1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list sandboxes: %w", err)
	}
	all, err := pager.All(ctx)
	if err != nil {
		return fmt.Errorf("list sandboxes: %w", err)
	}
	b.mu.Lock()
	liveNames := make(map[string]bool, len(b.live))
	for name := range b.live {
		liveNames[name] = true
	}
	b.mu.Unlock()

	var errs []error
	for _, sb := range all {
		if sb.Spec.Template == nil || sb.Spec.Template.Labels[InstanceLabel] != b.instance {
			continue
		}
		if liveNames[sb.Name] {
			continue
		}
		b.log.InfoContext(ctx, "removing orphaned sandbox", "sandbox", sb.Name)
		if _, err := b.client.Sandboxes().Delete(ctx, b.workspace, sb.Name); err != nil && !v1.IsNotFound(err) {
			errs = append(errs, fmt.Errorf("remove sandbox %s: %w", sb.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (b *OpenShellBackend) buildSpec(ctx context.Context, spec sandbox.Spec) (*v1.SandboxSpec, error) {
	cmd, mainBinary, err := resolveCommand(spec)
	if err != nil {
		return nil, err
	}
	env := maps.Clone(spec.Env)
	if env == nil {
		env = map[string]string{}
	}
	if spec.Task != "" {
		env["ARCHIE_TASK"] = spec.Task
	}
	if len(spec.ToolSet) > 0 {
		env["ARCHIE_TOOL_SET"] = strings.Join(spec.ToolSet, ",")
	}
	rules := map[string]v1.NetworkPolicyRule{}
	providers, err := b.applyNetworkRules(ctx, spec, mainBinary, rules, env)
	if err != nil {
		return nil, err
	}
	labels := maps.Clone(spec.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[InstanceLabel] = b.instance
	if spec.Task != "" {
		labels[TaskLabel] = spec.Task
	}
	return &v1.SandboxSpec{
		Template: &v1.SandboxTemplate{
			Image:  spec.Image,
			Labels: labels,
		},
		Environment: env,
		Providers:   providers,
		Command:     cmd,
		Policy: &v1.SandboxPolicy{
			Filesystem: &v1.FilesystemPolicy{
				IncludeWorkdir: !spec.Workspace.ReadOnly,
				ReadOnly:       slices.Clone(readOnlyPaths),
				ReadWrite:      slices.Clone(writablePaths),
			},
			NetworkPolicies: rules,
		},
	}, nil
}

func resolveCommand(spec sandbox.Spec) ([]string, string, error) {
	if len(spec.Command) > 0 {
		mainBinary := agentBinary
		if strings.HasPrefix(spec.Command[0], "/") {
			mainBinary = spec.Command[0]
		}
		return slices.Clone(spec.Command), mainBinary, nil
	}
	if spec.Kind == sandbox.WorkloadScript {
		return nil, "", errors.New("script sandbox requires a command")
	}
	return []string{agentBinary, "agent"}, agentBinary, nil
}

func (b *OpenShellBackend) applyNetworkRules(
	ctx context.Context,
	spec sandbox.Spec,
	mainBinary string,
	rules map[string]v1.NetworkPolicyRule,
	env map[string]string,
) ([]string, error) {
	if spec.Network.ToolEndpoint != nil {
		addr, rule, err := b.serviceEndpointRule("archie-tool-endpoint", *spec.Network.ToolEndpoint, mainBinary)
		if err != nil {
			return nil, fmt.Errorf("tool_endpoint: %w", err)
		}
		rules["archie-tool-endpoint"] = rule
		applyToolEndpointEnv(env, addr.url, *spec.Network.ToolEndpoint)
	}
	for _, svc := range spec.Network.Services {
		_, rule, err := b.serviceEndpointRule(svc.Name, svc, mainBinary)
		if err != nil {
			return nil, fmt.Errorf("service %q: %w", svc.Name, err)
		}
		rules["service-"+svc.Name] = rule
	}
	var providers []string
	for _, mp := range spec.Network.ModelProviders {
		name, rule := modelProviderRule(mp, mainBinary)
		rules[name] = rule
		if mp.Gateway != "" {
			providers = append(providers, mp.Gateway)
		}
	}
	credProviders := providerBindingsFromContext(ctx)
	egressProviders, err := applyEgressRules(spec.Network.Egress, credProviders, rules)
	if err != nil {
		return nil, err
	}
	for _, gp := range egressProviders {
		if !slices.Contains(providers, gp) {
			providers = append(providers, gp)
		}
	}
	if err := applyCredentialEnv(spec.Network, env); err != nil {
		return nil, err
	}
	return providers, nil
}

func applyToolEndpointEnv(env map[string]string, reachableURL string, ep sandbox.ServiceEndpoint) {
	env["ARCHIE_TOOL_ENDPOINT_URL"] = reachableURL
	if ep.Token != "" {
		env["ARCHIE_TOOL_ENDPOINT_TOKEN"] = ep.Token
	}
	if len(ep.CAPEM) > 0 {
		env["ARCHIE_TOOL_ENDPOINT_CA_BASE64"] = base64.StdEncoding.EncodeToString(ep.CAPEM)
	}
}

func applyCredentialEnv(netPolicy sandbox.NetworkPolicy, env map[string]string) error {
	for _, c := range netPolicy.Credentials {
		for _, rawHost := range c.Hosts {
			host, _, err := sandbox.ValidateEgressHost(rawHost, 0)
			if err != nil {
				return fmt.Errorf("credential %q: %w", c.Name, err)
			}
			if !networkAllowsHost(netPolicy, host) {
				return fmt.Errorf("credential %q binds to host %q not allowed by egress policy", c.Name, host)
			}
		}
		if c.EnvVar != "" {
			env[c.EnvVar] = c.Placeholder
		}
	}
	return nil
}

func networkAllowsHost(netPolicy sandbox.NetworkPolicy, host string) bool {
	for _, r := range netPolicy.Egress {
		ruleHost, _, err := sandbox.ValidateEgressHost(r.Host, r.Port)
		if err != nil {
			continue
		}
		if ruleHost == host {
			return true
		}
		if suffix, ok := strings.CutPrefix(ruleHost, "*."); ok {
			prefix, matched := strings.CutSuffix(host, "."+suffix)
			if matched && prefix != "" && !strings.Contains(prefix, ".") {
				return true
			}
		}
	}
	for _, m := range netPolicy.ModelProviders {
		if strings.EqualFold(strings.TrimSuffix(m.Host, "."), host) {
			return true
		}
	}
	return false
}

func applyEgressRules(
	egress []sandbox.EgressRule,
	credProviders map[string]string,
	rules map[string]v1.NetworkPolicyRule,
) ([]string, error) {
	var attached []string
	for i, r := range egress {
		ep, gp, err := buildEgressEndpoint(r, credProviders)
		if err != nil {
			return nil, fmt.Errorf("egress[%d]: %w", i, err)
		}
		if gp != "" {
			attached = append(attached, gp)
		}
		ruleName := fmt.Sprintf("egress-%d", i)
		if len(egress) == 1 {
			ruleName = "egress"
		}
		binaries := []v1.PolicyNetworkBinary{{Path: anyBinary}}
		if len(r.Binaries) > 0 {
			binaries = make([]v1.PolicyNetworkBinary, 0, len(r.Binaries))
			for _, bin := range r.Binaries {
				binaries = append(binaries, v1.PolicyNetworkBinary{Path: bin})
			}
		}
		rules[ruleName] = v1.NetworkPolicyRule{
			Name:      ruleName,
			Endpoints: []v1.PolicyNetworkEndpoint{ep},
			Binaries:  binaries,
		}
	}
	return attached, nil
}

func buildEgressEndpoint(r sandbox.EgressRule, credProviders map[string]string) (v1.PolicyNetworkEndpoint, string, error) {
	host, port, err := sandbox.ValidateEgressHost(r.Host, r.Port)
	if err != nil {
		return v1.PolicyNetworkEndpoint{}, "", err
	}
	proto := strings.ToLower(strings.TrimSpace(r.Protocol))
	if proto == "" {
		proto = "rest"
	}
	ep := v1.PolicyNetworkEndpoint{
		Host:              host,
		Port:              uint32(port), //nolint:gosec // G115: validated port 1..65535
		Protocol:          proto,
		AllowEncodedSlash: r.AllowEncodedSlash,
	}
	switch {
	case len(r.Methods) > 0 || len(r.Paths) > 0:
		if proto == "tcp" {
			return v1.PolicyNetworkEndpoint{}, "", errors.New("L7 methods and paths require an HTTP/REST endpoint, not tcp")
		}
		ep.Rules = buildL7Rules(r.Methods, r.Paths)
	case proto == "tcp":
		ep.TLS = v1.NetworkTLSModeSkip
	default:
		ep.Access = v1.NetworkAccessPresetFull
	}
	var attached string
	if gp, ok := credProviders[host]; ok && gp != "" {
		ep.CredentialBinding = &types.NetworkCredentialBinding{Provider: gp}
		attached = gp
	}
	return ep, attached, nil
}

func buildL7Rules(methods, paths []string) []types.L7Rule {
	switch {
	case len(methods) > 0 && len(paths) > 0:
		out := make([]types.L7Rule, 0, len(methods)*len(paths))
		for _, m := range methods {
			for _, p := range paths {
				out = append(out, types.L7Rule{Allow: &types.L7Allow{Method: strings.ToUpper(strings.TrimSpace(m)), Path: p}})
			}
		}
		return out
	case len(methods) > 0:
		out := make([]types.L7Rule, 0, len(methods))
		for _, m := range methods {
			out = append(out, types.L7Rule{Allow: &types.L7Allow{Method: strings.ToUpper(strings.TrimSpace(m))}})
		}
		return out
	default:
		out := make([]types.L7Rule, 0, len(paths))
		for _, p := range paths {
			out = append(out, types.L7Rule{Allow: &types.L7Allow{Path: p}})
		}
		return out
	}
}

func modelProviderRule(p sandbox.ModelProvider, mainBinary string) (string, v1.NetworkPolicyRule) {
	name := "model-" + p.Gateway
	endpoint := v1.PolicyNetworkEndpoint{
		Host:     strings.ToLower(strings.TrimSuffix(p.Host, ".")),
		Port:     uint32(p.Port), //nolint:gosec // G115: validated port 1..65535
		Protocol: "rest",
		Access:   v1.NetworkAccessPresetFull,
	}
	if p.Gateway != "" {
		endpoint.CredentialBinding = &types.NetworkCredentialBinding{Provider: p.Gateway}
	} else {
		name = fmt.Sprintf("model-%s-%d", endpoint.Host, p.Port)
	}
	return name, v1.NetworkPolicyRule{
		Name:      name,
		Endpoints: []v1.PolicyNetworkEndpoint{endpoint},
		Binaries:  []v1.PolicyNetworkBinary{{Path: mainBinary}},
	}
}

type resolvedEndpoint struct {
	url    string
	scheme string
	host   string
	port   int
}

func (b *OpenShellBackend) serviceEndpointRule(name string, ep sandbox.ServiceEndpoint, defaultBinary string) (resolvedEndpoint, v1.NetworkPolicyRule, error) {
	addr, err := b.resolveServiceURL(ep.URL)
	if err != nil {
		return resolvedEndpoint{}, v1.NetworkPolicyRule{}, err
	}
	bin := ep.Binary
	if bin == "" {
		bin = defaultBinary
	}
	policyEp := v1.PolicyNetworkEndpoint{
		Host: addr.host,
		Port: uint32(addr.port), //nolint:gosec // G115: validated port 1..65535
	}
	switch {
	case ep.SkipTLSInspect || (addr.scheme != "http" && addr.scheme != "https"):
		policyEp.Protocol = "tcp"
		policyEp.TLS = v1.NetworkTLSModeSkip
	case addr.scheme == "http":
		policyEp.Protocol = "rest"
		policyEp.TLS = v1.NetworkTLSModeSkip
		policyEp.Access = v1.NetworkAccessPresetFull
	default:
		policyEp.Protocol = "rest"
		policyEp.Access = v1.NetworkAccessPresetFull
	}
	return addr, v1.NetworkPolicyRule{
		Name:      name,
		Endpoints: []v1.PolicyNetworkEndpoint{policyEp},
		Binaries:  []v1.PolicyNetworkBinary{{Path: bin}},
	}, nil
}

func (b *OpenShellBackend) resolveServiceURL(target string) (resolvedEndpoint, error) {
	raw := strings.TrimSpace(target)
	if raw == "" {
		return resolvedEndpoint{}, errors.New("url is required")
	}
	if after, ok := strings.CutPrefix(raw, "dns:///"); ok {
		hostport := after
		host, port, err := b.rewriteHostPort(hostport, 0)
		if err != nil {
			return resolvedEndpoint{}, fmt.Errorf("%q: %w", target, err)
		}
		return resolvedEndpoint{url: net.JoinHostPort(host, strconv.Itoa(port)), host: host, port: port}, nil
	}
	if !strings.Contains(raw, "://") {
		host, port, err := b.rewriteHostPort(raw, 0)
		if err != nil {
			return resolvedEndpoint{}, fmt.Errorf("%q: %w", target, err)
		}
		return resolvedEndpoint{url: net.JoinHostPort(host, strconv.Itoa(port)), host: host, port: port}, nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return resolvedEndpoint{}, fmt.Errorf("%q: invalid URL", target)
	}
	defaultPort := defaultPortForScheme(u.Scheme)
	host, port, err := b.rewriteHostPort(u.Host, defaultPort)
	if err != nil {
		return resolvedEndpoint{}, fmt.Errorf("%q: %w", target, err)
	}
	if u.Port() != "" || defaultPort == 0 {
		u.Host = net.JoinHostPort(host, strconv.Itoa(port))
	} else {
		u.Host = host
	}
	return resolvedEndpoint{url: u.String(), scheme: strings.ToLower(u.Scheme), host: host, port: port}, nil
}

func defaultPortForScheme(scheme string) int {
	switch strings.ToLower(scheme) {
	case "https":
		return 443
	case "http":
		return 80
	default:
		return 0
	}
}

func (b *OpenShellBackend) rewriteHostPort(hostport string, defaultPort int) (string, int, error) {
	host, portText, err := net.SplitHostPort(hostport)
	var port int
	if err != nil {
		if defaultPort == 0 {
			return "", 0, errors.New("want host:port")
		}
		host, port = hostport, defaultPort
	} else {
		port, err = strconv.Atoi(portText)
		if err != nil || port < 1 || port > 65535 {
			return "", 0, errors.New("bad port")
		}
	}
	host = strings.TrimSuffix(strings.TrimSpace(host), ".")
	if ip := net.ParseIP(host); ip != nil || strings.EqualFold(host, "localhost") {
		if b.servicesHost == "" {
			return "", 0, errors.New("addressed by IP or loopback, which sandbox policy cannot admit; set the openshell services host")
		}
		host = b.servicesHost
	}
	return strings.ToLower(host), port, nil
}

func (b *OpenShellBackend) watch(ctx context.Context, inst *openShellInstance, lifetime time.Duration) {
	defer close(inst.done)
	var deadline <-chan time.Time
	if lifetime > 0 {
		timer := time.NewTimer(lifetime)
		defer timer.Stop()
		deadline = timer.C
	}
	ticker := time.NewTicker(b.poll)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-deadline:
			b.log.WarnContext(ctx, "sandbox reached its maximum lifetime", "sandbox", inst.name, "lifetime", lifetime)
			b.remove(ctx, inst.name)
			finishInstance(inst, fmt.Sprintf("killed at its maximum lifetime of %s", lifetime))
			return
		case <-ticker.C:
		}
		sb, err := b.client.Sandboxes().Get(ctx, b.workspace, inst.name)
		if v1.IsNotFound(err) {
			finishInstance(inst, "sandbox was removed")
			return
		}
		if err != nil {
			continue
		}
		if detail, ended := exitDetail(sb); ended {
			finishInstance(inst, detail)
			return
		}
	}
}

func finishInstance(s *openShellInstance, detail string) {
	s.once.Do(func() {
		s.detail = detail
		close(s.exited)
	})
}

func exitDetail(sb *v1.Sandbox) (string, bool) {
	st := sb.Status
	if st.ExitCode == nil && st.Phase != v1.SandboxError && st.Phase != v1.SandboxCompleted && st.Phase != v1.SandboxStopped {
		return "", false
	}
	detail := fmt.Sprintf("sandbox %s", st.Phase)
	if st.ExitCode != nil {
		detail = fmt.Sprintf("exit code %d", *st.ExitCode)
	}
	for _, c := range st.Conditions {
		if c.Type == "Ready" && c.Message != "" {
			detail += ": " + c.Message
			break
		}
	}
	return detail, true
}

func (b *OpenShellBackend) logTail(ctx context.Context, name string) string {
	res, err := b.client.Sandboxes().GetLogs(ctx, b.workspace, name, v1.WithLogLines(15))
	if err != nil {
		b.log.WarnContext(ctx, "read failed sandbox log", "sandbox", name, "err", err)
		return ""
	}
	var out strings.Builder
	for _, l := range res.Lines {
		out.WriteByte('\n')
		out.WriteString(l.Source)
		out.WriteByte(' ')
		out.WriteString(l.Level)
		out.WriteByte(' ')
		out.WriteString(l.Message)
	}
	if out.Len() == 0 {
		return ""
	}
	return "\nsandbox log:" + out.String()
}

func (b *OpenShellBackend) remove(ctx context.Context, name string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), sandboxRemoveTimeout)
	defer cancel()
	if _, err := b.client.Sandboxes().Delete(ctx, b.workspace, name); err != nil && !v1.IsNotFound(err) {
		b.log.WarnContext(ctx, "sandbox remove failed", "sandbox", name, "err", err)
	}
}

func sandboxName() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("name sandbox: %w", err)
	}
	return "archie-" + hex.EncodeToString(b[:]), nil
}
