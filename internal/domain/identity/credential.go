package identity

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// Subject is what an identity provider asserts about a caller. Issuer is part
// of the key because two providers can assert the same subject string for
// different people, and a binding keyed on the subject alone would accept one
// for the other.
type Subject struct {
	Issuer  string `json:"issuer"`
	Subject string `json:"subject"`
}

// EmailSubject is the placeholder binding of a person added by email: the
// issuer's verified address stands in until their first sign-in claims it.
func EmailSubject(issuer, email string) Subject {
	return Subject{Issuer: issuer, Subject: "email:" + strings.ToLower(strings.TrimSpace(email))}
}

func (s Subject) Validate() error {
	if strings.TrimSpace(s.Issuer) == "" || strings.TrimSpace(s.Subject) == "" {
		return fmt.Errorf("%w: issuer and subject are required", ErrInvalid)
	}
	return nil
}

// Credential is what a provider-issued token proved. It is the result of
// verification, never an assertion from the caller.
type Credential struct {
	Subject Subject
	// Email is the address the provider vouched for (email_verified), empty
	// otherwise. It resolves a person added by email before any subject is known.
	Email   string
	Scopes  []string
	Expires time.Time
}

// Verifier checks a presented bearer token against the identity provider's
// published keys. Implementations hold no secret and mint nothing: they can
// confirm an identity the provider issued, and can never produce one.
type Verifier interface {
	Verify(ctx context.Context, rawToken string) (Credential, error)
}

// SubjectBinding resolves a verified provider subject and binds one to an
// identity. It is the pair a store implements to support authentication, kept
// separate from Repository so the administrative facade keeps its shape and a
// consumer that only authenticates takes a narrower dependency.
type SubjectBinding interface {
	SubjectResolver
	BindSubject(context.Context, IdentityID, Subject, Audit) error
}

// LoginFlow is the browser authorisation flow an identity provider requires, as
// a dashboard driving it needs it: the URL to send a browser to, then the
// completion of the flow when the browser returns. It is a contract here rather
// than in the transport because what it yields is an identity.
type LoginFlow interface {
	// AuthCodeURL returns the provider URL for a sign-in and the PKCE verifier the
	// callback must present with the code.
	AuthCodeURL(ctx context.Context, state string) (string, string, error)
	// Exchange completes the flow and returns what the provider proved. It
	// verifies through the same path a presented token takes, so a token obtained
	// by browser cannot be accepted on terms a presented token would be refused on.
	Exchange(ctx context.Context, code, codeVerifier string) (ProviderSession, error)
}

// SubjectResolver resolves a provider subject to its bound identity.
type SubjectResolver interface {
	// ResolveSubject returns the identity a provider subject is bound to. It is
	// the second binding beside the legacy-name alias: a name archie was
	// configured with resolves to an identity, and a subject a provider asserts
	// resolves to the same identity.
	ResolveSubject(context.Context, Subject) (Identity, error)
	// ClaimSubject moves a placeholder binding onto subject and returns its
	// identity; a placeholder that is gone (already claimed) is ErrNotFound.
	ClaimSubject(ctx context.Context, placeholder, subject Subject) (Identity, error)
}

// ProviderSession is what a completed authorisation flow yields: the credential
// the provider proved, and the provider's own token to present on later requests.
// Archie holds no session of its own -- the token belongs to the provider and is
// re-verified on every later request, so nothing archie stores can outlive it.
type ProviderSession struct {
	Credential Credential
	Token      string
	Expires    time.Time
}

var (
	// ErrNoCredential means the request presented nothing to authenticate with.
	ErrNoCredential = errors.New("no credential presented")
	// ErrCredentialRejected means a credential was presented and did not
	// verify: wrong signature, expired, wrong issuer, wrong audience, or
	// malformed. It never means the credential was merely unrecognised.
	ErrCredentialRejected = errors.New("credential rejected")
	// ErrProviderUnavailable means the identity provider could not be reached,
	// so a credential could be neither accepted nor refused.
	ErrProviderUnavailable = errors.New("identity provider unavailable")
	// ErrSubjectUnbound means a verified subject has no identity bound to it.
	// The provider authenticated someone archie does not know.
	ErrSubjectUnbound = errors.New("credential subject is not bound to an identity")
	// ErrIdentityInactive means the identity the credential belongs to may not
	// act: suspended or retired. Authentication succeeded and authorisation
	// did not, which is why it is a distinct refusal from a bad credential.
	ErrIdentityInactive = errors.New("identity may not act")
)

// Authenticate verifies rawToken, then resolves it to an identity.
func Authenticate(ctx context.Context, subjects SubjectResolver, verifier Verifier, rawToken string) (Identity, Credential, error) {
	if strings.TrimSpace(rawToken) == "" {
		return Identity{}, Credential{}, ErrNoCredential
	}
	if verifier == nil {
		return Identity{}, Credential{}, fmt.Errorf("%w: no identity provider is configured", ErrCredentialRejected)
	}
	credential, err := verifier.Verify(ctx, rawToken)
	if err != nil {
		return Identity{}, Credential{}, fmt.Errorf("%w: %w", ErrCredentialRejected, err)
	}
	value, err := Resolve(ctx, subjects, credential)
	if err != nil {
		return Identity{}, Credential{}, err
	}
	return value, credential, nil
}

// Resolve maps a verified credential to its identity, refusing suspended
// identities.
func Resolve(ctx context.Context, subjects SubjectResolver, credential Credential) (Identity, error) {
	if err := credential.Subject.Validate(); err != nil {
		return Identity{}, fmt.Errorf("%w: %w", ErrCredentialRejected, err)
	}
	value, err := subjects.ResolveSubject(ctx, credential.Subject)
	if errors.Is(err, ErrNotFound) && credential.Email != "" {
		// The first sign-in binds the provider's subject in place of the
		// address, so later sign-ins rest on the subject alone.
		value, err = subjects.ClaimSubject(ctx, EmailSubject(credential.Subject.Issuer, credential.Email), credential.Subject)
	}
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return Identity{}, fmt.Errorf("%w: %s", ErrSubjectUnbound, credential.Subject.Subject)
		}
		return Identity{}, err
	}
	if !value.CanAct() {
		return Identity{}, fmt.Errorf("%w: %s is %s", ErrIdentityInactive, value.ID, value.Lifecycle)
	}
	return value, nil
}

// CanAct reports whether an identity may perform actions. Only an active
// identity may: a suspended identity is suspended from acting, and a retired
// one is kept for attribution, not for use.
func (i Identity) CanAct() bool { return i.Lifecycle == LifecycleActive }
