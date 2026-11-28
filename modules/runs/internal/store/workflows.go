package store

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

var (
	// ErrNoWorkflow means no workflow has that id or name, or it has no such
	// version.
	ErrNoWorkflow = errors.New("no such workflow")
	// ErrNameTaken means another workflow in the organisation has the name.
	ErrNameTaken = errors.New("another workflow has that name")
	// ErrVersionConflict means the workflow's latest version is not the one
	// the writer expected.
	ErrVersionConflict = errors.New("the workflow has another version than expected")
	// ErrDraftConflict means the stored draft is not the revision the writer
	// last saw.
	ErrDraftConflict = errors.New("the draft changed since it was read")
	// ErrNoDraft means the workflow has no draft.
	ErrNoDraft = errors.New("no such draft")
)

// Identity is a workflow apart from its versions.
type Identity struct {
	ID      uuid.UUID `db:"id"`
	Name    string    `db:"name"`
	Owner   string    `db:"owner"`
	Purpose string    `db:"purpose"`
	// Disabled is a workflow nothing may start. The zero value is enabled.
	Disabled bool `db:"disabled"`
	// Deleted is a workflow that was retired; its runs still read it.
	Deleted bool `db:"deleted"`
}

// Workflow is one stored version of a workflow document.
type Workflow struct {
	Identity
	Version int    `db:"version"`
	Body    string `db:"body"`
	// Calls maps each workflow name the version calls, hands off to or runs
	// after an approval onto the id it resolved to when the version was
	// published.
	Calls     Calls     `db:"calls"`
	CreatedBy string    `db:"created_by"`
	CreatedAt time.Time `db:"created_at"`
}

// Calls maps workflow names onto workflow ids. It is stored as a JSON object.
type Calls map[string]uuid.UUID

// Scan decodes a JSON object.
func (c *Calls) Scan(src any) error {
	switch v := src.(type) {
	case []byte:
		return json.Unmarshal(v, c)
	case string:
		return json.Unmarshal([]byte(v), c)
	}
	return fmt.Errorf("scan calls: %T is not JSON text", src)
}

// Draft is the unpublished edit of a workflow.
type Draft struct {
	WorkflowID  uuid.UUID `db:"workflow_id"`
	Name        string    `db:"name"`
	Body        string    `db:"body"`
	BaseVersion int       `db:"base_version"`
	Revision    int       `db:"revision"`
	UpdatedBy   string    `db:"updated_by"`
	UpdatedAt   time.Time `db:"updated_at"`
}

// Stats is what a workflow's runs add up to. Dry runs are not counted.
type Stats struct {
	WorkflowID uuid.UUID `db:"workflow_id"`
	Workflow   string    `db:"workflow"`
	Total      int       `db:"total"`
	Succeeded  int       `db:"succeeded"`
	// Failed counts runs that failed, parked or were declined.
	Failed int `db:"failed"`
	// Active counts runs that haven't ended.
	Active    int       `db:"active"`
	LastRunID string    `db:"last_run_id"`
	LastState string    `db:"last_state"`
	LastRunAt time.Time `db:"last_run_at"`
}

// EnsureWorkflowRow ensures the workflow kind table holds a row for id.
func (s *Store) EnsureWorkflowRow(ctx context.Context, orgID string, id uuid.UUID) error {
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO runs.workflows (id, org_id) VALUES ($1, $2) ON CONFLICT (id) DO NOTHING`, id, orgID); err != nil {
		return fmt.Errorf("store workflow row: %w", err)
	}
	return nil
}

// RunStats returns run aggregates grouped by workflow_id. The caller resolves
// workflow names and live status through the artefacts store.
func (s *Store) RunStats(ctx context.Context, orgID string) ([]Stats, error) {
	var out []Stats
	if err := s.db.SelectContext(ctx, &out, `
		SELECT r.workflow_id,
		       count(*) AS total,
		       count(*) FILTER (WHERE r.state = 'succeeded') AS succeeded,
		       count(*) FILTER (WHERE r.state IN ('failed', 'parked', 'declined')) AS failed,
		       count(*) FILTER (WHERE r.state IN ('queued', 'running', 'waiting', 'waiting_approval')) AS active,
		       (array_agg(r.id::text ORDER BY r.created_at DESC))[1] AS last_run_id,
		       (array_agg(r.state ORDER BY r.created_at DESC))[1] AS last_state,
		       max(r.created_at) AS last_run_at
		FROM runs.runs r
		WHERE r.org_id = $1 AND NOT r.dry AND r.workflow_id IS NOT NULL
		GROUP BY r.workflow_id`, orgID); err != nil {
		return nil, fmt.Errorf("count workflow runs: %w", err)
	}
	return out, nil
}

// ActiveRuns counts a workflow's runs that haven't ended.
func (s *Store) ActiveRuns(ctx context.Context, orgID string, id uuid.UUID) (int, error) {
	var n int
	if err := s.db.GetContext(ctx, &n, `
		SELECT count(*) FROM runs.runs
		WHERE org_id = $1 AND workflow_id = $2 AND NOT dry AND state IN ('queued', 'running', 'waiting', 'waiting_approval')`, orgID, id); err != nil {
		return 0, fmt.Errorf("count active runs: %w", err)
	}
	return n, nil
}
