package governance

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	json "encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"filippo.io/age"
	gooidc "github.com/coreos/go-oidc/v3/oidc"
	"github.com/go-jose/go-jose/v4"
	"github.com/golang-jwt/jwt/v5"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/governance/internal/store"
)

// TestEnterpriseOIDCConfigValidation guards the configuration boundary for
// confidential OIDC, group-to-role mapping, SSO-only mode, and session timeouts.
func TestEnterpriseOIDCConfigValidation(t *testing.T) {
	base := func() AuthenticationSettings {
		return AuthenticationSettings{
			PublicURL:    "https://archie.example",
			OIDCIssuer:   "https://idp.example",
			OIDCAudience: "archie",
			OIDCClientID: "archie-web",
		}
	}
	tests := []struct {
		name string
		edit func(*AuthenticationSettings)
		want bool
	}{
		{
			name: "valid confidential OIDC with group role map and timeouts",
			edit: func(s *AuthenticationSettings) {
				s.OIDCClientSecret = "test-client-secret-value" //nolint:gosec // test fixture
				s.OIDCGroupsClaim = "groups"
				s.OIDCRoleMap = map[string]Role{"sec-owners": RoleOwner, "ops": RoleAdmin}
				s.SSOOnly = true
				s.SessionIdleTimeoutS = 900
				s.SessionMaxLifetimeS = 28800
			},
			want: true,
		},
		{
			name: "whitespace-only client secret is refused",
			edit: func(s *AuthenticationSettings) { s.OIDCClientSecret = "   " },
			want: false,
		},
		{
			name: "client secret without OIDC issuer is refused",
			edit: func(s *AuthenticationSettings) {
				*s = AuthenticationSettings{
					PublicURL:        "https://archie.example",
					OIDCClientSecret: "test-client-secret-value", //nolint:gosec // test fixture
				}
			},
			want: false,
		},
		{
			name: "sso_only without OIDC issuer is refused",
			edit: func(s *AuthenticationSettings) {
				*s = AuthenticationSettings{PublicURL: "https://archie.example", SSOOnly: true}
			},
			want: false,
		},
		{
			name: "role map without groups claim is refused",
			edit: func(s *AuthenticationSettings) {
				s.OIDCRoleMap = map[string]Role{"ops": RoleAdmin}
			},
			want: false,
		},
		{
			name: "role map with blank group name is refused",
			edit: func(s *AuthenticationSettings) {
				s.OIDCGroupsClaim = "groups"
				s.OIDCRoleMap = map[string]Role{"  ": RoleAdmin}
			},
			want: false,
		},
		{
			name: "role map assigning workload role is refused",
			edit: func(s *AuthenticationSettings) {
				s.OIDCGroupsClaim = "groups"
				s.OIDCRoleMap = map[string]Role{"workers": RoleWorkload}
			},
			want: false,
		},
		{
			name: "role map assigning invalid role is refused",
			edit: func(s *AuthenticationSettings) {
				s.OIDCGroupsClaim = "groups"
				s.OIDCRoleMap = map[string]Role{"ops": Role("Not A Role!")}
			},
			want: false,
		},
		{
			name: "negative idle timeout is refused",
			edit: func(s *AuthenticationSettings) { s.SessionIdleTimeoutS = -1 },
			want: false,
		},
		{
			name: "negative max lifetime is refused",
			edit: func(s *AuthenticationSettings) { s.SessionMaxLifetimeS = -60 },
			want: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := base()
			tt.edit(&s)
			err := s.Validate()
			if (err == nil) != tt.want {
				t.Fatalf("Validate() err = %v, want valid=%v", err, tt.want)
			}
		})
	}
}

type fakeSyncer struct {
	org       OrgID
	members   []Membership
	err       error
	ensureErr error
}

func (f *fakeSyncer) OrgForIdentity(context.Context, IdentityID) (OrgID, error) {
	if f.err != nil {
		return "", f.err
	}
	return f.org, nil
}

