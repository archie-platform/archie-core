package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

// PasskeyRow is a registered WebAuthn passkey in governance.passkeys.
type PasskeyRow struct {
	CredentialID string    `db:"credential_id"`
	IdentityID   string    `db:"identity_id"`
	Name         string    `db:"name"`
	Credential   []byte    `db:"credential"`
	CreatedAt    time.Time `db:"created_at"`
}

// CeremonyRow is an in-flight WebAuthn ceremony in governance.passkey_ceremonies.
type CeremonyRow struct {
	TokenHash    string    `db:"token_hash"`
	IdentityID   string    `db:"identity_id"`
	Registration bool      `db:"registration"`
	SessionData  []byte    `db:"session_data"`
	ExpiresAt    time.Time `db:"expires_at"`
}

// PasskeyTx runs passkey verification and persistence inside a single database transaction.
type PasskeyTx struct {
	tx *sqlx.Tx
}

// WithPasskeyTx executes fn inside a transaction that rolls back on error.
func (s *Store) WithPasskeyTx(ctx context.Context, fn func(*PasskeyTx) error) error {
	return s.withTx(ctx, func(tx *sqlx.Tx) error {
		return fn(&PasskeyTx{tx: tx})
	})
}

// LoadUser returns an active user identity and its registered WebAuthn credentials.
func (p *PasskeyTx) LoadUser(ctx context.Context, identityID string) (IdentityRow, [][]byte, error) {
	return loadPasskeyUser(ctx, p.tx, identityID)
}

// LockCredentialOwner locks a passkey row and returns its owning identity ID.
func (p *PasskeyTx) LockCredentialOwner(ctx context.Context, credentialID string) (string, error) {
	var owner string
	err := p.tx.GetContext(ctx, &owner, `
		SELECT identity_id FROM governance.passkeys WHERE credential_id = $1 FOR UPDATE`, credentialID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	return owner, err
}

// InsertPasskey persists a newly registered passkey credential.
func (p *PasskeyTx) InsertPasskey(ctx context.Context, row PasskeyRow) error {
	_, err := p.tx.ExecContext(ctx, `
		INSERT INTO governance.passkeys (credential_id, identity_id, name, credential) VALUES ($1, $2, $3, $4)`,
		row.CredentialID, row.IdentityID, row.Name, row.Credential)
	return err
}

// UpdateCredential updates the stored WebAuthn credential after a successful sign-in.
func (p *PasskeyTx) UpdateCredential(ctx context.Context, credentialID string, credential []byte) error {
	_, err := p.tx.ExecContext(ctx, `
		UPDATE governance.passkeys SET credential = $2 WHERE credential_id = $1`, credentialID, credential)
	return err
}

// InsertSession records an account session created by a passkey sign-in.
func (p *PasskeyTx) InsertSession(ctx context.Context, tokenHash, identityID string, expires time.Time) error {
	_, err := p.tx.ExecContext(ctx, `
		INSERT INTO governance.account_sessions (token_hash, identity_id, expires_at) VALUES ($1, $2, $3)`,
		tokenHash, identityID, expires)
	return err
}

func loadPasskeyUser(ctx context.Context, q sqlx.ExtContext, identityID string) (IdentityRow, [][]byte, error) {
	var row IdentityRow
	err := sqlx.GetContext(ctx, q, &row, `SELECT `+identityCols+` FROM governance.identities WHERE id = $1`, identityID)
	if errors.Is(err, sql.ErrNoRows) {
		return IdentityRow{}, nil, ErrNotFound
	}
	if err != nil {
		return IdentityRow{}, nil, err
	}
	if row.Kind != "user" || row.Lifecycle != "active" {
		return IdentityRow{}, nil, ErrCredentialRejected
	}
	var creds [][]byte
	if err := sqlx.SelectContext(ctx, q, &creds, `
		SELECT credential FROM governance.passkeys WHERE identity_id = $1 ORDER BY created_at`, identityID); err != nil {
		return IdentityRow{}, nil, err
	}
	return row, creds, nil
}

// LoadPasskeyUser returns an active user identity and its stored WebAuthn credentials.
func (s *Store) LoadPasskeyUser(ctx context.Context, identityID string) (IdentityRow, [][]byte, error) {
	return loadPasskeyUser(ctx, s.db, identityID)
}

// InsertPasskeyCeremony sweeps expired ceremonies and stores a new 5-minute ceremony.
// subject is empty for a sign-in or registration, and names what a
// confirmation is for otherwise.
func (s *Store) InsertPasskeyCeremony(ctx context.Context, tokenHash, identityID string, registration bool, subject string, sessionData []byte) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM governance.passkey_ceremonies WHERE expires_at <= now()`); err != nil {
		return fmt.Errorf("sweep passkey ceremonies: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO governance.passkey_ceremonies (token_hash, identity_id, registration, subject, session_data, expires_at)
		VALUES ($1, $2, $3, $4, $5, now() + interval '5 minutes')`,
		tokenHash, identityID, registration, subject, sessionData); err != nil {
		return fmt.Errorf("insert passkey ceremony: %w", err)
	}
	return nil
}

// TakePasskeyCeremony consumes a live single-use ceremony started for subject.
func (s *Store) TakePasskeyCeremony(ctx context.Context, tokenHash string, registration bool, subject string) (CeremonyRow, error) {
	var out CeremonyRow
	err := s.db.GetContext(ctx, &out, `
		DELETE FROM governance.passkey_ceremonies
		WHERE token_hash = $1 AND registration = $2 AND subject = $3 AND expires_at > now()
		RETURNING token_hash, identity_id, registration, session_data, expires_at`,
		tokenHash, registration, subject)
	if errors.Is(err, sql.ErrNoRows) {
		return CeremonyRow{}, ErrNotFound
	}
	return out, err
}

// ListPasskeys lists registered passkeys for identityID, oldest first.
func (s *Store) ListPasskeys(ctx context.Context, identityID string) ([]PasskeyRow, error) {
	var out []PasskeyRow
	if err := s.db.SelectContext(ctx, &out, `
		SELECT credential_id, identity_id, name, created_at FROM governance.passkeys
		WHERE identity_id = $1 ORDER BY created_at`, identityID); err != nil {
		return nil, fmt.Errorf("list passkeys: %w", err)
	}
	return out, nil
}

// DeletePasskey removes one passkey owned by identityID.
func (s *Store) DeletePasskey(ctx context.Context, identityID, credentialID string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM governance.passkeys WHERE credential_id = $1 AND identity_id = $2`, credentialID, identityID)
	if err != nil {
		return false, fmt.Errorf("delete passkey: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}
