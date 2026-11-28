package governance

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"golang.org/x/oauth2"
)

// oidcCallbackPath must match the redirect URI registered at the provider:
// the provider returns the browser to the path it was given.
const oidcCallbackPath = "/oauth2/callback"

// oidcBackchannelLogoutPath receives OIDC Back-Channel Logout 1.0 notifications.
const oidcBackchannelLogoutPath = "/oauth2/backchannel-logout"

const backchannelLogoutEvent = "http://schemas.openid.net/event/backchannel-logout"

type oidcConfigSource interface {
	AuthenticationSettings(ctx context.Context) (AuthenticationSettings, error)
	oidcClientSecret(ctx context.Context) (string, error)
}

// oidcLogin runs the browser sign-in against the provider the authentication
// settings name. It keeps the provider's discovery and signing-key cache
// until the settings change, so a change applies without a restart.
type oidcLogin struct {
	mu       sync.Mutex
	current  AuthenticationSettings
	provider *oidcProvider
}

// flow returns the authorisation code flow for the saved settings, or
// ErrNoCredential when no provider is configured.
func (o *oidcLogin) flow(ctx context.Context, settings oidcConfigSource) (*oidcFlow, error) {
	value, err := settings.AuthenticationSettings(ctx)
	if err != nil {
		return nil, err
	}
	if value.PublicURL == "" || value.OIDCIssuer == "" {
		return nil, ErrNoCredential
	}
	secret, err := settings.oidcClientSecret(ctx)
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.provider == nil || o.current.OIDCIssuer != value.OIDCIssuer || o.current.OIDCAudience != value.OIDCAudience {
		provider, err := newOIDCProvider(value.OIDCIssuer, value.OIDCAudience)
		if err != nil {
			return nil, err
		}
		o.provider, o.current = provider, value
	}
	return newOIDCFlow(o.provider, value.OIDCClientID, secret, value.PublicURL+oidcCallbackPath, value.OIDCGroupsClaim)
}

// oidcProvider discovers the identity provider on first use and keeps the
// result. A provider that is down does not stop the binary: discovery is
// retried on the next sign-in.
type oidcProvider struct {
	issuer   string
	audience string

	mu         sync.Mutex
	discovered *gooidc.Provider
}

func newOIDCProvider(issuer, audience string) (*oidcProvider, error) {
	issuer, audience = strings.TrimSpace(issuer), strings.TrimSpace(audience)
	if issuer == "" {
		return nil, fmt.Errorf("oidc: issuer is required")
	}
	// Without an audience a token the provider minted for a different
	// service would authenticate here.
	if audience == "" {
		return nil, fmt.Errorf("oidc: audience is required")
	}
	return &oidcProvider{issuer: issuer, audience: audience}, nil
}

func (p *oidcProvider) get(ctx context.Context) (*gooidc.Provider, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.discovered != nil {
		return p.discovered, nil
	}
	discovered, err := gooidc.NewProvider(ctx, p.issuer)
	if err != nil {
		return nil, fmt.Errorf("%w: discover %q: %w", ErrProviderUnavailable, p.issuer, err)
	}
	p.discovered = discovered
	return discovered, nil
}

// oidcFlow runs the authorisation code flow with PKCE and optional confidential
// client authentication. Discovery, the code exchange, PKCE and token verification
// are the libraries'.
type oidcFlow struct {
	provider     *oidcProvider
	clientID     string
	clientSecret string
	redirectURL  string
	groupsClaim  string
}

func newOIDCFlow(provider *oidcProvider, clientID, clientSecret, redirectURL, groupsClaim string) (*oidcFlow, error) {
	if strings.TrimSpace(clientID) == "" {
		return nil, fmt.Errorf("oidc: client id is required for the browser flow")
	}
	return &oidcFlow{
		provider:     provider,
		clientID:     clientID,
		clientSecret: clientSecret,
		redirectURL:  redirectURL,
		groupsClaim:  strings.TrimSpace(groupsClaim),
	}, nil
}

