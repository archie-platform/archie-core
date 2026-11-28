package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
)

// Recorder writes an audit row inside the transaction that makes the change.
// The returned function runs after the transaction commits.
type Recorder interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e audit.Event) (func(), error)
}

// UseAudit sets the recorder every message change writes through.
func (s *Store) UseAudit(r Recorder) { s.audit = r }

const (
	auditCategory = "deliveries"
	auditKind     = "message"
)

// messageView is a message's stored values for audit. The body is left out
// because it can hold anything a run wrote; its size is kept instead.
type messageView struct {
	ID          uuid.UUID  `db:"id" json:"id"`
	OrgID       string     `db:"org_id" json:"-"`
	Channel     string     `db:"channel" json:"channel"`
	Kind        string     `db:"kind" json:"kind"`
	RunID       *uuid.UUID `db:"run_id" json:"run_id,omitzero"`
	Title       string     `db:"title" json:"title"`
	BodyBytes   int        `db:"body_bytes" json:"body_bytes"`
	Key         string     `db:"key" json:"key"`
	RecipientID string     `db:"recipient_id" json:"recipient_id,omitzero"`
	Recipient   string     `db:"recipient" json:"recipient,omitzero"`
	RequestID   *uuid.UUID `db:"request_id" json:"request_id,omitzero"`
	ExpiresAt   *time.Time `db:"expires_at" json:"expires_at,omitzero"`
	Attempts    int        `db:"attempts" json:"attempts"`
	SentAt      *time.Time `db:"sent_at" json:"sent_at,omitzero"`
	FailedAt    *time.Time `db:"failed_at" json:"failed_at,omitzero"`
	ExternalID  string     `db:"external_id" json:"external_id,omitzero"`
	LastError   string     `db:"last_error" json:"last_error,omitzero"`
}

// readMessage reads a message under a row lock. It returns nil when there is
// no such message.
func readMessage(ctx context.Context, tx *sqlx.Tx, seq int64) (*messageView, error) {
	var v messageView
	err := tx.GetContext(ctx, &v, `
		SELECT id, org_id, channel, kind, run_id, title, octet_length(body) AS body_bytes, key, recipient_id, recipient, request_id,
		       expires_at, attempts, sent_at, failed_at, COALESCE(external_id, '') AS external_id,
		       COALESCE(last_error, '') AS last_error
		FROM deliveries.messages WHERE seq = $1 FOR UPDATE`, seq)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read message: %w", err)
	}
	return &v, nil
}

// recordMessage writes the audit row for a change to the message in the same
// transaction as the change. before is nil for a new message.
func (s *Store) recordMessage(ctx context.Context, tx *sqlx.Tx, action string, before, after *messageView, extra map[string]any) (func(), error) {
	detail := map[string]any{"after": after}
	if before != nil {
		detail["before"] = before
	}
	maps.Copy(detail, extra)
	actor, kind := audit.ActorOf(ctx)
	done, err := s.audit.RecordTx(ctx, tx, audit.Event{
		OrgID:        after.OrgID,
		Category:     auditCategory,
		Action:       action,
		ActorID:      actor,
		ActorKind:    kind,
		ResourceKind: auditKind,
		ResourceID:   after.ID.String(),
		Outcome:      "success",
		Detail:       detail,
	})
	if err != nil {
		return nil, fmt.Errorf("record message %s: %w", action, err)
	}
	return done, nil
}
