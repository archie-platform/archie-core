package archied

import (
	"context"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"

	"github.com/archie-platform/archie-core/internal/config"
	"github.com/archie-platform/archie-core/internal/daemon"
	"github.com/archie-platform/archie-core/internal/infrastructure/egress"
	"github.com/archie-platform/archie-core/internal/secret"
	"github.com/archie-platform/archie-core/internal/storage"
)

const modelProxyCAPath = "/opt/archie/egress-ca.pem"

// modelEgress opens native task containers' model sessions on the egress
// proxy. A provider's key is the one its api_key_ref resolves to, carried by
// the session, or the org's credential binding named after the provider for a
// provider that only declares an env var.
type modelEgress struct {
	proxy   *egress.Proxy
	addr    string
	caFile  string
	config  *config.Holder
	secrets *secret.Registry
}

// Open registers the task's session: the providers' hosts with their keys
// substituted, and extra hosts the task's tools may reach.
func (m modelEgress) Open(_ context.Context, token, org string, providers map[string]config.Provider, extra []string) (daemon.ModelSession, error) {
	// Each keyed provider's credential variable: the operator's, or the name
	// derived for a provider that carries only a secret reference.
	keyed := make(map[string]string, len(providers))
	for name, p := range providers {
		if keyEnv := p.KeyEnv(name); keyEnv != "" {
			keyed[name] = keyEnv
		}
	}
	names := slices.Sorted(maps.Keys(keyed))
	if len(names) == 0 && len(extra) == 0 {
		return daemon.ModelSession{}, nil
	}
	bound := m.config.Get().Containers.BoundCredentials(org, names, names)
	secrets := make(map[string]string, len(keyed))
	var (
		subs  []egress.Substitution
		hosts []string
		env   []string
	)
	for _, name := range names {
		p := providers[name]
		host, err := egress.ProviderHost(p.Class, p.BaseURL)
		if err != nil {
			return daemon.ModelSession{}, fmt.Errorf("provider %q: %w", name, err)
		}
		key, err := m.providerKey(name, p, org, bound)
		if err != nil {
			return daemon.ModelSession{}, err
		}
		if key != "" {
			secrets[name] = key
		}
		subs = append(subs, egress.Substitution{Service: name, Host: host})
		hosts = append(hosts, host)
		env = append(env, keyed[name]+"="+egress.SentinelFor(name))
	}
	allow := slices.Clone(hosts)
	for _, entry := range extra {
		host, port, err := config.EgressHost(entry)
		if err != nil {
			return daemon.ModelSession{}, err
		}
		allow = append(allow, net.JoinHostPort(host, strconv.Itoa(port)))
	}
	if _, err := m.proxy.Register(egress.SessionOptions{Token: token, Allow: allow, Substitutions: subs, Secrets: secrets}); err != nil {
		return daemon.ModelSession{}, err
	}
	env = append(env, egress.ProxyEnv(token, modelProxyCAPath)...)
	return daemon.ModelSession{
		Env:    append(env, egress.ModelProxyEnvFor(m.addr, token, hosts, modelProxyCAPath)...),
		Mounts: []storage.Mount{{Type: storage.MountTypeBind, Source: m.caFile, Destination: modelProxyCAPath, Shared: true}},
	}, nil
}

// providerKey is the key this session carries for p: its secret reference
// resolved. A provider with no reference keeps the org's binding path, which
// the proxy resolves when a request arrives, so its key stays only there.
func (m modelEgress) providerKey(name string, p config.Provider, org string, bound map[string]config.CredentialBinding) (string, error) {
	if p.APIKey == (config.SecretRef{}) {
		if _, ok := bound[name]; !ok {
			return "", fmt.Errorf("provider %q has no credential binding named %q in org %s", name, name, org)
		}
		return "", nil
	}
	return resolveKeyRef(m.secrets, name, p)
}

// resolveKeyRef resolves p's api_key_ref to its key.
func resolveKeyRef(secrets *secret.Registry, name string, p config.Provider) (string, error) {
	if secrets == nil {
		return "", fmt.Errorf("provider %q: no secret engine is available to resolve its api_key_ref", name)
	}
	value, err := secrets.Resolve(p.APIKey)
	if err != nil {
		return "", fmt.Errorf("provider %q: resolve api_key_ref: %w", name, err)
	}
	if value = strings.TrimSpace(value); value == "" {
		return "", fmt.Errorf("provider %q: api_key_ref resolved empty", name)
	}
	return value, nil
}

func (m modelEgress) Close(_ context.Context, token string) { m.proxy.Revoke(token) }
