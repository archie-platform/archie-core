package governance

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/danielgtaylor/huma/v2"
)

// SecurityAdminTTL is how long one activation of security_admin lasts. A
// sitting covers the review and edits a person makes at one time; past it they
// assert their passkey again.
const SecurityAdminTTL = 15 * time.Minute

// securityAdminSubject ties an activation's passkey ceremony to activating the
// capability, so a ceremony begun for an approval can't stand in for it.
const securityAdminSubject = "security_admin"

// ErrLastSecurityAdmin means a revocation would leave the organisation with
// nobody able to administer its access policies.
var ErrLastSecurityAdmin = errors.New("the organisation needs at least one security administrator")

// errNoSecurityAdminStore means the module was built without storage.
var errNoSecurityAdminStore = errors.New("security administration store is not configured")

// SecurityAdminActivation is one session's activation of the capability.
type SecurityAdminActivation struct {
	// Session is the account session the activation belongs to. It is the
	// session token's hash, as the sessions table stores it.
	Session     string     `json:"-"`
	IdentityID  IdentityID `json:"identity_id"`
	ActivatedAt time.Time  `json:"activated_at"`
	ExpiresAt   time.Time  `json:"expires_at"`
}

// Active reports whether a is still live at now.
func (a SecurityAdminActivation) Active(now time.Time) bool { return now.Before(a.ExpiresAt) }

// SecurityAdminStore persists the capability's grants and the activations of
// the sessions that hold it.
type SecurityAdminStore interface {
	GrantSecurityAdmin(ctx context.Context, org OrgID, identity, grantedBy IdentityID) error
	RevokeSecurityAdmin(ctx context.Context, org OrgID, identity IdentityID) error
	HoldsSecurityAdmin(ctx context.Context, org OrgID, identity IdentityID) (bool, error)
	SecurityAdminActivation(ctx context.Context, session string) (SecurityAdminActivation, bool, error)
	PutSecurityAdminActivation(ctx context.Context, a SecurityAdminActivation) error
	DeleteSecurityAdminActivation(ctx context.Context, session string) error
}

// passkeyConfirmer runs the fresh passkey assertion an activation needs.
type passkeyConfirmer interface {
	BeginConfirmation(ctx context.Context, subject string) (PasskeyCeremony, error)
	Confirm(ctx context.Context, token string, credential []byte, subject string) error
}

// securityAdmin is the capability and its per-session activation: holding it
// lets a person activate it with a fresh passkey assertion, and only an active
// activation lets them edit policies, roles, memberships or tracking.
type securityAdmin struct {
	store     SecurityAdminStore
	confirmer passkeyConfirmer
	audit     func(context.Context, AuditRecord)
	now       func() time.Time
	log       *slog.Logger
}

func newSecurityAdmin(store SecurityAdminStore, confirmer passkeyConfirmer, audit func(context.Context, AuditRecord), log *slog.Logger) *securityAdmin {
	return &securityAdmin{store: store, confirmer: confirmer, audit: audit, now: time.Now, log: log}
}

// require refuses unless p holds the capability and has activated it for the
// session the request came through. Every route that edits policies, roles,
// memberships or tracking goes through it, so being an owner or admin is not
// enough on its own.
func (s *securityAdmin) require(ctx context.Context, p Principal) error {
	held, err := s.holds(ctx, p)
	if err != nil {
		return s.unavailable(ctx, "read the security administration grant", err)
	}
	if !held {
		return huma.Error403Forbidden("Only a security administrator can change this. Ask an owner to grant you security administration.")
	}
	if _, ok := SessionKey(ctx); !ok {
		return huma.Error403Forbidden("Changing this needs a signed-in session with security administration activated. A personal access token can't.")
	}
	_, active, err := s.live(ctx, p)
	if err != nil {
		return s.unavailable(ctx, "read the security administration activation", err)
	}
	if !active {
		return huma.Error403Forbidden("Activate security administration for this session with your passkey before changing this.")
	}
	return nil
}

