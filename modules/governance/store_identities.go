package governance

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"

	"github.com/archie-platform/archie-core/internal/platform/httpjson"
	"github.com/archie-platform/archie-core/modules/governance/internal/store"
)

var (
	_ IdentityRepository          = (*Module)(nil)
	_ SubjectResolver             = (*Module)(nil)
	_ SubjectBinding              = (*Module)(nil)
	_ PersonalTokenStore          = (*Module)(nil)
	_ PersonalTokens              = (*Module)(nil)
	_ Accounts                    = (*Module)(nil)
	_ AccountSecurity             = (*Module)(nil)
	_ AuthenticationSettingsStore = (*Module)(nil)
	_ Passkeys                    = (*Module)(nil)
)

func scopeOrgFilter(ctx context.Context) *string {
	if InstanceScope(ctx) {
		return nil
	}
	id, ok := Scope(ctx)
	if !ok {
		return nil
	}
	s := string(id)
	return &s
}

func identityFromRow(r store.IdentityRow) Identity {
	return Identity{
		ID:          IdentityID(r.ID),
		Kind:        Kind(r.Kind),
		DisplayName: r.DisplayName,
		Lifecycle:   Lifecycle(r.Lifecycle),
		Version:     r.Version,
		CreatedAt:   r.CreatedAt,
		UpdatedAt:   r.UpdatedAt,
	}
}

func identityToRow(i Identity) store.IdentityRow {
	return store.IdentityRow{
		ID:          string(i.ID),
		Kind:        string(i.Kind),
		DisplayName: i.DisplayName,
		Lifecycle:   string(i.Lifecycle),
		Version:     i.Version,
		CreatedAt:   i.CreatedAt,
		UpdatedAt:   i.UpdatedAt,
	}
}

func mapIdentityErr(err error) error {
	switch {
	case errors.Is(err, store.ErrNotFound):
		return ErrIdentityNotFound
	case errors.Is(err, store.ErrAlreadyExists):
		return ErrIdentityConflict
	case errors.Is(err, store.ErrLastOwner):
		return ErrLastOwner
	case errors.Is(err, store.ErrSetupComplete):
		return ErrSetupComplete
	case errors.Is(err, store.ErrCredentialRejected):
		return ErrCredentialRejected
	default:
		return err
	}
}

func checkAudit(audit IdentityAudit) (time.Time, error) {
	if audit.ActorID == "" || audit.Source == "" || audit.RequestID == "" {
		return time.Time{}, fmt.Errorf("%w: audit actor, source, and request ID are required", ErrInvalidIdentity)
	}
	now := audit.At.UTC()
	if now.IsZero() {
		now = time.Now().UTC()
	}
	return now, nil
}

