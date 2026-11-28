// Package store holds the alerts module's SQL: the alerts and the rules that
// turn a source's events into them.
package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// Rule declares how one source's events become alerts.
type Rule struct {
	OrgID           string    `db:"org_id" json:"-"`
	SourceID        uuid.UUID `db:"source_id" json:"source_id"`
	OpenType        string    `db:"open_type" json:"open_type"`
	ResolveType     string    `db:"resolve_type" json:"resolve_type"`
	KeyPath         string    `db:"key_path" json:"key_path"`
	TitlePath       string    `db:"title_path" json:"title_path"`
	SummaryPath     string    `db:"summary_path" json:"summary_path"`
	SeverityPath    string    `db:"severity_path" json:"severity_path"`
	DefaultSeverity string    `db:"default_severity" json:"default_severity"`
	TargetKind      string    `db:"target_kind" json:"target_kind"`
	TargetPath      string    `db:"target_path" json:"target_path"`
	LabelsPath      string    `db:"labels_path" json:"labels_path"`
}

// Alert is one condition a source reported.
type Alert struct {
	ID               uuid.UUID      `db:"id"`
	OrgID            string         `db:"org_id"`
	SourceID         uuid.UUID      `db:"source_id"`
	Key              string         `db:"key"`
	State            string         `db:"state"`
	Severity         string         `db:"severity"`
	Title            string         `db:"title"`
	Summary          string         `db:"summary"`
	TargetKind       string         `db:"target_kind"`
	TargetID         string         `db:"target_id"`
	Labels           jsontext.Value `db:"labels"`
	OpenedEventID    uuid.UUID      `db:"opened_event_id"`
	ResolvedEventID  uuid.NullUUID  `db:"resolved_event_id"`
	RunID            uuid.NullUUID  `db:"run_id"`
	OpenedAt         time.Time      `db:"opened_at"`
	AcknowledgedAt   sql.NullTime   `db:"acknowledged_at"`
	AcknowledgedByID sql.NullString `db:"acknowledged_by_id"`
	ResolvedAt       sql.NullTime   `db:"resolved_at"`
	SuppressedUntil  sql.NullTime   `db:"suppressed_until"`
	UpdatedAt        time.Time      `db:"updated_at"`
}

// ErrNotFound means no such alert or rule.
var ErrNotFound = errors.New("not found")

// ErrTransition means the alert's state doesn't allow the change.
var ErrTransition = errors.New("alert state doesn't allow that")

const alertColumns = `id, org_id, source_id, key, state, severity, title, summary, target_kind, target_id, labels,
	opened_event_id, resolved_event_id, run_id, opened_at, acknowledged_at, acknowledged_by_id, resolved_at,
	suppressed_until, updated_at`

// Store is the alerts module's Postgres store.
type Store struct {
	db    *sqlx.DB
	audit Recorder
}

// New returns a store on db.
func New(db *sqlx.DB) *Store { return &Store{db: db} }

// RuleFor returns the rule for a source, and false when the source declares
// no alerts.
func RuleFor(ctx context.Context, q sqlx.QueryerContext, orgID string, sourceID uuid.UUID) (Rule, bool, error) {
	var r Rule
	err := sqlx.GetContext(ctx, q, &r, `
		SELECT org_id, source_id, open_type, resolve_type, key_path, title_path, summary_path, severity_path,
		       default_severity, target_kind, target_path, labels_path
		FROM alerts.rules WHERE org_id = $1 AND source_id = $2`, orgID, sourceID)
	if errors.Is(err, sql.ErrNoRows) {
		return Rule{}, false, nil
	}
	if err != nil {
		return Rule{}, false, fmt.Errorf("read alert rule: %w", err)
	}
	return r, true, nil
}

// Open records a firing condition. A repeat from the same source with the same
// key updates the open alert instead of opening another. It reports whether a
// new alert was opened.
func (s *Store) Open(ctx context.Context, tx *sqlx.Tx, a Alert) (Alert, bool, func(), error) {
	var row struct {
		Alert
		Inserted bool `db:"inserted"`
	}
	err := tx.GetContext(ctx, &row, `
		INSERT INTO alerts.alerts (id, org_id, source_id, key, state, severity, title, summary, target_kind, target_id,
		                           labels, opened_event_id, opened_at)
		VALUES ($1, $2, $3, $4, 'open', $5, $6, $7, $8, $9, $10, $11, $12)
		ON CONFLICT (org_id, source_id, key) WHERE (state <> 'resolved')
		DO UPDATE SET severity = EXCLUDED.severity, title = EXCLUDED.title, summary = EXCLUDED.summary,
		              labels = EXCLUDED.labels, updated_at = now()
		RETURNING `+alertColumns+`, (xmax = 0) AS inserted`,
		a.ID, a.OrgID, a.SourceID, a.Key, a.Severity, a.Title, a.Summary, a.TargetKind, a.TargetID, a.Labels,
		a.OpenedEventID, a.OpenedAt)
	if err != nil {
		return Alert{}, false, nil, fmt.Errorf("open alert: %w", err)
	}
	if !row.Inserted {
		return row.Alert, false, func() {}, nil
	}
	done, err := s.record(ctx, tx, "open", nil, &row.Alert)
	return row.Alert, true, done, err
}

