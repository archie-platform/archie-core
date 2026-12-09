package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// FirstRun is whether an organisation's starter set has been drafted.
type FirstRun struct {
	OrgID      string     `db:"org_id"`
	State      string     `db:"state"`
	StartedAt  time.Time  `db:"started_at"`
	FinishedAt *time.Time `db:"finished_at"`
	Drafted    int        `db:"drafted"`
	Error      string     `db:"error"`
}

// ClaimFirstRun takes the right to draft the starter set. A first claim always
// succeeds. A later one succeeds only for an explicit redo, or when the earlier
// attempt failed a minute ago or has been drafting longer than stale, which
// means its process is gone. It reports whether the caller holds the claim.
func (s *Store) ClaimFirstRun(ctx context.Context, orgID string, redo bool, stale time.Duration) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO proposals.first_run (org_id, state) VALUES ($1, 'drafting')
		ON CONFLICT (org_id) DO UPDATE
		SET state = 'drafting', started_at = now(), finished_at = NULL, error = ''
		WHERE ($2 AND proposals.first_run.state <> 'drafting')
		   OR (proposals.first_run.state = 'failed' AND proposals.first_run.finished_at < now() - interval '1 minute')
		   OR (proposals.first_run.state = 'drafting' AND proposals.first_run.started_at < now() - make_interval(secs => $3))`,
		orgID, redo, stale.Seconds())
	if err != nil {
		return false, fmt.Errorf("claim first run: %w", err)
	}
	n, _ := res.RowsAffected()
	return n == 1, nil
}

// FinishFirstRun records how a claimed drafting ended: failed when failure is
// not empty.
func (s *Store) FinishFirstRun(ctx context.Context, orgID string, drafted int, failure string) error {
	state := "done"
	if failure != "" {
		state = "failed"
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE proposals.first_run SET state = $2, finished_at = now(), drafted = $3, error = $4
		WHERE org_id = $1 AND state = 'drafting'`, orgID, state, drafted, failure)
	if err != nil {
		return fmt.Errorf("finish first run: %w", err)
	}
	return nil
}

// FirstRun returns the organisation's first-run record, if drafting has been
// claimed.
func (s *Store) FirstRun(ctx context.Context, orgID string) (FirstRun, bool, error) {
	var out FirstRun
	err := s.db.GetContext(ctx, &out, `
		SELECT org_id, state, started_at, finished_at, drafted, error FROM proposals.first_run WHERE org_id = $1`, orgID)
	if errors.Is(err, sql.ErrNoRows) {
		return FirstRun{}, false, nil
	}
	if err != nil {
		return FirstRun{}, false, fmt.Errorf("read first run: %w", err)
	}
	return out, true, nil
}

// StarterProposals returns the proposals drafted from the starter set, newest
// first.
func (s *Store) StarterProposals(ctx context.Context, orgID string) ([]Proposal, error) {
	var out []Proposal
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+proposalColumns+` FROM proposals.proposals
		WHERE org_id = $1 AND evidence ->> 'starter' IS NOT NULL ORDER BY created_at DESC, id`, orgID); err != nil {
		return nil, fmt.Errorf("list starter proposals: %w", err)
	}
	return out, nil
}

// ModelCall is one call to a model, with everything sent and received.
type ModelCall struct {
	ID        uuid.UUID      `db:"id" json:"id"`
	OrgID     string         `db:"org_id" json:"-"`
	Purpose   string         `db:"purpose" json:"purpose"`
	Model     string         `db:"model" json:"model"`
	Request   jsontext.Value `db:"request" json:"request"`
	Response  jsontext.Value `db:"response" json:"response,omitzero"`
	Error     string         `db:"error" json:"error,omitzero"`
	CreatedAt time.Time      `db:"created_at" json:"created_at"`
}

// modelCallRow scans request/response as []byte because SQL NULL cannot scan
// directly into jsontext.Value.
type modelCallRow struct {
	ID        uuid.UUID `db:"id"`
	OrgID     string    `db:"org_id"`
	Purpose   string    `db:"purpose"`
	Model     string    `db:"model"`
	Request   []byte    `db:"request"`
	Response  []byte    `db:"response"`
	Error     string    `db:"error"`
	CreatedAt time.Time `db:"created_at"`
}

// RecordModelCall stores a call, including one that failed.
func (s *Store) RecordModelCall(ctx context.Context, c ModelCall) error {
	var response any
	if len(c.Response) > 0 {
		response = string(c.Response)
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO proposals.model_calls (id, org_id, purpose, model, request, response, error)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, c.ID, c.OrgID, c.Purpose, c.Model, string(c.Request), response, c.Error)
	if err != nil {
		return fmt.Errorf("record model call: %w", err)
	}
	return nil
}

// ModelCalls returns the newest calls for a purpose.
func (s *Store) ModelCalls(ctx context.Context, orgID, purpose string, limit int) ([]ModelCall, error) {
	var rows []modelCallRow
	if err := s.db.SelectContext(ctx, &rows, `
		SELECT id, org_id, purpose, model, request, response, error, created_at FROM proposals.model_calls
		WHERE org_id = $1 AND purpose = $2 ORDER BY created_at DESC LIMIT $3`, orgID, purpose, limit); err != nil {
		return nil, fmt.Errorf("list model calls: %w", err)
	}
	out := make([]ModelCall, len(rows))
	for i, r := range rows {
		out[i] = ModelCall{
			ID:        r.ID,
			OrgID:     r.OrgID,
			Purpose:   r.Purpose,
			Model:     r.Model,
			Request:   jsontext.Value(r.Request),
			Response:  jsontext.Value(r.Response),
			Error:     r.Error,
			CreatedAt: r.CreatedAt,
		}
	}
	return out, nil
}
