package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/jmoiron/sqlx"
)

// SecurityAdminActivationRow is one activated session in
// governance.security_admin_activations.
type SecurityAdminActivationRow struct {
	SessionHash string    `db:"session_hash"`
	IdentityID  string    `db:"identity_id"`
	ActivatedAt time.Time `db:"activated_at"`
	ExpiresAt   time.Time `db:"expires_at"`
}

// GrantSecurityAdmin records that identity holds the capability in org.
func (s *Store) GrantSecurityAdmin(ctx context.Context, orgID, identityID, grantedBy string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO governance.security_admin_grants (identity_id, org_id, granted_by)
		VALUES ($1, $2, $3)
		ON CONFLICT (identity_id, org_id) DO UPDATE SET granted_by = EXCLUDED.granted_by, granted_at = now()`,
		identityID, orgID, grantedBy)
	if err != nil {
		return fmt.Errorf("grant security administration to %s: %w", identityID, err)
	}
	return nil
}

// RevokeSecurityAdmin removes identity's capability in org, along with any
// activation it holds, so a revocation ends the elevated access it granted.
func (s *Store) RevokeSecurityAdmin(ctx context.Context, orgID, identityID string) error {
	return s.withTx(ctx, func(tx *sqlx.Tx) error {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM governance.security_admin_grants WHERE identity_id = $1 AND org_id = $2`,
			identityID, orgID); err != nil {
			return fmt.Errorf("revoke security administration from %s: %w", identityID, err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM governance.security_admin_activations WHERE identity_id = $1`,
			identityID); err != nil {
			return fmt.Errorf("end security administration activations of %s: %w", identityID, err)
		}
		return nil
	})
}

// HoldsSecurityAdmin reports whether identity holds the capability in org.
func (s *Store) HoldsSecurityAdmin(ctx context.Context, orgID, identityID string) (bool, error) {
	var held bool
	err := s.db.GetContext(ctx, &held, `
		SELECT EXISTS (
			SELECT 1 FROM governance.security_admin_grants WHERE identity_id = $1 AND org_id = $2
		)`, identityID, orgID)
	if err != nil {
		return false, fmt.Errorf("read security administration grant: %w", err)
	}
	return held, nil
}

// SecurityAdminActivation returns the activation recorded for a session; ok is
// false when the session holds none.
func (s *Store) SecurityAdminActivation(ctx context.Context, session string) (SecurityAdminActivationRow, bool, error) {
	var row SecurityAdminActivationRow
	err := s.db.GetContext(ctx, &row, `
		SELECT session_hash, identity_id, activated_at, expires_at
		FROM governance.security_admin_activations WHERE session_hash = $1`, session)
	if errors.Is(err, sql.ErrNoRows) {
		return SecurityAdminActivationRow{}, false, nil
	}
	if err != nil {
		return SecurityAdminActivationRow{}, false, fmt.Errorf("read security administration activation: %w", err)
	}
	return row, true, nil
}

// PutSecurityAdminActivation records row as the activation of its session,
// replacing an earlier one.
func (s *Store) PutSecurityAdminActivation(ctx context.Context, row SecurityAdminActivationRow) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO governance.security_admin_activations (session_hash, identity_id, activated_at, expires_at)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (session_hash) DO UPDATE
		SET identity_id = EXCLUDED.identity_id, activated_at = EXCLUDED.activated_at, expires_at = EXCLUDED.expires_at`,
		row.SessionHash, row.IdentityID, row.ActivatedAt, row.ExpiresAt)
	if err != nil {
		return fmt.Errorf("record security administration activation: %w", err)
	}
	return nil
}

// DeleteSecurityAdminActivation ends the activation a session holds.
func (s *Store) DeleteSecurityAdminActivation(ctx context.Context, session string) error {
	if _, err := s.db.ExecContext(ctx, `
		DELETE FROM governance.security_admin_activations WHERE session_hash = $1`, session); err != nil {
		return fmt.Errorf("delete security administration activation: %w", err)
	}
	return nil
}