// Resolve closes the unresolved alert a source's resolve event names. It
// returns false when there is none, which is a resolve for a condition that
// was never seen or was already resolved.
func (s *Store) Resolve(ctx context.Context, tx *sqlx.Tx, orgID string, sourceID uuid.UUID, key string, eventID uuid.UUID, at time.Time) (Alert, bool, func(), error) {
	before, err := lockOpen(ctx, tx, orgID, sourceID, key)
	if errors.Is(err, ErrNotFound) {
		return Alert{}, false, func() {}, nil
	}
	if err != nil {
		return Alert{}, false, nil, err
	}
	var after Alert
	if err := tx.GetContext(ctx, &after, `
		UPDATE alerts.alerts SET state = 'resolved', resolved_at = $2, resolved_event_id = $3, suppressed_until = NULL,
		       updated_at = now()
		WHERE id = $1 RETURNING `+alertColumns, before.ID, at, eventID); err != nil {
		return Alert{}, false, nil, fmt.Errorf("resolve alert: %w", err)
	}
	done, err := s.record(ctx, tx, "resolve", &before, &after)
	return after, true, done, err
}

func lockOpen(ctx context.Context, tx *sqlx.Tx, orgID string, sourceID uuid.UUID, key string) (Alert, error) {
	var a Alert
	err := tx.GetContext(ctx, &a, `
		SELECT `+alertColumns+` FROM alerts.alerts
		WHERE org_id = $1 AND source_id = $2 AND key = $3 AND state <> 'resolved' FOR UPDATE`, orgID, sourceID, key)
	if errors.Is(err, sql.ErrNoRows) {
		return Alert{}, ErrNotFound
	}
	if err != nil {
		return Alert{}, fmt.Errorf("read open alert: %w", err)
	}
	return a, nil
}

// Get returns one alert.
func (s *Store) Get(ctx context.Context, orgID string, id uuid.UUID) (Alert, error) {
	var a Alert
	err := s.db.GetContext(ctx, &a, `SELECT `+alertColumns+` FROM alerts.alerts WHERE org_id = $1 AND id = $2`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Alert{}, ErrNotFound
	}
	if err != nil {
		return Alert{}, fmt.Errorf("read alert: %w", err)
	}
	return a, nil
}

// Filter narrows a list of alerts. Empty fields match everything.
type Filter struct {
	State      string
	Severity   string
	SourceID   uuid.NullUUID
	TargetKind string
	TargetID   string
	Limit      int
}

// List returns alerts newest first.
func (s *Store) List(ctx context.Context, orgID string, f Filter) ([]Alert, error) {
	var out []Alert
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+alertColumns+` FROM alerts.alerts
		WHERE org_id = $1
		  AND ($2 = '' OR state = $2)
		  AND ($3 = '' OR severity = $3)
		  AND ($4::uuid IS NULL OR source_id = $4)
		  AND ($5 = '' OR target_kind = $5)
		  AND ($6 = '' OR target_id = $6)
		ORDER BY opened_at DESC, id LIMIT $7`,
		orgID, f.State, f.Severity, f.SourceID, f.TargetKind, f.TargetID, f.Limit); err != nil {
		return nil, fmt.Errorf("list alerts: %w", err)
	}
	return out, nil
}

// Acknowledge records that someone is working an open alert.
func (s *Store) Acknowledge(ctx context.Context, orgID string, id uuid.UUID, by string) (Alert, error) {
	return s.transition(ctx, orgID, id, "acknowledge", `
		UPDATE alerts.alerts SET state = 'acknowledged', acknowledged_at = now(), acknowledged_by_id = $3,
		       updated_at = now()
		WHERE org_id = $1 AND id = $2 AND state = 'open' RETURNING `+alertColumns, by)
}

// Suppress silences an unresolved alert until a time.
func (s *Store) Suppress(ctx context.Context, orgID string, id uuid.UUID, until time.Time) (Alert, error) {
	return s.transition(ctx, orgID, id, "suppress", `
		UPDATE alerts.alerts SET state = 'suppressed', suppressed_until = $3, updated_at = now()
		WHERE org_id = $1 AND id = $2 AND state IN ('open', 'acknowledged') RETURNING `+alertColumns, until)
}