// requireCaller is require for a signed-in route, where the caller's presence
// in the request has already been settled.
func (s *securityAdmin) requireCaller(ctx context.Context) error {
	p, err := caller(ctx)
	if err != nil {
		return err
	}
	return s.require(ctx, p)
}

// begin starts the passkey assertion that activates the capability for the
// caller's session.
func (s *securityAdmin) begin(ctx context.Context) (PasskeyCeremony, error) {
	if _, err := s.holder(ctx); err != nil {
		return PasskeyCeremony{}, err
	}
	if _, ok := SessionKey(ctx); !ok {
		return PasskeyCeremony{}, huma.Error403Forbidden("Activating security administration needs a signed-in session. A personal access token can't.")
	}
	ceremony, err := s.confirmer.BeginConfirmation(ctx, securityAdminSubject)
	switch {
	case errors.Is(err, ErrNoPasskey):
		return PasskeyCeremony{}, huma.Error409Conflict("Add a passkey to your account to activate security administration.")
	case err != nil:
		return PasskeyCeremony{}, s.unavailable(ctx, "start the passkey confirmation", err)
	}
	return ceremony, nil
}

// activate records the capability as active for the caller's session once the
// passkey assertion is accepted, and returns the activation.
func (s *securityAdmin) activate(ctx context.Context, token string, credential []byte) (SecurityAdminActivation, error) {
	p, err := s.holder(ctx)
	if err != nil {
		return SecurityAdminActivation{}, err
	}
	session, ok := SessionKey(ctx)
	if !ok {
		return SecurityAdminActivation{}, huma.Error403Forbidden("Activating security administration needs a signed-in session. A personal access token can't.")
	}
	if err := s.confirmer.Confirm(ctx, token, credential, securityAdminSubject); err != nil {
		switch {
		case errors.Is(err, ErrCredentialRejected), errors.Is(err, ErrNoPasskey):
			return SecurityAdminActivation{}, huma.Error403Forbidden("That passkey assertion wasn't accepted. Start the confirmation again.")
		}
		return SecurityAdminActivation{}, s.unavailable(ctx, "check the passkey assertion", err)
	}
	started := s.now()
	a := SecurityAdminActivation{Session: session, IdentityID: p.IdentityID, ActivatedAt: started, ExpiresAt: started.Add(SecurityAdminTTL)}
	if err := s.store.PutSecurityAdminActivation(ctx, a); err != nil {
		return SecurityAdminActivation{}, s.unavailable(ctx, "record the activation", err)
	}
	s.record(ctx, p, "security_admin.activate", p.IdentityID, map[string]any{"expires_at": a.ExpiresAt})
	return a, nil
}

// state reports whether the caller holds the capability and whether its
// activation is live for this session.
func (s *securityAdmin) state(ctx context.Context) (securityAdminState, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return securityAdminState{}, huma.Error401Unauthorized("Sign in to read your security administration state.")
	}
	held, err := s.holds(ctx, p)
	if err != nil {
		return securityAdminState{}, s.unavailable(ctx, "read the security administration grant", err)
	}
	if !held {
		return securityAdminState{}, nil
	}
	a, active, err := s.live(ctx, p)
	if err != nil {
		return securityAdminState{}, s.unavailable(ctx, "read the security administration activation", err)
	}
	if !active {
		return securityAdminState{Held: true}, nil
	}
	expires := a.ExpiresAt
	return securityAdminState{Held: true, Active: true, ExpiresAt: &expires}, nil
}

// assign grants or revokes the capability for identity in org, recording who
// did it. The caller must have passed require, so only a holder with an active
// activation assigns it, and the store refuses a revocation that would leave
// the organisation without one.
func (s *securityAdmin) assign(ctx context.Context, org OrgID, identity IdentityID, by Principal, grant bool) error {
	action := "security_admin.grant"
	var err error
	if grant {
		err = s.store.GrantSecurityAdmin(ctx, org, identity, by.IdentityID)
	} else {
		action = "security_admin.revoke"
		err = s.store.RevokeSecurityAdmin(ctx, org, identity)
	}
	switch {
	case errors.Is(err, ErrLastSecurityAdmin):
		return huma.Error409Conflict("This is the organisation's last security administrator. Give someone else security administration first.")
	case err != nil:
		return s.unavailable(ctx, "change security administration", err)
	}
	s.record(ctx, by, action, identity, map[string]any{"org": string(org)})
	return nil
}

