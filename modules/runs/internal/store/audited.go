package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
)

const auditCategory = "runs"

// UseAudit records every workflow, draft and run change an operator or an
// agent makes through rec, in the transaction that makes it.
func (s *Store) UseAudit(rec audit.TxRecorder) { s.rec = rec }

// workflowSnapshot is a workflow apart from its versions, as an audit row
// stores it.
type workflowSnapshot struct {
	ID      uuid.UUID `json:"id"`
	Name    string    `json:"name"`
	Enabled bool      `json:"enabled"`
}

func snapshotWorkflow(w Identity) workflowSnapshot {
	return workflowSnapshot{ID: w.ID, Name: w.Name, Enabled: !w.Disabled}
}

// versionSnapshot is one published version of a workflow document.
type versionSnapshot struct {
	Version   int       `json:"version"`
	Body      string    `json:"body"`
	Calls     Calls     `json:"calls,omitzero"`
	CreatedBy string    `json:"created_by"`
	ID        uuid.UUID `json:"workflow_id"`
}

// draftSnapshot is the unpublished edit of a workflow.
type draftSnapshot struct {
	WorkflowID  uuid.UUID `json:"workflow_id"`
	Body        string    `json:"body"`
	BaseVersion int       `json:"base_version"`
	Revision    int       `json:"revision"`
	UpdatedBy   string    `json:"updated_by"`
}

func snapshotDraft(d Draft) draftSnapshot {
	return draftSnapshot{WorkflowID: d.WorkflowID, Body: d.Body, BaseVersion: d.BaseVersion, Revision: d.Revision, UpdatedBy: d.UpdatedBy}
}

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

// lockIdentity reads a workflow that isn't deleted for update inside tx.
func lockIdentity(ctx context.Context, tx *sqlx.Tx, orgID string, id uuid.UUID) (Identity, error) {
	var w Identity
	err := tx.GetContext(ctx, &w, `
		SELECT `+identityColumns+` FROM runs.workflows w
		WHERE w.org_id = $1 AND w.id = $2 AND w.deleted_at IS NULL FOR UPDATE OF w`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Identity{}, ErrNoWorkflow
	}
	if err != nil {
		return Identity{}, err
	}
	return w, nil
}