func (f *fakeSyncer) EnsureMembership(_ context.Context, m Membership) error {
	if f.ensureErr != nil {
		return f.ensureErr
	}
	f.members = append(f.members, m)
	return nil
}

// TestGroupClaimRoleMapping guards OIDC group extraction, highest-privilege role
// selection, and org membership synchronisation during OIDC sign-in.
func TestGroupClaimRoleMapping(t *testing.T) {
	roleMap := map[string]Role{
		"org-viewers": RoleViewer,
		"org-devs":    RoleDeveloper,
		"org-admins":  RoleAdmin,
		"org-owners":  RoleOwner,
	}
	tests := []struct {
		name     string
		raw      map[string]any
		claim    string
		wantRole Role
		wantOK   bool
	}{
		{
			name:     "string slice selects highest privilege role",
			raw:      map[string]any{"groups": []any{"org-viewers", "org-admins", "unmapped"}},
			claim:    "groups",
			wantRole: RoleAdmin,
			wantOK:   true,
		},
		{
			name:     "single string group claim maps cleanly",
			raw:      map[string]any{"roles": "org-devs"},
			claim:    "roles",
			wantRole: RoleDeveloper,
			wantOK:   true,
		},
		{
			name:   "unmapped groups return false",
			raw:    map[string]any{"groups": []any{"marketing", "finance"}},
			claim:  "groups",
			wantOK: false,
		},
		{
			name:   "missing claim returns false",
			raw:    map[string]any{"sub": "user-1"},
			claim:  "groups",
			wantOK: false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			groups := extractGroupsClaim(tt.raw, tt.claim)
			gotRole, gotOK := mapGroupsToRole(groups, roleMap)
			if gotOK != tt.wantOK || gotRole != tt.wantRole {
				t.Fatalf("mapGroupsToRole(%v) = (%q, %v), want (%q, %v)", groups, gotRole, gotOK, tt.wantRole, tt.wantOK)
			}
		})
	}

	t.Run("syncOIDCRole updates org membership", func(t *testing.T) {
		syncer := &fakeSyncer{org: DefaultOrgID}
		settings := AuthenticationSettings{OIDCGroupsClaim: "groups", OIDCRoleMap: roleMap}
		if err := syncOIDCRole(t.Context(), slog.New(slog.DiscardHandler), syncer, "alice", []string{"org-viewers", "org-admins"}, settings); err != nil {
			t.Fatalf("syncOIDCRole: %v", err)
		}
		if len(syncer.members) != 1 || syncer.members[0] != (Membership{IdentityID: "alice", OrgID: DefaultOrgID, Role: RoleAdmin}) {
			t.Fatalf("synced = %+v, want alice=admin in %s", syncer.members, DefaultOrgID)
		}
	})

	t.Run("syncOIDCRole preserves last owner instead of locking out org", func(t *testing.T) {
		syncer := &fakeSyncer{org: DefaultOrgID, ensureErr: ErrLastOwner}
		settings := AuthenticationSettings{OIDCGroupsClaim: "groups", OIDCRoleMap: roleMap}
		if err := syncOIDCRole(t.Context(), slog.New(slog.DiscardHandler), syncer, "alice", []string{"org-viewers"}, settings); err != nil {
			t.Fatalf("syncOIDCRole returned %v for ErrLastOwner, want nil", err)
		}
	})
}