func sessionHash(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// List returns every identity visible to the caller's scope.
func (m *Module) List(ctx context.Context) ([]Identity, error) {
	rows, err := m.store.ListIdentities(ctx, scopeOrgFilter(ctx))
	if err != nil {
		return nil, err
	}
	out := make([]Identity, 0, len(rows))
	for _, r := range rows {
		out = append(out, identityFromRow(r))
	}
	return out, nil
}

// ListInstanceIdentities returns every identity on the instance, regardless of
// the caller's organisation scope.
func (m *Module) ListInstanceIdentities(ctx context.Context) ([]Identity, error) {
	rows, err := m.store.ListIdentities(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := make([]Identity, 0, len(rows))
	for _, r := range rows {
		out = append(out, identityFromRow(r))
	}
	return out, nil
}

// Get returns one identity by ID if visible to the caller's scope.
func (m *Module) Get(ctx context.Context, id IdentityID) (Identity, error) {
	row, err := m.store.GetVisibleIdentity(ctx, string(id), scopeOrgFilter(ctx))
	if err != nil {
		return Identity{}, mapIdentityErr(err)
	}
	return identityFromRow(row), nil
}

// ResolveLegacyName resolves an identity by display-name alias.
func (m *Module) ResolveLegacyName(ctx context.Context, name string) (Identity, error) {
	row, err := m.store.ResolveIdentityAlias(ctx, strings.TrimSpace(name), scopeOrgFilter(ctx))
	if err != nil {
		return Identity{}, mapIdentityErr(err)
	}
	return identityFromRow(row), nil
}

// Create inserts a new identity and assigns agents to the acting organisation.
func (m *Module) Create(ctx context.Context, value Identity, audit IdentityAudit) (Identity, error) {
	if err := value.Validate(); err != nil {
		return Identity{}, err
	}
	now, err := checkAudit(audit)
	if err != nil {
		return Identity{}, err
	}
	value.Version, value.CreatedAt, value.UpdatedAt = 1, now, now
	ev := store.IdentityEventRow{
		IdentityID:  string(value.ID),
		EventType:   "create",
		ToLifecycle: string(value.Lifecycle),
		DisplayName: value.DisplayName,
		ActorID:     string(audit.ActorID),
		Source:      audit.Source,
		RequestID:   audit.RequestID,
		At:          now,
	}
	if err := m.store.CreateIdentity(ctx, identityToRow(value), ev, string(OrgFromContext(ctx)), value.Kind.Agent()); err != nil {
		return Identity{}, mapIdentityErr(err)
	}
	return value, nil
}

// Apply transitions an identity under an optimistic version guard.
func (m *Module) Apply(ctx context.Context, id IdentityID, expectedVersion int64, command IdentityCommand, audit IdentityAudit) (Identity, error) {
	now, err := checkAudit(audit)
	if err != nil {
		return Identity{}, err
	}
	row, err := m.store.ApplyIdentityTransition(ctx, string(id), expectedVersion, scopeOrgFilter(ctx),
		func(cur store.IdentityRow) (store.IdentityRow, store.IdentityEventRow, error) {
			next, ev, err := ApplyIdentity(identityFromRow(cur), command)
			if err != nil {
				return store.IdentityRow{}, store.IdentityEventRow{}, err
			}
			next.UpdatedAt = now
			return identityToRow(next), store.IdentityEventRow{
				IdentityID:    string(id),
				EventType:     string(ev.Type),
				FromLifecycle: string(ev.From),
				ToLifecycle:   string(ev.To),
				DisplayName:   ev.DisplayName,
				ActorID:       string(audit.ActorID),
				Source:        audit.Source,
				RequestID:     audit.RequestID,
				At:            now,
			}, nil
		})
	if err != nil {
		return Identity{}, mapIdentityErr(err)
	}
	return identityFromRow(row), nil
}

// ResolveSubject returns the identity bound to a provider subject.
func (m *Module) ResolveSubject(ctx context.Context, subject Subject) (Identity, error) {
	row, err := m.store.ResolveIdentitySubject(ctx, subject.Issuer, subject.Subject)
	if err != nil {
		return Identity{}, mapIdentityErr(err)
	}
	return identityFromRow(row), nil
}

// ClaimSubject moves a placeholder email binding onto a verified subject.
func (m *Module) ClaimSubject(ctx context.Context, placeholder, subject Subject) (Identity, error) {
	if err := subject.Validate(); err != nil {
		return Identity{}, err
	}
	row, err := m.store.ClaimIdentitySubject(ctx, placeholder.Issuer, placeholder.Subject, subject.Subject, placeholder.Subject, time.Now().UTC())
	if err != nil {
		return Identity{}, mapIdentityErr(err)
	}
	return identityFromRow(row), nil
}

// BindSubject binds an identity to a provider subject.
func (m *Module) BindSubject(ctx context.Context, id IdentityID, subject Subject, audit IdentityAudit) error {
	return m.BindPersonalToken(ctx, id, subject, "", nil, audit)
}

// BindPersonalToken binds a personal API token subject with optional name and expiry.
func (m *Module) BindPersonalToken(ctx context.Context, id IdentityID, subject Subject, name string, expiresAt *time.Time, audit IdentityAudit) error {
	if err := subject.Validate(); err != nil {
		return err
	}
	now, err := checkAudit(audit)
	if err != nil {
		return err
	}
	var exp sql.NullTime
	if expiresAt != nil {
		exp = sql.NullTime{Time: expiresAt.UTC(), Valid: true}
	}
	sub := store.SubjectRow{
		Issuer:    subject.Issuer,
		Subject:   subject.Subject,
		BoundAt:   now,
		Name:      name,
		ExpiresAt: exp,
	}
	ev := store.IdentityEventRow{
		EventType:   "bind_subject",
		DisplayName: subject.Subject,
		ActorID:     string(audit.ActorID),
		Source:      audit.Source,
		RequestID:   audit.RequestID,
		At:          now,
	}
	return mapIdentityErr(m.store.UpsertIdentitySubject(ctx, string(id), scopeOrgFilter(ctx), sub, ev))
}

// SubjectsOf lists an identity's subject bindings under issuer.
func (m *Module) SubjectsOf(ctx context.Context, id IdentityID, issuer string) ([]PersonalToken, error) {
	rows, err := m.store.ListIdentitySubjects(ctx, string(id), issuer)
	if err != nil {
		return nil, err
	}
	out := make([]PersonalToken, 0, len(rows))
	for _, r := range rows {
		out = append(out, personalTokenFromRow(r))
	}
	return out, nil
}

// PersonalTokenOf looks up one personal token subject binding.
func (m *Module) PersonalTokenOf(ctx context.Context, subject Subject) (PersonalToken, error) {
	row, err := m.store.GetIdentitySubject(ctx, subject.Issuer, subject.Subject)
	if err != nil {
		return PersonalToken{}, mapIdentityErr(err)
	}
	return personalTokenFromRow(row), nil
}

// TouchPersonalToken records when a personal token last authenticated.
func (m *Module) TouchPersonalToken(ctx context.Context, subject Subject, at time.Time) error {
	return m.store.TouchIdentitySubject(ctx, subject.Issuer, subject.Subject, at.UTC())
}

// UnbindSubject removes a subject binding owned by id.
func (m *Module) UnbindSubject(ctx context.Context, id IdentityID, subject Subject, audit IdentityAudit) error {
	now, err := checkAudit(audit)
	if err != nil {
		return err
	}
	ev := store.IdentityEventRow{
		EventType:   "unbind_subject",
		DisplayName: subject.Subject,
		ActorID:     string(audit.ActorID),
		Source:      audit.Source,
		RequestID:   audit.RequestID,
		At:          now,
	}
	return mapIdentityErr(m.store.DeleteIdentitySubject(ctx, string(id), scopeOrgFilter(ctx), subject.Issuer, subject.Subject, ev))
}

func personalTokenFromRow(r store.SubjectRow) PersonalToken {
	tok := PersonalToken{ID: r.Subject, Name: r.Name, CreatedAt: r.BoundAt}
	if r.ExpiresAt.Valid {
		t := r.ExpiresAt.Time
		tok.ExpiresAt = &t
	}
	if r.LastUsedAt.Valid {
		t := r.LastUsedAt.Time
		tok.LastUsedAt = &t
	}
	return tok
}

// AddPersonalToken binds a personal API token for the authenticated caller.
func (m *Module) AddPersonalToken(ctx context.Context, subject Subject, name string, expiresAt *time.Time) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok || p.IdentityID == "" || p.IdentityID == SystemID {
		return ErrCredentialRejected
	}
	return m.BindPersonalToken(ctx, p.IdentityID, subject, name, expiresAt, IdentityAudit{
		ActorID:   p.IdentityID,
		Source:    "personal-token",
		RequestID: "pat-bind:" + rand.Text(),
	})
}

// ListPersonalTokens lists the authenticated caller's personal API tokens.
func (m *Module) ListPersonalTokens(ctx context.Context) ([]PersonalToken, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || p.IdentityID == "" || p.IdentityID == SystemID {
		return nil, ErrCredentialRejected
	}
	return m.SubjectsOf(ctx, p.IdentityID, PersonalTokenIssuer)
}

// RevokePersonalToken revokes one personal API token held by the authenticated caller.
func (m *Module) RevokePersonalToken(ctx context.Context, id string) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok || p.IdentityID == "" || p.IdentityID == SystemID {
		return ErrCredentialRejected
	}
	return m.UnbindSubject(ctx, p.IdentityID, Subject{Issuer: PersonalTokenIssuer, Subject: id}, IdentityAudit{
		ActorID:   p.IdentityID,
		Source:    "personal-token",
		RequestID: "pat-revoke:" + rand.Text(),
	})
}

