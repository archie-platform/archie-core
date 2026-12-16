// Package store holds the SQL persistence for append-only audit events.
package store

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// EventRow is one row in audit.events.
type EventRow struct {
	ID           uuid.UUID      `db:"id"`
	OrgID        string         `db:"org_id"`
	At           time.Time      `db:"at"`
	Category     string         `db:"category"`
	Action       string         `db:"action"`
	ActorID      string         `db:"actor_id"`
	ActorKind    string         `db:"actor_kind"`
	ResourceKind string         `db:"resource_kind"`
	ResourceID   string         `db:"resource_id"`
	Outcome      string         `db:"outcome"`
	TraceID      string         `db:"trace_id"`
	Detail       jsontext.Value `db:"detail"`
}

// Filter narrows List queries on audit.events.
type Filter struct {
	OrgID    string
	Category string
	Action   string
	ActorID  string
	Since    time.Time
	Until    time.Time
	Limit    int
	Offset   int
}

// Store persists and queries audit.events.
type Store struct {
	db *sqlx.DB
}

// New returns a Store backed by db.
func New(db *sqlx.DB) *Store {
	return &Store{db: db}
}

// Insert appends row to audit.events.
func (s *Store) Insert(ctx context.Context, row EventRow) error {
	return InsertTx(ctx, s.db, row)
}

// InsertTx appends row to audit.events through ex, which is usually the
// transaction that makes the change the row records.
func InsertTx(ctx context.Context, ex sqlx.ExecerContext, row EventRow) error {
	if _, err := ex.ExecContext(ctx, `
		INSERT INTO audit.events (
			id, org_id, at, category, action, actor_id, actor_kind,
			resource_kind, resource_id, outcome, trace_id, detail
		) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12)`,
		row.ID, row.OrgID, row.At, row.Category, row.Action, row.ActorID,
		row.ActorKind, row.ResourceKind, row.ResourceID, row.Outcome, row.TraceID, row.Detail,
	); err != nil {
		return fmt.Errorf("insert audit event: %w", err)
	}
	return nil
}

// List returns events matching f ordered newest first.
func (s *Store) List(ctx context.Context, f Filter) ([]EventRow, error) {
	var out []EventRow
	if err := s.db.SelectContext(ctx, &out, `
		SELECT id, org_id, at, category, action, actor_id, actor_kind,
		       resource_kind, resource_id, outcome, trace_id, detail
		FROM audit.events
		WHERE org_id = $1
		  AND ($2 = '' OR category = $2)
		  AND ($3 = '' OR action = $3)
		  AND ($4 = '' OR actor_id = $4)
		  AND ($5::timestamptz IS NULL OR at >= $5)
		  AND ($6::timestamptz IS NULL OR at < $6)
		ORDER BY at DESC, id DESC
		LIMIT $7 OFFSET $8`,
		f.OrgID, f.Category, f.Action, f.ActorID,
		nullTime(f.Since), nullTime(f.Until), f.Limit, f.Offset,
	); err != nil {
		return nil, fmt.Errorf("list audit events: %w", err)
	}
	return out, nil
}

// VocabularyRow is one category and action recorded in the audit log.
type VocabularyRow struct {
	Category string `db:"category"`
	Action   string `db:"action"`
}

// Vocabulary returns the distinct categories and actions recorded for org,
// ordered by category then action.
func (s *Store) Vocabulary(ctx context.Context, orgID string) ([]VocabularyRow, error) {
	var out []VocabularyRow
	if err := s.db.SelectContext(ctx, &out, `
		SELECT DISTINCT category, action FROM audit.events WHERE org_id = $1 ORDER BY category, action`, orgID); err != nil {
		return nil, fmt.Errorf("read audit vocabulary: %w", err)
	}
	return out, nil
}

func nullTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

const (
	// pruneBatch is one delete's bound; pruneMaxBatches keeps a single sweep
	// from owning the table for an unbounded time. The budget is shared
	// across every category the sweep prunes.
	pruneBatch      = 10_000
	pruneMaxBatches = 100
	// pruneLockKey names the transaction-scoped advisory lock a sweep takes.
	pruneLockKey = "archie.audit.prune"
)

// ErrPruneBusy reports that another retention sweep holds the lock.
var ErrPruneBusy = errors.New("audit retention sweep already running")

// Prune deletes this organisation's events of each category in cutoffs older
// than that category's cutoff, in bounded batches under a transaction-scoped
// advisory lock, and returns the total removed. The categories are the
// caller's policy: nothing else is deleted.
func (s *Store) Prune(ctx context.Context, orgID string, cutoffs map[string]time.Time) (int64, error) {
	if len(cutoffs) == 0 {
		return 0, nil
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("prune audit events: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	if err := tx.QueryRowxContext(ctx, `SELECT pg_try_advisory_xact_lock(hashtext($1))`, pruneLockKey).Scan(&locked); err != nil {
		return 0, fmt.Errorf("audit prune lock: %w", err)
	}
	if !locked {
		return 0, ErrPruneBusy
	}
	var total int64
	budget := pruneMaxBatches
	for _, category := range slices.Sorted(maps.Keys(cutoffs)) {
		cutoff := cutoffs[category].UTC()
		for budget > 0 {
			res, err := tx.ExecContext(ctx, `
				DELETE FROM audit.events WHERE id IN (
					SELECT id FROM audit.events
					WHERE org_id = $1 AND category = $2 AND at < $3
					LIMIT $4
				)`, orgID, category, cutoff, pruneBatch)
			if err != nil {
				return 0, fmt.Errorf("prune audit events: %w", err)
			}
			removed, err := res.RowsAffected()
			if err != nil {
				return 0, fmt.Errorf("prune audit events: %w", err)
			}
			total += removed
			budget--
			if removed < pruneBatch {
				break
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("prune audit events: %w", err)
	}
	return total, nil
}
