package archieui

import (
	"context"
	"sync"

	"github.com/archie-platform/archie-core/internal/domain/identity"
	"github.com/archie-platform/archie-core/internal/infrastructure/oidc"
)

// accountOIDC reloads browser-managed provider settings without restarting UI.
// The provider retains its discovery and signing-key cache until settings change.
type accountOIDC struct {
	fallbackFlow     identity.LoginFlow
	fallbackProvider *oidc.Provider
	settings         identity.AuthenticationSettingsStore
	subjects         identity.SubjectResolver
	fallback         identity.AuthenticationSettings
	mu               sync.Mutex
	current          identity.AuthenticationSettings
	provider         *oidc.Provider
}

func (a *accountOIDC) flow(ctx context.Context) (identity.LoginFlow, *oidc.Verifier, error) {
	settings, err := a.settings.AuthenticationSettings(ctx)
	if err != nil {
		return nil, nil, err
	}
	if settings.PublicURL == "" {
		settings = a.fallback
		if a.fallbackFlow != nil {
			return a.fallbackFlow, oidc.NewVerifierForAudience(a.fallbackProvider, a.fallback.OIDCClientID), nil
		}
	}
	if settings.OIDCIssuer == "" {
		return nil, nil, identity.ErrNoCredential
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.provider == nil || a.current != settings {
		provider, err := oidc.NewProvider(oidc.Config{Issuer: settings.OIDCIssuer, Audience: settings.OIDCAudience})
		if err != nil {
			return nil, nil, err
		}
		a.provider, a.current = provider, settings
	}
	flow, err := oidc.NewFlow(a.provider, settings.OIDCClientID, "", settings.PublicURL+"/oauth2/callback")
	return flow, oidc.NewVerifierForAudience(a.provider, settings.OIDCClientID), err
}

func (a *accountOIDC) AuthenticateBrowser(ctx context.Context, credential string) (identity.Identity, error) {
	_, verifier, err := a.flow(ctx)
	if err != nil {
		return identity.Identity{}, err
	}
	value, _, err := identity.Authenticate(ctx, a.subjects, verifier, credential)
	return value, err
}

func (a *accountOIDC) AuthCodeURL(ctx context.Context, state string) (string, string, error) {
	flow, _, err := a.flow(ctx)
	if err != nil {
		return "", "", err
	}
	return flow.AuthCodeURL(ctx, state)
}

func (a *accountOIDC) Exchange(ctx context.Context, code, verifier string) (identity.ProviderSession, error) {
	flow, _, err := a.flow(ctx)
	if err != nil {
		return identity.ProviderSession{}, err
	}
	return flow.Exchange(ctx, code, verifier)
}

func (a *accountOIDC) Authenticate(ctx context.Context, credential string) (identity.Identity, error) {
	if subject, ok := identity.PersonalTokenSubject(credential); ok {
		return identity.Resolve(ctx, a.subjects, identity.Credential{Subject: subject})
	}
	if _, _, err := a.flow(ctx); err != nil {
		return identity.Identity{}, err
	}
	a.mu.Lock()
	provider := a.provider
	if provider == nil {
		provider = a.fallbackProvider
	}
	a.mu.Unlock()
	value, _, err := identity.Authenticate(ctx, a.subjects, oidc.NewVerifier(provider), credential)
	return value, err
}