// AccountSetupRequired reports whether initial owner account setup is needed.
func (m *Module) AccountSetupRequired(ctx context.Context) (bool, error) {
	return m.store.AccountSetupRequired(ctx)
}

// SetupDone is closed once the owner setup transaction has committed.
func (m *Module) SetupDone() <-chan struct{} {
	return m.setup.Done()
}

// RegisterAccount creates a user account, bootstrapping the operating org when bootstrap is true.
func (m *Module) RegisterAccount(ctx context.Context, r AccountRegistration, bootstrap bool) (Identity, error) {
	role, orgID, err := registrationScope(ctx, &r, bootstrap)
	if err != nil {
		return Identity{}, err
	}
	hash, err := HashPassword(r.Password)
	if err != nil {
		return Identity{}, err
	}
	id := IdentityID(rand.Text())
	if bootstrap {
		id = OperatorID()
	} else if invited, found, err := m.store.InvitedIdentity(ctx, EmailPlaceholder(r.Email)); err != nil {
		return Identity{}, mapIdentityErr(err)
	} else if found {
		// A person invited by this address holds a placeholder binding and no
		// account yet. Registering with that address is the setup the
		// invitation asked for, so the account is theirs: a second identity
		// would leave two members for one person and orphan the roles the
		// invitation granted.
		id = IdentityID(invited.ID)
	}
	if _, err := NewIdentity(id, KindUser, r.DisplayName); err != nil {
		return Identity{}, err
	}
	actor := id
	if p, ok := PrincipalFromContext(ctx); ok {
		actor = p.IdentityID
	}
	row, err := m.store.RegisterAccount(ctx, store.RegisterAccountParams{
		IdentityID: string(id), Email: r.Email, DisplayName: r.DisplayName,
		PasswordHash: hash, OrgID: string(orgID),
		PublicURL: r.PublicURL, Role: string(role), ActorID: string(actor),
		RequestID: "account:" + rand.Text(), Bootstrap: bootstrap, Now: time.Now().UTC(),
	})
	if err != nil {
		return Identity{}, mapIdentityErr(err)
	}
	if bootstrap {
		// The owner is in durable state now. The composition root starts operations
		// when this signal closes, so it is sent only after the transaction
		// committed: a failed attempt returns above and leaves it closed.
		m.setup.Complete()
	}
	return identityFromRow(row), nil
}