// holder returns the caller when it holds the capability, so the routes that
// activate it answer in one place.
func (s *securityAdmin) holder(ctx context.Context) (Principal, error) {
	p, ok := PrincipalFromContext(ctx)
	if !ok {
		return Principal{}, huma.Error401Unauthorized("Sign in to activate security administration.")
	}
	held, err := s.holds(ctx, p)
	if err != nil {
		return Principal{}, s.unavailable(ctx, "read the security administration grant", err)
	}
	if !held {
		return Principal{}, huma.Error403Forbidden("Security administration isn't granted to you. Ask an owner to grant it.")
	}
	return p, nil
}

// holds reports whether p holds the capability in the organisation it acts in.
// An unknown store is a refusal, never a grant.
func (s *securityAdmin) holds(ctx context.Context, p Principal) (bool, error) {
	if s == nil || s.store == nil || p.IdentityID == "" {
		return false, nil
	}
	return s.store.HoldsSecurityAdmin(ctx, p.Org, p.IdentityID)
}

// live returns the caller's activation for this session, ending it when its
// time is up: a lapsed activation is deleted and recorded once, so the audit
// trail shows when elevated access ended.
func (s *securityAdmin) live(ctx context.Context, p Principal) (SecurityAdminActivation, bool, error) {
	session, ok := SessionKey(ctx)
	if !ok || s == nil || s.store == nil {
		return SecurityAdminActivation{}, false, nil
	}
	a, found, err := s.store.SecurityAdminActivation(ctx, session)
	if err != nil {
		return SecurityAdminActivation{}, false, err
	}
	if !found || a.IdentityID != p.IdentityID {
		return SecurityAdminActivation{}, false, nil
	}
	if a.Active(s.now()) {
		return a, true, nil
	}
	if err := s.store.DeleteSecurityAdminActivation(ctx, session); err != nil {
		return SecurityAdminActivation{}, false, err
	}
	s.record(ctx, p, "security_admin.expire", p.IdentityID, map[string]any{"activated_at": a.ActivatedAt, "expired_at": a.ExpiresAt})
	return SecurityAdminActivation{}, false, nil
}

// record writes one audit event: who acted, what they did, and the identity it
// was done to.
func (s *securityAdmin) record(ctx context.Context, actor Principal, action string, subject IdentityID, detail any) {
	if s.audit == nil {
		return
	}
	s.audit(ctx, AuditRecord{
		Category: "governance", Action: action, ActorID: string(actor.IdentityID), ActorKind: string(actor.Kind),
		ResourceKind: string(KindIdentity), ResourceID: string(subject), Outcome: "success", Detail: detail,
	})
}

// unavailable logs why the capability could not be read and answers with a
// status that doesn't claim the caller was refused.
func (s *securityAdmin) unavailable(ctx context.Context, what string, err error) error {
	if s.log != nil {
		s.log.ErrorContext(ctx, "security administration check failed", "operation", what, "err", err)
	}
	return huma.Error503ServiceUnavailable("Couldn't " + what + ". Try again shortly.")
}

type sessionContextKey struct{}

// WithSessionKey attaches the account session a request was signed in with, so
// an activation of security_admin is tied to that session and not to the
// identity.
func WithSessionKey(ctx context.Context, key string) context.Context {
	return context.WithValue(ctx, sessionContextKey{}, key)
}

// SessionKey returns the account session the request was signed in with, or
// false for a credential that opens no session, such as a personal token.
func SessionKey(ctx context.Context) (string, bool) {
	key, ok := ctx.Value(sessionContextKey{}).(string)
	return key, ok && key != ""
}
