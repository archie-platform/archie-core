package events

import (
	"bytes"
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/seal"
)

type sealedSourceRow struct {
	ID               uuid.UUID `db:"id"`
	OrgID            string    `db:"org_id"`
	HMACSecretSealed []byte    `db:"hmac_secret_sealed"`
}

// RekeySources decrypts every non-empty HMAC signing secret in events.sources
// with oldSealer, re-encrypts it under newSealer with the same label binding,
// verifies the round-trip, and updates the row inside tx.
func RekeySources(ctx context.Context, tx *sqlx.Tx, oldSealer, newSealer *seal.Sealer) (int, error) {
	if tx == nil {
		return 0, errors.New("rekey sources: transaction is nil")
	}
	if oldSealer == nil || newSealer == nil {
		return 0, errors.New("rekey sources: both old and new sealers are required")
	}

	var rows []sealedSourceRow
	if err := tx.SelectContext(ctx, &rows, `
		SELECT id, org_id, hmac_secret_sealed
		FROM events.sources
		WHERE octet_length(hmac_secret_sealed) > 0
		ORDER BY id
		FOR UPDATE`); err != nil {
		return 0, fmt.Errorf("select sources for rekey: %w", err)
	}

	for _, row := range rows {
		resealed, err := rekeySourceRow(row, oldSealer, newSealer)
		if err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE events.sources
			SET hmac_secret_sealed = $2, updated_at = now()
			WHERE id = $1`, row.ID, resealed); err != nil {
			return 0, fmt.Errorf("update source %s: %w", row.ID, err)
		}
	}
	return len(rows), nil
}

func rekeySourceRow(row sealedSourceRow, oldSealer, newSealer *seal.Sealer) ([]byte, error) {
	if oldSealer == nil || newSealer == nil {
		return nil, errors.New("rekey source: both old and new sealers are required")
	}
	label := secretLabel(row.OrgID, row.ID)
	plain, err := oldSealer.Open(label, row.HMACSecretSealed)
	if err != nil {
		return nil, fmt.Errorf("open source secret %s: %w", row.ID, err)
	}
	resealed, err := newSealer.Seal(label, plain)
	if err != nil {
		return nil, fmt.Errorf("seal source secret %s: %w", row.ID, err)
	}
	verified, err := newSealer.Open(label, resealed)
	if err != nil {
		return nil, fmt.Errorf("verify resealed source secret %s: %w", row.ID, err)
	}
	if !bytes.Equal(verified, plain) {
		return nil, fmt.Errorf("verify resealed source secret %s: plaintext mismatch", row.ID)
	}
	return resealed, nil
}