func registrationScope(ctx context.Context, r *AccountRegistration, bootstrap bool) (Role, OrgID, error) {
	if err := r.Validate(); err != nil {
		return "", "", err
	}
	if bootstrap {
		r.PublicURL = strings.TrimRight(strings.TrimSpace(r.PublicURL), "/")
		if err := (AuthenticationSettings{PublicURL: r.PublicURL}).Validate(); err != nil {
			return "", "", err
		}
		return RoleOwner, DefaultOrgID, nil
	}
	orgID := OrgFromContext(ctx)
	p, ok := PrincipalFromContext(ctx)
	if !ok || p.Org != orgID {
		return "", "", ErrCredentialRejected
	}
	role := Role(r.Role)
	if err := role.Validate(); err != nil {
		return "", "", fmt.Errorf("%w: %w", ErrInvalidIdentity, err)
	}
	return role, orgID, nil
}

// SignInAccount verifies email and password and opens a session.
// When sso_only is enabled, non-owner accounts are refused with ErrSSOOnly;
// active organisation owners retain break-glass local sign-in with an audit log.
func (m *Module) SignInAccount(ctx context.Context, email, password string) (AccountSession, error) {
	settings, err := m.AuthenticationSettings(ctx)
	if err != nil {
		return AccountSession{}, err
	}
	now := time.Now().UTC()
	token := rand.Text()
	expires := sessionExpiry(now, settings.SessionMaxLifetimeS)
	var breakGlassID, refusedID string
	row, err := m.store.SignInAccount(ctx, email, sessionHash(token), expires, func(hash string) bool {
		if hash == "" {
			_, _ = HashPassword("unknown account dummy password")
			return false
		}
		return VerifyPassword(password, hash)
	}, func(identityID string, isOrgOwner bool) error {
		breakGlass, err := allowPasswordSignIn(settings.SSOOnly, isOrgOwner)
		if err != nil {
			refusedID = identityID
			m.log.WarnContext(ctx, "password sign-in refused: sso_only enabled", "audit", true, "identity", identityID)
			return err
		}
		if breakGlass {
			breakGlassID = identityID
		}
		return nil
	})
	if err != nil {
		if refusedID != "" {
			m.recordAudit(ctx, AuditRecord{
				Category: "auth", Action: "auth.password.login", ActorID: refusedID, ActorKind: "user",
				ResourceKind: "identity", ResourceID: refusedID, Outcome: "denied",
				Detail: map[string]any{"reason": "sso_only"},
			})
		}
		return AccountSession{}, mapIdentityErr(err)
	}
	if breakGlassID != "" {
		m.log.WarnContext(ctx, "break-glass local password sign-in used while sso_only is enabled", "audit", true, "identity", breakGlassID)
		m.recordAudit(ctx, AuditRecord{
			Category: "auth", Action: "auth.break_glass.login", ActorID: breakGlassID, ActorKind: "user",
			ResourceKind: "identity", ResourceID: breakGlassID, Outcome: "success",
		})
	} else {
		m.recordAudit(ctx, AuditRecord{
			Category: "auth", Action: "auth.password.login", ActorID: row.ID, ActorKind: "user",
			ResourceKind: "identity", ResourceID: row.ID, Outcome: "success",
		})
	}
	return AccountSession{Identity: identityFromRow(row), Token: token, Expires: expires}, nil
}

func allowPasswordSignIn(ssoOnly, isOrgOwner bool) (breakGlass bool, err error) {
	if !ssoOnly {
		return false, nil
	}
	if isOrgOwner {
		return true, nil
	}
	return false, ErrSSOOnly
}

func sessionExpiry(now time.Time, maxLifetimeS int) time.Time {
	if maxLifetimeS > 0 {
		return now.Add(time.Duration(maxLifetimeS) * time.Second)
	}
	return now.Add(AccountSessionLifetime)
}

func checkSessionTimeouts(now, issuedAt, lastSeenAt, expiresAt time.Time, idleTimeoutS, maxLifetimeS int) error {
	if !now.Before(expiresAt) {
		return ErrCredentialRejected
	}
	if maxLifetimeS > 0 && !now.Before(issuedAt.Add(time.Duration(maxLifetimeS)*time.Second)) {
		return ErrCredentialRejected
	}
	if idleTimeoutS > 0 && !now.Before(lastSeenAt.Add(time.Duration(idleTimeoutS)*time.Second)) {
		return ErrCredentialRejected
	}
	return nil
}

type accountSessionStore interface {
	GetAccountSession(ctx context.Context, tokenHash string) (store.AccountSessionRow, error)
	TouchAccountSession(ctx context.Context, tokenHash string, at time.Time) error
	DeleteAccountSession(ctx context.Context, tokenHash string) error
}

func resolveAccountSession(ctx context.Context, sessStore accountSessionStore, tokenHash string, idleTimeoutS, maxLifetimeS int, now time.Time) (Identity, error) {
	row, err := sessStore.GetAccountSession(ctx, tokenHash)
	if err != nil {
		return Identity{}, mapIdentityErr(err)
	}
	if row.Lifecycle != string(LifecycleActive) {
		return Identity{}, ErrCredentialRejected
	}
	if err := checkSessionTimeouts(now, row.IssuedAt, row.LastSeenAt, row.ExpiresAt, idleTimeoutS, maxLifetimeS); err != nil {
		_ = sessStore.DeleteAccountSession(ctx, tokenHash)
		return Identity{}, err
	}
	if err := sessStore.TouchAccountSession(ctx, tokenHash, now); err != nil {
		return Identity{}, err
	}
	return identityFromRow(row.IdentityRow), nil
}