// Reopen returns an acknowledged or suppressed alert to open.
func (s *Store) Reopen(ctx context.Context, orgID string, id uuid.UUID) (Alert, error) {
	return s.transition(ctx, orgID, id, "reopen", `
		UPDATE alerts.alerts SET state = 'open', acknowledged_at = NULL, acknowledged_by_id = NULL,
		       suppressed_until = NULL, updated_at = now()
		WHERE org_id = $1 AND id = $2 AND state IN ('acknowledged', 'suppressed')
		RETURNING `+alertColumns)
}

// AttachRun records the run working an alert, unless it already has one.
func AttachRun(ctx context.Context, tx *sqlx.Tx, orgID string, id, runID uuid.UUID) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE alerts.alerts SET run_id = COALESCE(run_id, $3), updated_at = now()
		WHERE org_id = $1 AND id = $2`, orgID, id, runID); err != nil {
		return fmt.Errorf("attach run: %w", err)
	}
	return nil
}

func (s *Store) transition(ctx context.Context, orgID string, id uuid.UUID, action, query string, args ...any) (Alert, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return Alert{}, fmt.Errorf("begin %s: %w", action, err)
	}
	defer func() { _ = tx.Rollback() }()
	var before Alert
	if err := tx.GetContext(ctx, &before, `SELECT `+alertColumns+` FROM alerts.alerts WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id); errors.Is(err, sql.ErrNoRows) {
		return Alert{}, ErrNotFound
	} else if err != nil {
		return Alert{}, fmt.Errorf("read alert: %w", err)
	}
	var after Alert
	if err := tx.GetContext(ctx, &after, query, append([]any{orgID, id}, args...)...); errors.Is(err, sql.ErrNoRows) {
		return Alert{}, ErrTransition
	} else if err != nil {
		return Alert{}, fmt.Errorf("%s alert: %w", action, err)
	}
	done, err := s.record(ctx, tx, action, &before, &after)
	if err != nil {
		return Alert{}, err
	}
	if err := tx.Commit(); err != nil {
		return Alert{}, fmt.Errorf("commit %s: %w", action, err)
	}
	done()
	return after, nil
}

// Rules returns every source's rule.
func (s *Store) Rules(ctx context.Context, orgID string) ([]Rule, error) {
	var out []Rule
	if err := s.db.SelectContext(ctx, &out, `
		SELECT org_id, source_id, open_type, resolve_type, key_path, title_path, summary_path, severity_path,
		       default_severity, target_kind, target_path, labels_path
		FROM alerts.rules WHERE org_id = $1 ORDER BY source_id`, orgID); err != nil {
		return nil, fmt.Errorf("list alert rules: %w", err)
	}
	return out, nil
}

// PutRule sets a source's rule, replacing any it had, and audits the change.
func (s *Store) PutRule(ctx context.Context, r Rule) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin put alert rule: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	before, had, err := RuleFor(ctx, tx, r.OrgID, r.SourceID)
	if err != nil {
		return err
	}
	if _, err := tx.NamedExecContext(ctx, `
		INSERT INTO alerts.rules (org_id, source_id, open_type, resolve_type, key_path, title_path, summary_path,
		                          severity_path, default_severity, target_kind, target_path, labels_path)
		VALUES (:org_id, :source_id, :open_type, :resolve_type, :key_path, :title_path, :summary_path,
		        :severity_path, :default_severity, :target_kind, :target_path, :labels_path)
		ON CONFLICT (org_id, source_id) DO UPDATE SET open_type = EXCLUDED.open_type,
		       resolve_type = EXCLUDED.resolve_type, key_path = EXCLUDED.key_path, title_path = EXCLUDED.title_path,
		       summary_path = EXCLUDED.summary_path, severity_path = EXCLUDED.severity_path,
		       default_severity = EXCLUDED.default_severity, target_kind = EXCLUDED.target_kind,
		       target_path = EXCLUDED.target_path, labels_path = EXCLUDED.labels_path, updated_at = now()`, r); err != nil {
		return fmt.Errorf("put alert rule: %w", err)
	}
	var prev *Rule
	if had {
		prev = &before
	}
	done, err := s.recordRule(ctx, tx, "put_rule", prev, &r)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit put alert rule: %w", err)
	}
	done()
	return nil
}

// DeleteRule removes a source's rule. Its open alerts stay.
func (s *Store) DeleteRule(ctx context.Context, orgID string, sourceID uuid.UUID) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin delete alert rule: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	before, had, err := RuleFor(ctx, tx, orgID, sourceID)
	if err != nil {
		return err
	}
	if !had {
		return ErrNotFound
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM alerts.rules WHERE org_id = $1 AND source_id = $2`, orgID, sourceID); err != nil {
		return fmt.Errorf("delete alert rule: %w", err)
	}
	done, err := s.recordRule(ctx, tx, "delete_rule", &before, nil)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit delete alert rule: %w", err)
	}
	done()
	return nil
}
