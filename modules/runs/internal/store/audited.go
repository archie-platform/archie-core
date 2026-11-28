package store

import (
	"context"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
)

const auditCategory = "runs"

// UseAudit records every run change an operator or an agent makes through rec,
// in the transaction that makes it.
func (s *Store) UseAudit(rec audit.TxRecorder) { s.rec = rec }

// runSnapshot is a run as an audit row stores it. The input and the overlay
// stay in the run: they can hold event payloads.
type runSnapshot struct {
	ID         uuid.UUID `json:"id"`
	WorkflowID uuid.UUID `json:"workflow_id,omitzero"`
	Version    int       `json:"workflow_version,omitzero"`
	State      string    `json:"state"`
	Dry        bool      `json:"dry,omitzero"`
	StartKey   string    `json:"start_key,omitzero"`
	From       string    `json:"retried_from,omitzero"`
	Stopped    []string  `json:"stopped,omitzero"`
}

func record(ctx context.Context, tx sqlx.ExecerContext, b *audit.Batch, action, kind string, id uuid.UUID, before, after any) error {
	return b.Record(ctx, tx, audit.ChangeEvent(ctx, auditCategory, action, kind, id.String(), before, after))
}