// ResolveAccountSession resolves a session token to its active identity,
// enforcing idle timeout and max lifetime and refreshing last_seen_at.
func (m *Module) ResolveAccountSession(ctx context.Context, token string) (Identity, error) {
	if len(token) < 26 || len(token) > 128 {
		return Identity{}, ErrCredentialRejected
	}
	settings, err := m.AuthenticationSettings(ctx)
	if err != nil {
		return Identity{}, err
	}
	return resolveAccountSession(ctx, m.store, sessionHash(token), settings.SessionIdleTimeoutS, settings.SessionMaxLifetimeS, time.Now().UTC())
}

// SignOutAccount deletes the session associated with token, ending any security
// administration activation made in it.
func (m *Module) SignOutAccount(ctx context.Context, token string) error {
	hash := sessionHash(token)
	if err := m.store.DeleteSecurityAdminActivation(ctx, hash); err != nil {
		return err
	}
	return m.store.DeleteAccountSession(ctx, hash)
}

// RevokeSessionsBySubject deletes every active session belonging to the
// identity bound to (issuer, subject).
func (m *Module) RevokeSessionsBySubject(ctx context.Context, issuer, subject string) error {
	issuer, subject = strings.TrimSpace(issuer), strings.TrimSpace(subject)
	if issuer == "" || subject == "" {
		return ErrInvalidIdentity
	}
	n, err := m.store.RevokeSessionsBySubject(ctx, issuer, subject)
	if err != nil {
		return err
	}
	m.log.InfoContext(ctx, "revoked sessions for provider subject", "issuer", issuer, "subject", subject, "revoked", n)
	return nil
}

// ChangeAccountPassword verifies current, sets next, and revokes active sessions.
func (m *Module) ChangeAccountPassword(ctx context.Context, current, next string) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return ErrCredentialRejected
	}
	hash, err := HashPassword(next)
	if err != nil {
		return err
	}
	return mapIdentityErr(m.store.ChangeAccountPassword(ctx, string(p.IdentityID), func(oldHash string) bool {
		return VerifyPassword(current, oldHash)
	}, hash))
}

// OpenAccountSession creates a session bounded by expires and session_max_lifetime_s for the current principal.
func (m *Module) OpenAccountSession(ctx context.Context, expires time.Time) (AccountSession, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return AccountSession{}, ErrCredentialRejected
	}
	now := time.Now().UTC()
	if expires.IsZero() || !expires.After(now) {
		return AccountSession{}, ErrCredentialRejected
	}
	settings, err := m.AuthenticationSettings(ctx)
	if err != nil {
		return AccountSession{}, err
	}
	maxExpires := sessionExpiry(now, settings.SessionMaxLifetimeS)
	if maxExpires.Before(expires) {
		expires = maxExpires
	}
	token := rand.Text()
	row, err := m.store.OpenAccountSession(ctx, string(p.IdentityID), sessionHash(token), expires)
	if err != nil {
		return AccountSession{}, mapIdentityErr(err)
	}
	return AccountSession{Identity: identityFromRow(row), Token: token, Expires: expires}, nil
}

// RequireFreshAccountSession requires token to have been issued within the last 10 minutes
// and still valid under idle/max session limits.
func (m *Module) RequireFreshAccountSession(ctx context.Context, token string) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return ErrCredentialRejected
	}
	settings, err := m.AuthenticationSettings(ctx)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	row, err := m.store.GetAccountSession(ctx, sessionHash(token))
	if err != nil {
		return mapIdentityErr(err)
	}
	if row.ID != string(p.IdentityID) || row.Lifecycle != string(LifecycleActive) {
		return ErrCredentialRejected
	}
	if err := checkSessionTimeouts(now, row.IssuedAt, row.LastSeenAt, row.ExpiresAt, settings.SessionIdleTimeoutS, settings.SessionMaxLifetimeS); err != nil {
		return err
	}
	if !now.Before(row.IssuedAt.Add(10 * time.Minute)) {
		return ErrCredentialRejected
	}
	return nil
}

// CreateAccountRecovery issues a one-time recovery secret for the current principal.
func (m *Module) CreateAccountRecovery(ctx context.Context) (string, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return "", ErrCredentialRejected
	}
	code := rand.Text() + rand.Text()
	if err := m.store.SetAccountRecoveryHash(ctx, string(p.IdentityID), sessionHash(code)); err != nil {
		return "", mapIdentityErr(err)
	}
	return code, nil
}