// TestOIDCConfidentialExchangeAndBackchannelLogout tests confidential OIDC
// code exchange with client_secret, ID token group claim extraction, and
// back-channel logout JWT verification against an in-process OIDC provider.
func TestOIDCConfidentialExchangeAndBackchannelLogout(t *testing.T) {
	priv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	const (
		clientID     = "archie-enterprise"
		clientSecret = "super-secret-client-credential" //nolint:gosec // test fixture
		kid          = "key-1"
	)
	var (
		srvURL      string
		nonceToSign string
		gotSecret   string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]any{
			"issuer":                                srvURL,
			"authorization_endpoint":                srvURL + "/authorize",
			"token_endpoint":                        srvURL + "/token",
			"jwks_uri":                              srvURL + "/jwks",
			"id_token_signing_alg_values_supported": []string{"RS256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		jwk := jose.JSONWebKey{Key: &priv.PublicKey, KeyID: kid, Algorithm: string(jose.RS256), Use: "sig"}
		_ = json.MarshalWrite(w, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{jwk}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		if user, pass, ok := r.BasicAuth(); ok && user == clientID {
			gotSecret = pass
		} else {
			body, _ := io.ReadAll(r.Body)
			vals, _ := url.ParseQuery(string(body))
			gotSecret = vals.Get("client_secret")
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss":            srvURL,
			"sub":            "oidc-user-42",
			"aud":            clientID,
			"nonce":          nonceToSign,
			"email":          "alice@example.com",
			"email_verified": true,
			"groups":         []string{"sec-viewers", "sec-admins"},
			"exp":            time.Now().Add(time.Hour).Unix(),
			"iat":            time.Now().Unix(),
		})
		tok.Header["kid"] = kid
		rawID, signErr := tok.SignedString(priv)
		if signErr != nil {
			http.Error(w, signErr.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.MarshalWrite(w, map[string]any{
			"access_token": "at-1",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     rawID,
		})
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	ctx := gooidc.ClientContext(t.Context(), srv.Client())
	prov, err := newOIDCProvider(srvURL, clientID)
	if err != nil {
		t.Fatal(err)
	}
	flow, err := newOIDCFlow(prov, clientID, clientSecret, "https://archie.example/oauth2/callback", "groups")
	if err != nil {
		t.Fatal(err)
	}
	authURL, verifier, err := flow.AuthCodeURL(ctx, "state-1")
	if err != nil {
		t.Fatal(err)
	}
	parsedAuth, err := url.Parse(authURL)
	if err != nil {
		t.Fatal(err)
	}
	nonceToSign = parsedAuth.Query().Get("nonce")

	sess, err := flow.Exchange(ctx, "auth-code-1", verifier)
	if err != nil {
		t.Fatalf("Exchange: %v", err)
	}
	if gotSecret != clientSecret {
		t.Fatalf("token endpoint saw client_secret = %q, want %q", gotSecret, clientSecret)
	}
	if sess.Credential.Subject != (Subject{Issuer: srvURL, Subject: "oidc-user-42"}) {
		t.Fatalf("subject = %+v", sess.Credential.Subject)
	}
	if len(sess.Credential.Groups) != 2 || sess.Credential.Groups[0] != "sec-viewers" || sess.Credential.Groups[1] != "sec-admins" {
		t.Fatalf("groups = %v, want [sec-viewers sec-admins]", sess.Credential.Groups)
	}

	signLogout := func(claims jwt.MapClaims) string {
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = kid
		s, err := tok.SignedString(priv)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	tests := []struct {
		name    string
		claims  jwt.MapClaims
		wantErr bool
	}{
		{
			name: "valid logout token without exp",
			claims: jwt.MapClaims{
				"iss":    srvURL,
				"sub":    "oidc-user-42",
				"aud":    clientID,
				"iat":    time.Now().Unix(),
				"jti":    "logout-1",
				"events": map[string]any{backchannelLogoutEvent: map[string]any{}},
			},
		},
		{
			name: "logout token with nonce is refused",
			claims: jwt.MapClaims{
				"iss":    srvURL,
				"sub":    "oidc-user-42",
				"aud":    clientID,
				"nonce":  "forbidden",
				"events": map[string]any{backchannelLogoutEvent: map[string]any{}},
			},
			wantErr: true,
		},
		{
			name: "logout token without backchannel-logout event is refused",
			claims: jwt.MapClaims{
				"iss":    srvURL,
				"sub":    "oidc-user-42",
				"aud":    clientID,
				"events": map[string]any{"other": map[string]any{}},
			},
			wantErr: true,
		},
		{
			name: "expired logout token is refused",
			claims: jwt.MapClaims{
				"iss":    srvURL,
				"sub":    "oidc-user-42",
				"aud":    clientID,
				"exp":    time.Now().Add(-time.Minute).Unix(),
				"events": map[string]any{backchannelLogoutEvent: map[string]any{}},
			},
			wantErr: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			sub, err := flow.VerifyLogoutToken(ctx, signLogout(tt.claims))
			if (err != nil) != tt.wantErr {
				t.Fatalf("VerifyLogoutToken err = %v, wantErr = %v", err, tt.wantErr)
			}
			if !tt.wantErr && sub != (Subject{Issuer: srvURL, Subject: "oidc-user-42"}) {
				t.Fatalf("subject = %+v", sub)
			}
		})
	}
}

// TestSSOOnlyRefusesNonOwnerPasswordSignIn guards the SSO-only boundary:
// non-owners are refused local password sign-in with ErrSSOOnly, while active
// org owners retain audited break-glass access.
func TestSSOOnlyRefusesNonOwnerPasswordSignIn(t *testing.T) {
	tests := []struct {
		name           string
		ssoOnly        bool
		isOrgOwner     bool
		wantBreakGlass bool
		wantErr        error
	}{
		{name: "standard mode allows non-owner", ssoOnly: false, isOrgOwner: false},
		{name: "standard mode allows owner without break-glass", ssoOnly: false, isOrgOwner: true},
		{name: "sso-only refuses non-owner", ssoOnly: true, isOrgOwner: false, wantErr: ErrSSOOnly},
		{name: "sso-only permits owner break-glass", ssoOnly: true, isOrgOwner: true, wantBreakGlass: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bg, err := allowPasswordSignIn(tt.ssoOnly, tt.isOrgOwner)
			if !errors.Is(err, tt.wantErr) || bg != tt.wantBreakGlass {
				t.Fatalf("allowPasswordSignIn(%v, %v) = (%v, %v), want (%v, %v)", tt.ssoOnly, tt.isOrgOwner, bg, err, tt.wantBreakGlass, tt.wantErr)
			}
		})
	}
	if !refused(ErrSSOOnly) {
		t.Fatal("refused(ErrSSOOnly) = false, want true")
	}
	m := &Module{log: slog.New(slog.DiscardHandler)}
	if err := m.accountError(t.Context(), ErrSSOOnly); err == nil || !strings.Contains(err.Error(), "SSO-only") {
		t.Fatalf("accountError(ErrSSOOnly) = %v, want 403 SSO-only error", err)
	}
}

type fakeSessionStore struct {
	sessions map[string]store.AccountSessionRow
	deleted  []string
	touched  []time.Time
}

func (f *fakeSessionStore) GetAccountSession(_ context.Context, tokenHash string) (store.AccountSessionRow, error) {
	s, ok := f.sessions[tokenHash]
	if !ok {
		return store.AccountSessionRow{}, store.ErrCredentialRejected
	}
	return s, nil
}

func (f *fakeSessionStore) TouchAccountSession(_ context.Context, tokenHash string, at time.Time) error {
	s := f.sessions[tokenHash]
	s.LastSeenAt = at
	f.sessions[tokenHash] = s
	f.touched = append(f.touched, at)
	return nil
}

func (f *fakeSessionStore) DeleteAccountSession(_ context.Context, tokenHash string) error {
	delete(f.sessions, tokenHash)
	f.deleted = append(f.deleted, tokenHash)
	return nil
}

// TestSessionIdleAndMaxLifetimeExpiry guards sliding idle timeouts and absolute
// max session lifetimes during session resolution.
func TestSessionIdleAndMaxLifetimeExpiry(t *testing.T) {
	base := time.Date(2026, 11, 27, 10, 0, 0, 0, time.UTC)
	if got := sessionExpiry(base, 3600); !got.Equal(base.Add(time.Hour)) {
		t.Fatalf("sessionExpiry(3600) = %v, want %v", got, base.Add(time.Hour))
	}
	if got := sessionExpiry(base, 0); !got.Equal(base.Add(AccountSessionLifetime)) {
		t.Fatalf("sessionExpiry(0) = %v, want %v", got, base.Add(AccountSessionLifetime))
	}

	makeRow := func(issued, lastSeen, expires time.Time) store.AccountSessionRow {
		return store.AccountSessionRow{
			ID: "alice", Kind: "user", Lifecycle: "active",
			IssuedAt:   issued,
			LastSeenAt: lastSeen,
			ExpiresAt:  expires,
		}
	}
	tests := []struct {
		name      string
		row       store.AccountSessionRow
		idleS     int
		maxS      int
		now       time.Time
		wantErr   error
		wantDel   bool
		wantTouch bool
	}{
		{
			name:      "active session refreshes last_seen_at",
			row:       makeRow(base, base.Add(5*time.Minute), base.Add(time.Hour)),
			idleS:     600,
			maxS:      3600,
			now:       base.Add(10 * time.Minute),
			wantTouch: true,
		},
		{
			name:    "idle timeout expires session even before max lifetime",
			row:     makeRow(base, base, base.Add(time.Hour)),
			idleS:   600,
			maxS:    3600,
			now:     base.Add(10 * time.Minute),
			wantErr: ErrCredentialRejected,
			wantDel: true,
		},
		{
			name:    "max lifetime expires active session even with recent activity",
			row:     makeRow(base, base.Add(59*time.Minute), base.Add(24*time.Hour)),
			idleS:   600,
			maxS:    3600,
			now:     base.Add(time.Hour),
			wantErr: ErrCredentialRejected,
			wantDel: true,
		},
		{
			name:    "hard expires_at still rejects when max_lifetime_s is zero",
			row:     makeRow(base, base, base.Add(30*time.Minute)),
			now:     base.Add(30 * time.Minute),
			wantErr: ErrCredentialRejected,
			wantDel: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fs := &fakeSessionStore{sessions: map[string]store.AccountSessionRow{"tok": tt.row}}
			id, err := resolveAccountSession(t.Context(), fs, "tok", tt.idleS, tt.maxS, tt.now)
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("err = %v, want %v", err, tt.wantErr)
			}
			if tt.wantDel && len(fs.deleted) != 1 {
				t.Fatalf("deleted = %v, want session removed", fs.deleted)
			}
			if tt.wantTouch && (len(fs.touched) != 1 || !fs.touched[0].Equal(tt.now) || id.ID != "alice") {
				t.Fatalf("touched = %v id = %q, want %v and alice", fs.touched, id.ID, tt.now)
			}
		})
	}
}

// TestSealerProtectsOIDCClientSecret guards sealing and label binding for the
// OIDC client secret in governance settings.
func TestSealerProtectsOIDCClientSecret(t *testing.T) {
	ageID, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	sealer, err := seal.New(ageID.String(), nil)
	if err != nil {
		t.Fatal(err)
	}
	m := &Module{sealer: sealer}
	sealed, err := m.sealOIDCSecret("https://idp.example", "client-secret-123")
	if err != nil {
		t.Fatalf("sealOIDCSecret: %v", err)
	}
	plain, err := sealer.Open(oidcSecretLabel, sealed)
	if err != nil || string(plain) != "client-secret-123" {
		t.Fatalf("Open = (%q, %v), want client-secret-123", plain, err)
	}
	if _, err := sealer.Open("wrong-label", sealed); !errors.Is(err, seal.ErrWrongLabel) {
		t.Fatalf("Open(wrong-label) = %v, want ErrWrongLabel", err)
	}
}
