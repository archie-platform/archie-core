package connectors

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

// RekeyCredentials decrypts every row in connectors.credentials with oldSealer,
// re-encrypts it under newSealer with the same label binding, verifies the
// round-trip, and updates the row inside tx.
func RekeyCredentials(ctx context.Context, tx *sqlx.Tx, oldSealer, newSealer *seal.Sealer) (int, error) {
	if tx == nil {
		return 0, errors.New("rekey credentials: transaction is nil")
	}
	if oldSealer == nil || newSealer == nil {
		return 0, errors.New("rekey credentials: both old and new sealers are required")
	}

	var rows []store.Credential
	if err := tx.SelectContext(ctx, &rows, `
		SELECT id, scope, org_id, person_id, name, kind, sealed
		FROM connectors.credentials
		ORDER BY id
		FOR UPDATE`); err != nil {
		return 0, fmt.Errorf("select credentials for rekey: %w", err)
	}

	for _, row := range rows {
		resealed, err := rekeyCredentialRow(row, oldSealer, newSealer)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE connectors.credentials
			SET sealed = $2, updated_at = now()
			WHERE id = $1`, row.ID, resealed); err != nil {
			return 0, fmt.Errorf("update credential %s: %w", row.ID, err)
		}
	}
	return len(rows), nil
}

func rekeyCredentialRow(row store.Credential, oldSealer, newSealer *seal.Sealer) ([]byte, error) {
	if oldSealer == nil || newSealer == nil {
		return nil, errors.New("rekey credential: both old and new sealers are required")
	}
	label := credentialLabel(store.Owner{
		Scope:    row.Scope,
		OrgID:    row.OrgID,
		PersonID: row.PersonID,
	}, row.Name, row.Kind)

	plain, err := oldSealer.Open(label, row.Sealed)
	if err != nil {
		return nil, fmt.Errorf("open credential %s (%s): %w", row.ID, row.Name, err)
	}
	resealed, err := newSealer.Seal(label, plain)
	if err != nil {
		return nil, fmt.Errorf("seal credential %s (%s): %w", row.ID, row.Name, err)
	}
	verified, err := newSealer.Open(label, resealed)
	if err != nil {
		return nil, fmt.Errorf("verify resealed credential %s (%s): %w", row.ID, row.Name, err)
	}
	if !bytes.Equal(verified, plain) {
		return nil, fmt.Errorf("verify resealed credential %s (%s): plaintext mismatch", row.ID, row.Name)
	}
	return resealed, nil
}