// RecoverAccount consumes code and resets email's password.
func (m *Module) RecoverAccount(ctx context.Context, email, code, password string) error {
	if len(code) < 52 || len(code) > 128 {
		return ErrCredentialRejected
	}
	hash, err := HashPassword(password)
	if err != nil {
		return err
	}
	return mapIdentityErr(m.store.RecoverAccount(ctx, email, sessionHash(code), hash))
}

const oidcSecretLabel = "governance:authentication_settings:oidc_client_secret"

// AuthenticationSettings returns the instance authentication settings without
// exposing any stored client secret.
func (m *Module) AuthenticationSettings(ctx context.Context) (AuthenticationSettings, error) {
	row, err := m.store.AuthenticationSettings(ctx)
	if err != nil {
		return AuthenticationSettings{}, err
	}
	proxies, err := decodeProxies(row.TrustedProxies)
	if err != nil {
		return AuthenticationSettings{}, err
	}
	roleMap, err := decodeRoleMap(row.OIDCRoleMap)
	if err != nil {
		return AuthenticationSettings{}, err
	}
	return AuthenticationSettings{
		PublicURL:           row.PublicURL,
		TrustedProxies:      proxies,
		OIDCIssuer:          row.OIDCIssuer,
		OIDCAudience:        row.OIDCAudience,
		OIDCClientID:        row.OIDCClientID,
		OIDCClientSecretSet: len(row.OIDCClientSecretSealed) > 0,
		OIDCGroupsClaim:     row.OIDCGroupsClaim,
		OIDCRoleMap:         roleMap,
		SSOOnly:             row.SSOOnly,
		SessionIdleTimeoutS: row.SessionIdleTimeoutS,
		SessionMaxLifetimeS: row.SessionMaxLifetimeS,
		UpdatedBy:           row.UpdatedBy,
		UpdatedAt:           row.UpdatedAt,
	}, nil
}

func (m *Module) oidcClientSecret(ctx context.Context) (string, error) {
	row, err := m.store.AuthenticationSettings(ctx)
	if err != nil {
		return "", err
	}
	if len(row.OIDCClientSecretSealed) == 0 {
		return "", nil
	}
	if m.sealer == nil {
		return "", errors.New("sealer is required to open OIDC client secret")
	}
	plain, err := m.sealer.Open(oidcSecretLabel, row.OIDCClientSecretSealed)
	if err != nil {
		return "", fmt.Errorf("open OIDC client secret: %w", err)
	}
	return string(plain), nil
}

// SaveAuthenticationSettings validates and persists instance authentication settings.
func (m *Module) SaveAuthenticationSettings(ctx context.Context, value AuthenticationSettings) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.InstanceAdmin() {
		return ErrCredentialRejected
	}
	value.PublicURL = strings.TrimRight(value.PublicURL, "/")
	value.OIDCGroupsClaim = strings.TrimSpace(value.OIDCGroupsClaim)
	if err := value.Validate(); err != nil {
		return err
	}
	proxies, err := normalizeProxies(value.TrustedProxies)
	if err != nil {
		return err
	}
	encoded, err := encodeProxies(proxies)
	if err != nil {
		return err
	}
	roleMapJSON, err := encodeRoleMap(value.OIDCRoleMap)
	if err != nil {
		return err
	}
	sealedSecret, err := m.sealOIDCSecret(value.OIDCIssuer, value.OIDCClientSecret)
	if err != nil {
		return err
	}
	updated, err := m.store.SaveAuthenticationSettings(ctx, store.AuthSettingsRow{
		PublicURL:              value.PublicURL,
		TrustedProxies:         encoded,
		OIDCIssuer:             value.OIDCIssuer,
		OIDCAudience:           value.OIDCAudience,
		OIDCClientID:           value.OIDCClientID,
		OIDCClientSecretSealed: sealedSecret,
		OIDCGroupsClaim:        value.OIDCGroupsClaim,
		OIDCRoleMap:            roleMapJSON,
		SSOOnly:                value.SSOOnly,
		SessionIdleTimeoutS:    value.SessionIdleTimeoutS,
		SessionMaxLifetimeS:    value.SessionMaxLifetimeS,
		UpdatedBy:              CallerID(ctx),
	})
	if err != nil {
		return err
	}
	if !updated {
		return ErrInvalidIdentity
	}
	m.auditSetting(ctx, "settings.authentication.update", "authentication", "instance", map[string]any{
		"public_url": value.PublicURL, "oidc_issuer": value.OIDCIssuer, "sso_only": value.SSOOnly,
	})
	return nil
}

// AdminTokenHash returns the hash of the admin token rotated in the control
// plane, empty while the hash from the config file is the one in force.
func (m *Module) AdminTokenHash(ctx context.Context) (string, error) {
	if m.store == nil {
		return "", nil
	}
	return m.store.AdminTokenHash(ctx)
}

