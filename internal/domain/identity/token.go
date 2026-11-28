package identity

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"time"
)

// PersonalTokenIssuer is the subject issuer a personal API token binds under.
// The subject is the token's SHA-256, so the store never holds the token.
const PersonalTokenIssuer = "archie-token"

const personalTokenPrefix = "archie_pat_"

// NewPersonalToken returns a fresh token and the subject it binds as.
func NewPersonalToken() (string, Subject, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", Subject{}, err
	}
	raw := personalTokenPrefix + hex.EncodeToString(secret[:])
	subject, _ := PersonalTokenSubject(raw)
	return raw, subject, nil
}

// PersonalTokenSubject returns the subject a presented token binds as, or
// false when the credential is not a personal token.
func PersonalTokenSubject(raw string) (Subject, bool) {
	if !strings.HasPrefix(raw, personalTokenPrefix) {
		return Subject{}, false
	}
	sum := sha256.Sum256([]byte(raw))
	return Subject{Issuer: PersonalTokenIssuer, Subject: hex.EncodeToString(sum[:])}, true
}

// PersonalToken is one token as its owner sees it: the subject it binds as,
// which identifies it without revealing it, its name, and its lifetime. A nil
// ExpiresAt never lapses; a nil LastUsedAt has never authenticated.
type PersonalToken struct {
	ID         string     `json:"id"`
	Name       string     `json:"name"`
	CreatedAt  time.Time  `json:"created_at"`
	ExpiresAt  *time.Time `json:"expires_at"`
	LastUsedAt *time.Time `json:"last_used_at"`
}

// lastUsedGranularity bounds how often authentication writes a token's last use.
const lastUsedGranularity = time.Minute

// PersonalTokenStore is the store side of personal tokens, for one identity.
type PersonalTokenStore interface {
	BindPersonalToken(ctx context.Context, id IdentityID, subject Subject, name string, expiresAt *time.Time, audit Audit) error
	SubjectsOf(ctx context.Context, id IdentityID, issuer string) ([]PersonalToken, error)
	UnbindSubject(context.Context, IdentityID, Subject, Audit) error
	PersonalTokenOf(context.Context, Subject) (PersonalToken, error)
	TouchPersonalToken(context.Context, Subject, time.Time) error
}

// UsePersonalToken admits a presented token: an expired token is ErrNotFound,
// exactly as an unknown one, and a successful use is recorded at most once a
// minute.
func UsePersonalToken(ctx context.Context, store PersonalTokenStore, subject Subject, now time.Time) error {
	token, err := store.PersonalTokenOf(ctx, subject)
	if err != nil {
		return err
	}
	if token.ExpiresAt != nil && !now.Before(*token.ExpiresAt) {
		return ErrNotFound
	}
	if token.LastUsedAt == nil || now.Sub(*token.LastUsedAt) >= lastUsedGranularity {
		return store.TouchPersonalToken(ctx, subject, now)
	}
	return nil
}

// PersonalTokens is personal tokens as a remote caller sees them: the State
// Store acts on the caller's own principal, so no method names an identity.
type PersonalTokens interface {
	AddPersonalToken(ctx context.Context, subject Subject, name string, expiresAt *time.Time) error
	ListPersonalTokens(ctx context.Context) ([]PersonalToken, error)
	RevokePersonalToken(ctx context.Context, id string) error
}
