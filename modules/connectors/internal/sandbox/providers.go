package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	v1 "github.com/ai-openshell/sdk-go/openshell/v1"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/sandbox"
)

const (
	providerDeleteAttempts = 5
	providerDeleteWait     = 2 * time.Second
	providerCloseTimeout   = time.Minute
)

var nonNameChars = regexp.MustCompile(`[^a-z0-9]+`)

// CredentialResolver resolves secrets from core's sealed store without exposing
// them to sandboxes or packages.
type CredentialResolver interface {
	BearerTokenByID(ctx context.Context, orgID string, id uuid.UUID) (string, error)
	BearerTokenByName(ctx context.Context, orgID, name string) (string, error)
}

// ProviderManager registers short-lived OpenShell gateway providers for model
// providers and credential placeholders so real keys stay in the gateway and
// never enter a sandbox.
type ProviderManager struct {
	client    v1.ProviderInterface
	workspace string
	instance  string
	creds     CredentialResolver
	log       *slog.Logger

	mu    sync.Mutex
	owned map[string][]string // ownerKey -> gateway provider names
}

// NewProviderManager constructs a ProviderManager over client.
func NewProviderManager(client v1.ProviderInterface, workspace, instance string, creds CredentialResolver, log *slog.Logger) *ProviderManager {
	if workspace == "" {
		workspace = "default"
	}
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &ProviderManager{
		client:    client,
		workspace: workspace,
		instance:  instance,
		creds:     creds,
		log:       log,
		owned:     map[string][]string{},
	}
}

// OpenModelProviders registers gateway providers for each keyed model endpoint
// and returns the sandbox.ModelProvider descriptors bound to ownerKey.
func (m *ProviderManager) OpenModelProviders(ctx context.Context, ownerKey, orgID string, endpoints []sandbox.ModelEndpoint) ([]sandbox.ModelProvider, error) {
	if len(endpoints) == 0 {
		return nil, nil
	}
	out := make([]sandbox.ModelProvider, 0, len(endpoints))
	for _, ep := range endpoints {
		mp, err := m.openModelProvider(ctx, ownerKey, orgID, ep)
		if err != nil {
			m.Close(ctx, ownerKey)
			return nil, err
		}
		out = append(out, mp)
	}
	return out, nil
}

func (m *ProviderManager) openModelProvider(ctx context.Context, ownerKey, orgID string, ep sandbox.ModelEndpoint) (sandbox.ModelProvider, error) {
	host, port, err := ProviderEndpoint(ep.Class, ep.BaseURL)
	if err != nil {
		return sandbox.ModelProvider{}, fmt.Errorf("model provider %q: %w", ep.Name, err)
	}
	key, err := m.resolveEndpointKey(ctx, orgID, ep)
	if err != nil {
		return sandbox.ModelProvider{}, fmt.Errorf("model provider %q: %w", ep.Name, err)
	}
	if key == "" {
		return sandbox.ModelProvider{Name: ep.Name, Host: host, Port: port}, nil
	}
	keyEnv := classKeyEnv(ep.Class)
	profile, err := m.ensureProfile(ctx, keyEnv, ep.Class)
	if err != nil {
		return sandbox.ModelProvider{}, fmt.Errorf("model provider %q: %w", ep.Name, err)
	}
	gateway, err := m.providerName()
	if err != nil {
		return sandbox.ModelProvider{}, err
	}
	m.own(ownerKey, gateway)
	if _, err := m.client.Create(ctx, m.workspace, &v1.Provider{
		Name:   gateway,
		Type:   profile,
		Labels: map[string]string{InstanceLabel: m.instance},
		Spec:   v1.ProviderSpec{Credentials: map[string]string{keyEnv: key}},
	}); err != nil {
		return sandbox.ModelProvider{}, fmt.Errorf("model provider %q: create gateway provider: %w", ep.Name, err)
	}
	return sandbox.ModelProvider{Name: ep.Name, Gateway: gateway, Host: host, Port: port}, nil
}

func (m *ProviderManager) resolveEndpointKey(ctx context.Context, orgID string, ep sandbox.ModelEndpoint) (string, error) {
	if ep.CredentialID == uuid.Nil && ep.CredentialName == "" {
		return "", nil
	}
	if m.creds == nil {
		return "", errors.New("no credential resolver is configured")
	}
	var (
		key string
		err error
	)
	if ep.CredentialID != uuid.Nil {
		key, err = m.creds.BearerTokenByID(ctx, orgID, ep.CredentialID)
	} else {
		key, err = m.creds.BearerTokenByName(ctx, orgID, ep.CredentialName)
	}
	if err != nil {
		return "", err
	}
	key = strings.TrimSpace(key)
	if key == "" {
		return "", errors.New("credential resolved empty")
	}
	return key, nil
}