// RotateAdminToken generates a bootstrap admin token, stores its hash and
// returns the token once. A stored rotation is authoritative: the moment this
// hash is written, the token hashed in config.toml stops working.
func (m *Module) RotateAdminToken(ctx context.Context) (string, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || !p.InstanceAdmin() {
		return "", ErrCredentialRejected
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", fmt.Errorf("generate the admin token: %w", err)
	}
	token := hex.EncodeToString(secret[:])
	updated, err := m.store.RotateAdminToken(ctx, httpjson.TokenHash(token))
	if err != nil {
		return "", err
	}
	if !updated {
		return "", ErrNoAuthenticationSettings
	}
	m.auditSetting(ctx, "settings.admin_token.rotate", "admin_token", "instance", nil)
	return token, nil
}

func (m *Module) sealOIDCSecret(issuer, secret string) ([]byte, error) {
	if issuer == "" {
		return []byte{}, nil
	}
	if secret == "" {
		return nil, nil
	}
	if m.sealer == nil {
		return nil, errors.New("sealer is required to store OIDC client secret")
	}
	sealed, err := m.sealer.Seal(oidcSecretLabel, []byte(secret))
	if err != nil {
		return nil, fmt.Errorf("seal OIDC client secret: %w", err)
	}
	return sealed, nil
}

func encodeRoleMap(roleMap map[string]Role) ([]byte, error) {
	if len(roleMap) == 0 {
		return []byte("{}"), nil
	}
	return json.Marshal(roleMap)
}

func decodeRoleMap(raw []byte) (map[string]Role, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var out map[string]Role
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, fmt.Errorf("read OIDC role map: %w", err)
	}
	if len(out) == 0 {
		return nil, nil
	}
	return out, nil
}

type passkeyUser struct {
	value       Identity
	credentials []webauthn.Credential
}

func (u passkeyUser) WebAuthnID() []byte                         { return []byte(u.value.ID) }
func (u passkeyUser) WebAuthnName() string                       { return u.value.DisplayName }
func (u passkeyUser) WebAuthnDisplayName() string                { return u.value.DisplayName }
func (u passkeyUser) WebAuthnCredentials() []webauthn.Credential { return u.credentials }

func decodePasskeyUser(row store.IdentityRow, rawCreds [][]byte) (passkeyUser, error) {
	user := passkeyUser{value: identityFromRow(row)}
	for _, data := range rawCreds {
		var cred webauthn.Credential
		if err := json.Unmarshal(data, &cred); err != nil {
			return passkeyUser{}, err
		}
		user.credentials = append(user.credentials, cred)
	}
	return user, nil
}

func (m *Module) webAuthn(ctx context.Context) (*webauthn.WebAuthn, error) {
	settings, err := m.AuthenticationSettings(ctx)
	if err != nil {
		return nil, err
	}
	u, err := url.Parse(settings.PublicURL)
	secure := err == nil && (u.Scheme == "https" || (u.Scheme == "http" && u.Hostname() == "localhost"))
	if !secure || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
		return nil, ErrInvalidIdentity
	}
	return webauthn.New(&webauthn.Config{
		RPDisplayName: "Archie",
		RPID:          u.Hostname(),
		RPOrigins:     []string{strings.TrimRight(settings.PublicURL, "/")},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			UserVerification: protocol.VerificationRequired,
			ResidentKey:      protocol.ResidentKeyRequirementRequired,
		},
	})
}

// BeginPasskey starts a WebAuthn passkey registration or discoverable login ceremony.
func (m *Module) BeginPasskey(ctx context.Context, registration bool) (PasskeyCeremony, error) {
	wa, err := m.webAuthn(ctx)
	if err != nil {
		return PasskeyCeremony{}, err
	}
	var (
		options any
		session *webauthn.SessionData
		owner   string
	)
	if registration {
		p, ok := PrincipalFromContext(ctx)
		if !ok {
			return PasskeyCeremony{}, ErrCredentialRejected
		}
		owner = string(p.IdentityID)
		row, creds, loadErr := m.store.LoadPasskeyUser(ctx, owner)
		if loadErr != nil {
			return PasskeyCeremony{}, mapIdentityErr(loadErr)
		}
		user, decErr := decodePasskeyUser(row, creds)
		if decErr != nil {
			return PasskeyCeremony{}, decErr
		}
		options, session, err = wa.BeginRegistration(user)
	} else {
		options, session, err = wa.BeginDiscoverableLogin(webauthn.WithUserVerification(protocol.VerificationRequired))
	}
	if err != nil {
		return PasskeyCeremony{}, err
	}
	data, err := json.Marshal(session)
	if err != nil {
		return PasskeyCeremony{}, err
	}
	encoded, err := json.Marshal(options)
	if err != nil {
		return PasskeyCeremony{}, err
	}
	token := rand.Text()
	if err := m.store.InsertPasskeyCeremony(ctx, sessionHash(token), owner, registration, "", data); err != nil {
		return PasskeyCeremony{}, err
	}
	return PasskeyCeremony{Token: token, Options: encoded}, nil
}