func (f *oidcFlow) oauth(ctx context.Context) (oauth2.Config, error) {
	discovered, err := f.provider.get(ctx)
	if err != nil {
		return oauth2.Config{}, err
	}
	return oauth2.Config{
		ClientID:     f.clientID,
		ClientSecret: f.clientSecret,
		Endpoint:     discovered.Endpoint(),
		RedirectURL:  f.redirectURL,
		// openid makes the provider return a subject at all; profile and
		// email make a name available for display.
		Scopes: []string{gooidc.ScopeOpenID, "profile", "email"},
	}, nil
}

// AuthCodeURL returns the provider URL to send a browser to, with the
// audience requested, and the PKCE verifier.
func (f *oidcFlow) AuthCodeURL(ctx context.Context, state string) (string, string, error) {
	config, err := f.oauth(ctx)
	if err != nil {
		return "", "", err
	}
	codeVerifier := oauth2.GenerateVerifier()
	url := config.AuthCodeURL(state,
		oauth2.S256ChallengeOption(codeVerifier),
		oauth2.SetAuthURLParam("nonce", oauth2.S256ChallengeFromVerifier(codeVerifier)),
		oauth2.SetAuthURLParam("audience", f.provider.audience),
	)
	return url, codeVerifier, nil
}

// Exchange trades the code for the provider's tokens, verifies the ID token
// against the browser client and binds its nonce to the PKCE verifier. An
// access token is not proof of a browser sign-in.
func (f *oidcFlow) Exchange(ctx context.Context, code, codeVerifier string) (ProviderSession, error) {
	config, err := f.oauth(ctx)
	if err != nil {
		return ProviderSession{}, err
	}
	token, err := config.Exchange(ctx, strings.TrimSpace(code), oauth2.VerifierOption(codeVerifier))
	if err != nil {
		return ProviderSession{}, fmt.Errorf("%w: exchange code: %w", ErrCredentialRejected, err)
	}
	rawIDToken, ok := token.Extra("id_token").(string)
	if !ok || rawIDToken == "" {
		return ProviderSession{}, fmt.Errorf("%w: provider returned no ID token", ErrCredentialRejected)
	}
	discovered, err := f.provider.get(ctx)
	if err != nil {
		return ProviderSession{}, err
	}
	verified, err := discovered.Verifier(&gooidc.Config{ClientID: f.clientID}).Verify(ctx, rawIDToken)
	if err != nil {
		return ProviderSession{}, fmt.Errorf("%w: verify ID token: %w", ErrCredentialRejected, err)
	}
	if verified.Nonce != oauth2.S256ChallengeFromVerifier(codeVerifier) {
		return ProviderSession{}, fmt.Errorf("%w: ID token nonce mismatch", ErrCredentialRejected)
	}
	credential, err := credentialOf(verified, f.groupsClaim)
	if err != nil {
		return ProviderSession{}, err
	}
	expires := token.Expiry
	if credential.Expires.Before(expires) || expires.IsZero() {
		expires = credential.Expires
	}
	return ProviderSession{Credential: credential, Token: rawIDToken, Expires: expires}, nil
}

// VerifyLogoutToken validates an OIDC Back-Channel Logout 1.0 JWT and returns
// the provider subject whose sessions must be revoked.
func (f *oidcFlow) VerifyLogoutToken(ctx context.Context, rawToken string) (Subject, error) {
	rawToken = strings.TrimSpace(rawToken)
	if rawToken == "" {
		return Subject{}, fmt.Errorf("%w: logout_token is required", ErrCredentialRejected)
	}
	discovered, err := f.provider.get(ctx)
	if err != nil {
		return Subject{}, err
	}
	// Back-channel logout tokens may omit exp per OIDC Back-Channel Logout 1.0 §2.4.
	verified, err := discovered.Verifier(&gooidc.Config{ClientID: f.clientID, SkipExpiryCheck: true}).Verify(ctx, rawToken)
	if err != nil {
		return Subject{}, fmt.Errorf("%w: verify logout token: %w", ErrCredentialRejected, err)
	}
	if !verified.Expiry.IsZero() && !time.Now().Before(verified.Expiry) {
		return Subject{}, fmt.Errorf("%w: logout token expired", ErrCredentialRejected)
	}
	var claims struct {
		Subject string         `json:"sub"`
		Nonce   string         `json:"nonce"`
		Events  map[string]any `json:"events"`
	}
	if err := verified.Claims(&claims); err != nil {
		return Subject{}, fmt.Errorf("%w: decode logout token claims: %w", ErrCredentialRejected, err)
	}
	if claims.Nonce != "" {
		return Subject{}, fmt.Errorf("%w: logout token must not contain nonce", ErrCredentialRejected)
	}
	if _, ok := claims.Events[backchannelLogoutEvent]; !ok {
		return Subject{}, fmt.Errorf("%w: logout token missing backchannel-logout event", ErrCredentialRejected)
	}
	sub := strings.TrimSpace(claims.Subject)
	if sub == "" {
		return Subject{}, fmt.Errorf("%w: logout token missing sub", ErrCredentialRejected)
	}
	return Subject{Issuer: verified.Issuer, Subject: sub}, nil
}