// OpenCredentials resolves each requested credential from core's sealed store,
// registers a gateway provider holding the real token, and returns placeholder
// CredentialBindings plus a host->gatewayProvider map for NetworkPolicyRules.
func (m *ProviderManager) OpenCredentials(
	ctx context.Context,
	ownerKey, orgID string,
	reqs []sandbox.CredentialRequest,
) ([]sandbox.CredentialBinding, map[string]string, error) {
	if len(reqs) == 0 {
		return nil, nil, nil
	}
	if m.creds == nil {
		return nil, nil, errors.New("credential bindings require a sealed credential resolver")
	}
	bindings := make([]sandbox.CredentialBinding, 0, len(reqs))
	hostProviders := make(map[string]string, len(reqs))
	for _, req := range reqs {
		binding, gw, err := m.openCredential(ctx, ownerKey, orgID, req)
		if err != nil {
			m.Close(ctx, ownerKey)
			return nil, nil, err
		}
		bindings = append(bindings, binding)
		for _, rawHost := range req.Hosts {
			h, _, err := sandbox.ValidateEgressHost(rawHost, 0)
			if err == nil {
				hostProviders[h] = gw
			}
		}
	}
	return bindings, hostProviders, nil
}

func (m *ProviderManager) openCredential(ctx context.Context, ownerKey, orgID string, req sandbox.CredentialRequest) (sandbox.CredentialBinding, string, error) {
	secret, err := m.creds.BearerTokenByName(ctx, orgID, req.Name)
	if err != nil {
		return sandbox.CredentialBinding{}, "", fmt.Errorf("credential %q: %w", req.Name, err)
	}
	if strings.TrimSpace(secret) == "" {
		return sandbox.CredentialBinding{}, "", fmt.Errorf("credential %q resolved empty", req.Name)
	}
	envVar := strings.TrimSpace(req.EnvVar)
	if envVar == "" {
		envVar = "ARCHIE_CRED_" + strings.ToUpper(nonNameChars.ReplaceAllString(req.Name, "_"))
	}
	profile, err := m.ensureProfile(ctx, envVar, "")
	if err != nil {
		return sandbox.CredentialBinding{}, "", fmt.Errorf("credential %q: %w", req.Name, err)
	}
	gw, err := m.providerName()
	if err != nil {
		return sandbox.CredentialBinding{}, "", err
	}
	placeholder, err := randomPlaceholder()
	if err != nil {
		return sandbox.CredentialBinding{}, "", err
	}
	m.own(ownerKey, gw)
	if _, err := m.client.Create(ctx, m.workspace, &v1.Provider{
		Name:   gw,
		Type:   profile,
		Labels: map[string]string{InstanceLabel: m.instance},
		Spec:   v1.ProviderSpec{Credentials: map[string]string{envVar: secret}},
	}); err != nil {
		return sandbox.CredentialBinding{}, "", fmt.Errorf("credential %q: create gateway provider: %w", req.Name, err)
	}
	return sandbox.CredentialBinding{
		Name:        req.Name,
		EnvVar:      envVar,
		Placeholder: placeholder,
		Hosts:       req.Hosts,
	}, gw, nil
}

var keyHeaders = map[string]string{
	"anthropic":           "x-api-key",
	"gemini":              "x-goog-api-key",
	"gemini-interactions": "x-goog-api-key",
}

func classKeyEnv(class string) string {
	switch class {
	case "anthropic":
		return "ANTHROPIC_API_KEY"
	case "gemini", "gemini-interactions":
		return "GEMINI_API_KEY"
	case "cohere":
		return "COHERE_API_KEY"
	case "deepseek":
		return "DEEPSEEK_API_KEY"
	case "groq":
		return "GROQ_API_KEY"
	case "mistral":
		return "MISTRAL_API_KEY"
	case "perplexity":
		return "PERPLEXITY_API_KEY"
	case "xai":
		return "XAI_API_KEY"
	case "togetherai":
		return "TOGETHER_API_KEY"
	default:
		return "OPENAI_API_KEY"
	}
}

func (m *ProviderManager) ensureProfile(ctx context.Context, keyEnv, class string) (string, error) {
	cred := v1.ProfileCredential{Name: "api_key", EnvVars: []string{keyEnv}, Required: true, Secret: true}
	id := "archie-" + strings.ReplaceAll(strings.ToLower(keyEnv), "_", "-")
	if header, ok := keyHeaders[class]; ok {
		cred.AuthStyle, cred.HeaderName = "header", header
		id += "-" + header
	}
	profiles := m.client.Profiles()
	if _, err := profiles.Get(ctx, "", id); err == nil {
		return id, nil
	} else if !v1.IsNotFound(err) {
		return "", fmt.Errorf("look up gateway profile %s: %w", id, err)
	}
	res, err := profiles.Import(ctx, "", []v1.ProfileImportItem{{
		Source: "archie",
		Profile: v1.ProviderProfile{
			ID:               id,
			DisplayName:      keyEnv,
			Category:         v1.ProfileCategoryInference,
			InferenceCapable: true,
			Credentials:      []v1.ProfileCredential{cred},
		},
	}})
	if err == nil && res.Imported {
		return id, nil
	}
	if _, getErr := profiles.Get(ctx, "", id); getErr == nil {
		return id, nil
	}
	if err != nil {
		return "", fmt.Errorf("import gateway profile %s: %w", id, err)
	}
	return "", fmt.Errorf("import gateway profile %s: rejected: %+v", id, res.Diagnostics)
}

