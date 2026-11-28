package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ErrNoActionType means no action type has that id.
var ErrNoActionType = errors.New("no such action type")

// ActionType is one action type and the level it stands at.
type ActionType struct {
	ID    uuid.UUID `db:"id"`
	OrgID string    `db:"org_id"`
	// Connector holds the connector's immutable package identifier, never
	// renamed and never given to a different package.
	Connector   string       `db:"connector"`
	Action      string       `db:"action"`
	TargetKind  string       `db:"target_kind"`
	Environment string       `db:"environment"`
	ReadOnly    bool         `db:"read_only"`
	Level       string       `db:"level"`
	CreatedAt   time.Time    `db:"created_at"`
	ResetAt     sql.NullTime `db:"reset_at"`
	// TightenedAt and TightenedBecause say when and why the action type last lost
	// autonomy; the count of approvals restarts there.
	TightenedAt      sql.NullTime   `db:"tightened_at"`
	TightenedBecause sql.NullString `db:"tightened_because"`
}

// ActionTypeSummary is an action type with how many decisions it holds.
type ActionTypeSummary struct {
	ActionType
	Decisions int          `db:"decisions"`
	LastAt    sql.NullTime `db:"last_at"`
	Streak    int          `db:"streak"`
}

// Reset is one return of an action type to its default.
type Reset struct {
	ID        uuid.UUID `db:"id"`
	FromLevel string    `db:"from_level"`
	ToLevel   string    `db:"to_level"`
	By        string    `db:"by"`
	At        time.Time `db:"at"`
}

const actionTypeColumns = `id, org_id, connector, action, target_kind, environment, read_only, level, created_at, reset_at, tightened_at, tightened_because`

// EnsureActionType returns the action type c identifies, creating it at c.Level when it is
// new. An existing action type keeps its level.
func (s *Store) EnsureActionType(ctx context.Context, c ActionType) (ActionType, error) {
	var out ActionType
	err := s.db.GetContext(ctx, &out, `
		INSERT INTO judgement.action_types (id, org_id, connector, action, target_kind, environment, read_only, level)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (org_id, connector, action, target_kind, environment)
		DO UPDATE SET read_only = judgement.action_types.read_only
		RETURNING `+actionTypeColumns,
		c.ID, c.OrgID, c.Connector, c.Action, c.TargetKind, c.Environment, c.ReadOnly, c.Level)
	if err != nil {
		return ActionType{}, fmt.Errorf("ensure action type: %w", err)
	}
	return out, nil
}

// ActionTypes returns every action type, most recently decided first.
func (s *Store) ActionTypes(ctx context.Context, orgID string) ([]ActionTypeSummary, error) {
	var out []ActionTypeSummary
	err := s.db.SelectContext(ctx, &out, `
		SELECT c.id, c.org_id, c.connector, c.action, c.target_kind, c.environment, c.read_only, c.level,
			c.created_at, c.reset_at, c.tightened_at, c.tightened_because,
			count(d.id) AS decisions, max(d.created_at) AS last_at,
			(SELECT count(*) FROM judgement.action_type_approvals a WHERE a.action_type_id = c.id AND a.counted) AS streak
		FROM judgement.action_types c
		LEFT JOIN judgement.decisions d ON d.org_id = c.org_id AND d.action_type_id = c.id AND NOT d.dry
		WHERE c.org_id = $1
		GROUP BY c.id
		ORDER BY coalesce(max(d.created_at), c.created_at) DESC, c.id`, orgID)
	if err != nil {
		return nil, fmt.Errorf("list action types: %w", err)
	}
	return out, nil
}

// ActionTypeByID returns one action type.
func (s *Store) ActionTypeByID(ctx context.Context, orgID string, id uuid.UUID) (ActionType, error) {
	var out ActionType
	err := s.db.GetContext(ctx, &out, `SELECT `+actionTypeColumns+` FROM judgement.action_types WHERE org_id = $1 AND id = $2`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ActionType{}, ErrNoActionType
	}
	if err != nil {
		return ActionType{}, fmt.Errorf("read action type: %w", err)
	}
	return out, nil
}

// ActionTypeDecisions returns an action type's newest decisions, newest first.
func (s *Store) ActionTypeDecisions(ctx context.Context, orgID string, actionTypeID uuid.UUID, limit int) ([]Decision, error) {
	var out []Decision
	err := s.db.SelectContext(ctx, &out, `
		SELECT `+decisionColumns+`, created_at
		FROM judgement.decisions
		WHERE org_id = $1 AND action_type_id = $2 AND NOT dry
		ORDER BY created_at DESC, id LIMIT $3`,
		orgID, actionTypeID, limit)
	if err != nil {
		return nil, fmt.Errorf("list action type decisions: %w", err)
	}
	return out, nil
}

// ActionTypeResets returns an action type's resets, newest first.
func (s *Store) ActionTypeResets(ctx context.Context, id uuid.UUID) ([]Reset, error) {
	var out []Reset
	err := s.db.SelectContext(ctx, &out, `
		SELECT id, from_level, to_level, by, at FROM judgement.action_type_resets
		WHERE action_type_id = $1 ORDER BY at DESC, id`, id)
	if err != nil {
		return nil, fmt.Errorf("list action type resets: %w", err)
	}
	return out, nil
}

// ResetActionType sets an action type to level and records the reset, in one transaction.
func (s *Store) ResetActionType(ctx context.Context, orgID string, id uuid.UUID, level, by string, at time.Time) (ActionType, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return ActionType{}, fmt.Errorf("reset action type: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var before ActionType
	err = tx.GetContext(ctx, &before, `SELECT `+actionTypeColumns+` FROM judgement.action_types WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ActionType{}, ErrNoActionType
	}
	if err != nil {
		return ActionType{}, fmt.Errorf("reset action type: %w", err)
	}
	var out ActionType
	if err := tx.GetContext(ctx, &out, `
		UPDATE judgement.action_types SET level = $2, reset_at = $3 WHERE id = $1 RETURNING `+actionTypeColumns, id, level, at); err != nil {
		return ActionType{}, fmt.Errorf("reset action type: %w", err)
	}
	// A reset starts the count again and withdraws an autonomy proposal that was waiting.
	if _, err := tx.ExecContext(ctx, `UPDATE judgement.action_type_approvals SET counted = false WHERE action_type_id = $1 AND counted`, id); err != nil {
		return ActionType{}, fmt.Errorf("reset action type: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE judgement.autonomy_proposals SET state = 'superseded' WHERE action_type_id = $1 AND state = 'pending'`, id); err != nil {
		return ActionType{}, fmt.Errorf("reset action type: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO judgement.action_type_resets (id, org_id, action_type_id, from_level, to_level, by, at)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, uuid.New(), orgID, id, before.Level, level, by, at); err != nil {
		return ActionType{}, fmt.Errorf("record reset: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ActionType{}, fmt.Errorf("reset action type: %w", err)
	}
	return out, nil
}