// credentialOf reads what a verified token proved. Claims are read only after
// verification: an unverified token selects nothing.
func credentialOf(token *gooidc.IDToken, groupsClaim string) (Credential, error) {
	var claims struct {
		Subject  string   `json:"sub"`
		ClientID string   `json:"client_id"`
		Scope    string   `json:"scope"`
		Scopes   []string `json:"scp"`
		Email    string   `json:"email"`
		Verified bool     `json:"email_verified"`
	}
	if err := token.Claims(&claims); err != nil {
		return Credential{}, fmt.Errorf("%w: decode token claims: %w", ErrCredentialRejected, err)
	}
	subject := Subject{Issuer: token.Issuer, Subject: strings.TrimSpace(claims.Subject)}
	if subject.Subject == "" {
		subject.Subject = strings.TrimSpace(claims.ClientID)
	}
	if subject.Subject == "" {
		return Credential{}, fmt.Errorf("%w: token asserts neither sub nor client_id", ErrCredentialRejected)
	}
	email := ""
	if claims.Verified {
		email = strings.TrimSpace(claims.Email)
	}
	scopes := claims.Scopes
	if len(scopes) == 0 {
		scopes = strings.Fields(claims.Scope)
	}
	var groups []string
	if name := strings.TrimSpace(groupsClaim); name != "" {
		var raw map[string]any
		if err := token.Claims(&raw); err == nil {
			groups = extractGroupsClaim(raw, name)
		}
	}
	return Credential{Subject: subject, Email: email, Scopes: scopes, Groups: groups, Expires: token.Expiry}, nil
}

// extractGroupsClaim reads string or string-slice group claims from raw token claims.
func extractGroupsClaim(raw map[string]any, claim string) []string {
	if raw == nil || claim == "" {
		return nil
	}
	val, ok := raw[claim]
	if !ok || val == nil {
		return nil
	}
	var out []string
	switch v := val.(type) {
	case string:
		if s := strings.TrimSpace(v); s != "" {
			out = append(out, s)
		}
	case []string:
		for _, item := range v {
			if s := strings.TrimSpace(item); s != "" {
				out = append(out, s)
			}
		}
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok {
				if trimmed := strings.TrimSpace(s); trimmed != "" {
					out = append(out, trimmed)
				}
			}
		}
	}
	return out
}

// mapGroupsToRole selects the highest-privilege mapped role among groups.
func mapGroupsToRole(groups []string, roleMap map[string]Role) (Role, bool) {
	if len(groups) == 0 || len(roleMap) == 0 {
		return "", false
	}
	var (
		best    Role
		matched bool
	)
	for _, g := range groups {
		role, ok := roleMap[g]
		if !ok {
			role, ok = roleMap[strings.TrimSpace(g)]
		}
		if !ok || role == "" || role == RoleWorkload || role.Validate() != nil {
			continue
		}
		if !matched || roleRank(role) > roleRank(best) || (roleRank(role) == roleRank(best) && role < best) {
			best = role
			matched = true
		}
	}
	return best, matched
}

func roleRank(r Role) int {
	switch r {
	case RoleOwner:
		return 4
	case RoleAdmin:
		return 3
	case RoleDeveloper:
		return 2
	case RoleViewer:
		return 1
	default:
		return 0
	}
}