func (m *ProviderManager) providerName() (string, error) {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("name gateway provider: %w", err)
	}
	instance := strings.Trim(nonNameChars.ReplaceAllString(strings.ToLower(m.instance), "-"), "-")
	if instance == "" {
		instance = "archie"
	}
	return "archie-" + instance + "-" + hex.EncodeToString(b[:]), nil
}

func randomPlaceholder() (string, error) {
	var b [12]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate credential placeholder: %w", err)
	}
	return "archie-ph-" + hex.EncodeToString(b[:]), nil
}

func (m *ProviderManager) own(ownerKey, gateway string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.owned[ownerKey] = append(m.owned[ownerKey], gateway)
}

// Close deletes every gateway provider created for ownerKey.
func (m *ProviderManager) Close(ctx context.Context, ownerKey string) {
	m.mu.Lock()
	names := m.owned[ownerKey]
	delete(m.owned, ownerKey)
	m.mu.Unlock()
	if len(names) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), providerCloseTimeout)
	defer cancel()
	for _, name := range names {
		if err := m.deleteProvider(ctx, name); err != nil {
			m.log.ErrorContext(ctx, "openshell: gateway provider not deleted", "provider", name, "err", err)
		}
	}
}

// Sweep deletes any gateway provider owned by this instance that no live
// sandbox currently owns.
func (m *ProviderManager) Sweep(ctx context.Context) error {
	all, err := m.client.ListAll(ctx, m.workspace)
	if err != nil {
		return fmt.Errorf("list gateway providers: %w", err)
	}
	m.mu.Lock()
	active := map[string]bool{}
	for _, names := range m.owned {
		for _, name := range names {
			active[name] = true
		}
	}
	m.mu.Unlock()

	var errs []error
	for _, p := range all {
		if p.Labels[InstanceLabel] != m.instance || active[p.Name] {
			continue
		}
		m.log.InfoContext(ctx, "removing orphaned gateway provider", "provider", p.Name)
		if err := m.deleteProvider(ctx, p.Name); err != nil {
			errs = append(errs, fmt.Errorf("remove gateway provider %s: %w", p.Name, err))
		}
	}
	return errors.Join(errs...)
}

func (m *ProviderManager) deleteProvider(ctx context.Context, name string) error {
	var err error
	for attempt := range providerDeleteAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(providerDeleteWait):
			}
		}
		_, err = m.client.Delete(ctx, m.workspace, name, v1.DeleteOptions{AllowMissing: true})
		if err == nil || !v1.IsConflict(err) {
			return err
		}
	}
	return err
}

// ProviderEndpoint resolves the host and port for a model provider class and
// optional baseURL override.
func ProviderEndpoint(class, baseURL string) (string, int, error) {
	if baseURL == "" {
		baseURL = classBaseURL[class]
	}
	if baseURL == "" {
		return "", 0, fmt.Errorf("provider class %q needs a base_url", class)
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Hostname() == "" {
		return "", 0, fmt.Errorf("provider base_url %q has no host", baseURL)
	}
	port := 443
	if u.Scheme == "http" {
		port = 80
	}
	if p := u.Port(); p != "" {
		if port, err = strconv.Atoi(p); err != nil {
			return "", 0, fmt.Errorf("provider base_url %q has a bad port: %w", baseURL, err)
		}
	}
	return strings.TrimSuffix(strings.ToLower(u.Hostname()), "."), port, nil
}

var classBaseURL = map[string]string{
	"openai":              "https://api.openai.com",
	"openaiobject":        "https://api.openai.com",
	"anthropic":           "https://api.anthropic.com",
	"cohere":              "https://api.cohere.com",
	"deepseek":            "https://api.deepseek.com",
	"gemini":              "https://generativelanguage.googleapis.com",
	"gemini-interactions": "https://generativelanguage.googleapis.com",
	"groq":                "https://api.groq.com",
	"minimax":             "https://api.minimax.io",
	"mistral":             "https://api.mistral.ai",
	"perplexity":          "https://api.perplexity.ai",
	"xai":                 "https://api.x.ai",
	"togetherai":          "https://api.together.xyz",
}