// FinishPasskey completes a WebAuthn passkey ceremony and issues a session on sign-in.
func (m *Module) FinishPasskey(ctx context.Context, token string, response []byte, registration bool, name string) (AccountSession, error) {
	settings, err := m.AuthenticationSettings(ctx)
	if err != nil {
		return AccountSession{}, err
	}
	wa, err := m.webAuthn(ctx)
	if err != nil {
		return AccountSession{}, err
	}
	ceremony, err := m.store.TakePasskeyCeremony(ctx, sessionHash(token), registration, "")
	if err != nil {
		return AccountSession{}, mapIdentityErr(err)
	}
	var session webauthn.SessionData
	if err := json.Unmarshal(ceremony.SessionData, &session); err != nil {
		return AccountSession{}, err
	}
	var result AccountSession
	err = m.store.WithPasskeyTx(ctx, func(pt *store.PasskeyTx) error {
		cred, user, verifyErr := verifyPasskeyTx(ctx, pt, wa, ceremony.IdentityID, session, response, registration)
		if verifyErr != nil || cred == nil || cred.Authenticator.CloneWarning {
			return ErrCredentialRejected
		}
		if err := persistPasskeyTx(ctx, pt, cred, string(user.value.ID), name, registration); err != nil {
			return err
		}
		result = AccountSession{Identity: user.value}
		if !registration {
			result.Token = rand.Text()
			result.Expires = sessionExpiry(time.Now().UTC(), settings.SessionMaxLifetimeS)
			return pt.InsertSession(ctx, sessionHash(result.Token), string(user.value.ID), result.Expires)
		}
		return nil
	})
	return result, mapIdentityErr(err)
}

func verifyPasskeyTx(
	ctx context.Context,
	pt *store.PasskeyTx,
	wa *webauthn.WebAuthn,
	owner string,
	session webauthn.SessionData,
	response []byte,
	registration bool,
) (*webauthn.Credential, passkeyUser, error) {
	if registration {
		return verifyPasskeyRegistrationTx(ctx, pt, wa, owner, session, response)
	}
	parsed, err := protocol.ParseCredentialRequestResponseBytes(response)
	if err != nil {
		return nil, passkeyUser{}, ErrCredentialRejected
	}
	var user passkeyUser
	cred, err := wa.ValidateDiscoverableLogin(func(rawID, userHandle []byte) (webauthn.User, error) {
		credOwner, err := pt.LockCredentialOwner(ctx, base64.RawURLEncoding.EncodeToString(rawID))
		if err != nil || credOwner != string(userHandle) {
			return nil, ErrCredentialRejected
		}
		row, rawCreds, err := pt.LoadUser(ctx, credOwner)
		if err != nil {
			return nil, ErrCredentialRejected
		}
		user, err = decodePasskeyUser(row, rawCreds)
		return user, err
	}, session, parsed)
	return cred, user, err
}

func verifyPasskeyRegistrationTx(
	ctx context.Context,
	pt *store.PasskeyTx,
	wa *webauthn.WebAuthn,
	owner string,
	session webauthn.SessionData,
	response []byte,
) (*webauthn.Credential, passkeyUser, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok || string(p.IdentityID) != owner {
		return nil, passkeyUser{}, ErrCredentialRejected
	}
	row, rawCreds, err := pt.LoadUser(ctx, owner)
	if err != nil {
		return nil, passkeyUser{}, err
	}
	user, err := decodePasskeyUser(row, rawCreds)
	if err != nil {
		return nil, passkeyUser{}, err
	}
	parsed, err := protocol.ParseCredentialCreationResponseBytes(response)
	if err != nil {
		return nil, user, ErrCredentialRejected
	}
	cred, err := wa.CreateCredential(user, session, parsed)
	return cred, user, err
}

func persistPasskeyTx(ctx context.Context, pt *store.PasskeyTx, cred *webauthn.Credential, owner, name string, registration bool) error {
	encoded, err := json.Marshal(cred)
	if err != nil {
		return err
	}
	credID := base64.RawURLEncoding.EncodeToString(cred.ID)
	if !registration {
		return pt.UpdateCredential(ctx, credID, encoded)
	}
	name = strings.TrimSpace(name)
	if name == "" {
		name = "Passkey"
	}
	if len(name) > 200 {
		return ErrInvalidIdentity
	}
	return pt.InsertPasskey(ctx, store.PasskeyRow{
		CredentialID: credID,
		IdentityID:   owner,
		Name:         name,
		Credential:   encoded,
	})
}

// ListPasskeys lists the authenticated caller's registered passkeys.
func (m *Module) ListPasskeys(ctx context.Context) ([]Passkey, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return nil, ErrCredentialRejected
	}
	rows, err := m.store.ListPasskeys(ctx, string(p.IdentityID))
	if err != nil {
		return nil, err
	}
	out := make([]Passkey, 0, len(rows))
	for _, r := range rows {
		out = append(out, Passkey{ID: r.CredentialID, Name: r.Name})
	}
	return out, nil
}

// DeletePasskey removes one passkey owned by the authenticated caller.
func (m *Module) DeletePasskey(ctx context.Context, id string) error {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return ErrCredentialRejected
	}
	found, err := m.store.DeletePasskey(ctx, string(p.IdentityID), id)
	if err != nil {
		return err
	}
	if !found {
		return ErrIdentityNotFound
	}
	return nil
}
