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

	"github.com/archie-platform/archie-core/internal/platform/notify"
)

// Schedule is the kind row in events.schedules. Its name, owner, purpose,
// active state, end condition, review date, versions and draft live in
// proposals.artefacts under the same id.
type Schedule struct {
	ID           uuid.UUID      `db:"id"`
	OrgID        string         `db:"org_id"`
	Kind         string         `db:"kind"`
	Cron         string         `db:"cron"`
	EverySeconds sql.NullInt64  `db:"every_s"`
	AtTime       sql.NullTime   `db:"at_time"`
	TimeZone     string         `db:"time_zone"`
	WorkflowID   uuid.UUID      `db:"workflow_id"`
	Inputs       jsontext.Value `db:"inputs"`
	NextRunAt    sql.NullTime   `db:"next_run_at"`
	LastRunAt    sql.NullTime   `db:"last_run_at"`
	ExecutedRuns int            `db:"executed_runs"`
}

const scheduleColumns = `id, org_id, kind, cron, every_s, at_time, time_zone, workflow_id, inputs, next_run_at, last_run_at, executed_runs`

// ScheduleRun is one claimed firing of a schedule in events.schedule_runs.
type ScheduleRun struct {
	ID           uuid.UUID     `db:"id"`
	OrgID        string        `db:"org_id"`
	ScheduleID   uuid.UUID     `db:"schedule_id"`
	ScheduledFor time.Time     `db:"scheduled_for"`
	StartedAt    time.Time     `db:"started_at"`
	FinishedAt   sql.NullTime  `db:"finished_at"`
	RunID        uuid.NullUUID `db:"run_id"`
	EventID      uuid.NullUUID `db:"event_id"`
	Result       string        `db:"result"`
	Error        string        `db:"error"`
}

const (
	ScheduleRunRunning   = "running"
	ScheduleRunSucceeded = "succeeded"
	ScheduleRunFailed    = "failed"
	ScheduleRunSkipped   = "skipped"
)

type scheduleView struct {
	ID         uuid.UUID      `json:"id"`
	Kind       string         `json:"kind"`
	Cron       string         `json:"cron,omitzero"`
	EveryS     *int64         `json:"every_s,omitzero"`
	AtTime     *time.Time     `json:"at_time,omitzero"`
	TimeZone   string         `json:"time_zone"`
	WorkflowID uuid.UUID      `json:"workflow_id"`
	Inputs     jsontext.Value `json:"inputs,omitzero"`
	NextRunAt  *time.Time     `json:"next_run_at,omitzero"`
}

func readSchedule(orgID string, id uuid.UUID) func(context.Context, *sqlx.Tx) (snapshot, error) {
	return func(ctx context.Context, tx *sqlx.Tx) (snapshot, error) {
		var sc Schedule
		err := tx.GetContext(ctx, &sc, `
			SELECT `+scheduleColumns+` FROM events.schedules
			WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id)
		if errors.Is(err, sql.ErrNoRows) {
			return snapshot{}, nil
		}
		if err != nil {
			return snapshot{}, fmt.Errorf("read schedule: %w", err)
		}
		v := scheduleView{
			ID: sc.ID, Kind: sc.Kind, Cron: sc.Cron, TimeZone: sc.TimeZone,
			WorkflowID: sc.WorkflowID, Inputs: sc.Inputs,
		}
		if sc.EverySeconds.Valid {
			v.EveryS = &sc.EverySeconds.Int64
		}
		if sc.AtTime.Valid {
			v.AtTime = &sc.AtTime.Time
		}
		if sc.NextRunAt.Valid {
			v.NextRunAt = &sc.NextRunAt.Time
		}
		return snapshot{value: v}, nil
	}
}

// UpsertSchedule inserts or updates the schedule kind row s.ID names.
func (s *Store) UpsertSchedule(ctx context.Context, sc Schedule) error {
	if len(sc.Inputs) == 0 || string(sc.Inputs) == "null" {
		sc.Inputs = jsontext.Value(`{}`)
	}
	if sc.TimeZone == "" {
		sc.TimeZone = "UTC"
	}
	tg := target{orgID: sc.OrgID, kind: kindSchedule, id: sc.ID, read: readSchedule(sc.OrgID, sc.ID)}
	return s.audited(ctx, tg, func(tx *sqlx.Tx) error {
		res, err := tx.NamedExecContext(ctx, `
			INSERT INTO events.schedules (id, org_id, kind, cron, every_s, at_time, time_zone, workflow_id, inputs, next_run_at)
			VALUES (:id, :org_id, :kind, :cron, :every_s, :at_time, :time_zone, :workflow_id, :inputs, :next_run_at)
			ON CONFLICT (id) DO UPDATE
			SET kind = EXCLUDED.kind, cron = EXCLUDED.cron, every_s = EXCLUDED.every_s,
			    at_time = EXCLUDED.at_time, time_zone = EXCLUDED.time_zone,
			    workflow_id = EXCLUDED.workflow_id, inputs = EXCLUDED.inputs,
			    next_run_at = EXCLUDED.next_run_at, updated_at = now()
			WHERE events.schedules.org_id = EXCLUDED.org_id`, sc)
		if err != nil {
			return fmt.Errorf("save schedule: %w", err)
		}
		if n, err := res.RowsAffected(); err != nil || n == 0 {
			return ErrNotFound
		}
		return notify.Notify(ctx, tx, notify.Schedules)
	})
}

// Schedule returns one schedule kind row of orgID.
func (s *Store) Schedule(ctx context.Context, orgID string, id uuid.UUID) (Schedule, error) {
	var sc Schedule
	err := s.db.GetContext(ctx, &sc, `
		SELECT `+scheduleColumns+` FROM events.schedules WHERE org_id = $1 AND id = $2`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Schedule{}, ErrNotFound
	}
	if err != nil {
		return Schedule{}, fmt.Errorf("read schedule: %w", err)
	}
	return sc, nil
}

// AllSchedules returns every schedule kind row belonging to orgID.
func (s *Store) AllSchedules(ctx context.Context, orgID string) ([]Schedule, error) {
	var out []Schedule
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+scheduleColumns+` FROM events.schedules WHERE org_id = $1 ORDER BY id`, orgID); err != nil {
		return nil, fmt.Errorf("list schedules: %w", err)
	}
	return out, nil
}

// DueSchedules returns up to limit schedule rows of orgID whose next_run_at is
// at or before now, oldest first. It does not check the artefact's state, so the
// caller must.
func (s *Store) DueSchedules(ctx context.Context, orgID string, now time.Time, limit int) ([]Schedule, error) {
	var out []Schedule
	if err := s.db.SelectContext(ctx, &out, `
		SELECT `+scheduleColumns+` FROM events.schedules
		WHERE org_id = $1 AND next_run_at <= $2
		ORDER BY next_run_at LIMIT $3`, orgID, now.UTC(), limit); err != nil {
		return nil, fmt.Errorf("list due schedules: %w", err)
	}
	return out, nil
}

// NextScheduleRunAt returns the earliest next_run_at of orgID, or an invalid
// time when no schedule is armed.
func (s *Store) NextScheduleRunAt(ctx context.Context, orgID string) (sql.NullTime, error) {
	var next sql.NullTime
	if err := s.db.GetContext(ctx, &next, `
		SELECT min(next_run_at) FROM events.schedules WHERE org_id = $1 AND next_run_at IS NOT NULL`, orgID); err != nil {
		return sql.NullTime{}, fmt.Errorf("read next schedule run: %w", err)
	}
	return next, nil
}

// ScheduleDepth returns how many of orgID's schedules are due now and how long
// the oldest has been due.
func (s *Store) ScheduleDepth(ctx context.Context, orgID string) (int, time.Duration, error) {
	var d struct {
		Claimable int     `db:"claimable"`
		Oldest    float64 `db:"oldest"`
	}
	err := s.db.GetContext(ctx, &d, `
		SELECT count(*) AS claimable, coalesce(EXTRACT(EPOCH FROM (now() - min(next_run_at))), 0)::float8 AS oldest
		FROM events.schedules WHERE org_id = $1 AND next_run_at <= now()`, orgID)
	if err != nil {
		return 0, 0, fmt.Errorf("read schedules queue depth: %w", err)
	}
	return d.Claimable, time.Duration(d.Oldest * float64(time.Second)), nil
}

// ClearScheduleNextRun stops a retired or paused schedule from queuing again.
func (s *Store) ClearScheduleNextRun(ctx context.Context, orgID string, id uuid.UUID) error {
	res, err := notify.InTx(ctx, s.db, notify.Schedules, func(ctx context.Context, tx *sqlx.Tx) (sql.Result, error) {
		return tx.ExecContext(ctx, `
			UPDATE events.schedules SET next_run_at = NULL, updated_at = now()
			WHERE org_id = $1 AND id = $2`, orgID, id)
	})
	if err != nil {
		return fmt.Errorf("clear schedule next run: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return ErrNotFound
	}
	return nil
}

// ClaimScheduleSlot claims scheduledFor for scheduleID inside a row-locked
// transaction, expiring stale running slots, recording a skipped slot if an
// active run is still running, and advancing next_run_at to nextRunAt. A claim
// that is not skipped also increments executed_runs in the same transaction.
func (s *Store) ClaimScheduleSlot(ctx context.Context, orgID string, scheduleID uuid.UUID, scheduledFor time.Time, nextRunAt sql.NullTime, now time.Time, staleAfter time.Duration) (ScheduleRun, bool, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return ScheduleRun{}, false, fmt.Errorf("begin schedule claim: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	var currentNext sql.NullTime
	if err := tx.GetContext(ctx, &currentNext, `
		SELECT next_run_at FROM events.schedules WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, scheduleID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return ScheduleRun{}, false, nil
		}
		return ScheduleRun{}, false, fmt.Errorf("lock schedule: %w", err)
	}
	if !currentNext.Valid || currentNext.Time.After(now) {
		return ScheduleRun{}, false, nil
	}
	if err := failStaleRuns(ctx, tx, scheduleID, now, staleAfter); err != nil {
		return ScheduleRun{}, false, err
	}
	result, err := pickClaimResult(ctx, tx, scheduleID)
	if err != nil {
		return ScheduleRun{}, false, err
	}
	sr := ScheduleRun{
		ID: uuid.New(), OrgID: orgID, ScheduleID: scheduleID,
		ScheduledFor: scheduledFor.UTC(), StartedAt: now.UTC(), Result: result,
	}
	if result == ScheduleRunSkipped {
		sr.FinishedAt = sql.NullTime{Time: now.UTC(), Valid: true}
		sr.Error = "previous scheduled run is still running"
	}
	executed := 0
	if result != ScheduleRunSkipped {
		executed = 1
	}
	res, err := tx.NamedExecContext(ctx, `
		INSERT INTO events.schedule_runs (id, org_id, schedule_id, scheduled_for, started_at, finished_at, result, error)
		VALUES (:id, :org_id, :schedule_id, :scheduled_for, :started_at, :finished_at, :result, :error)
		ON CONFLICT (schedule_id, scheduled_for) DO NOTHING`, sr)
	if err != nil {
		return ScheduleRun{}, false, fmt.Errorf("insert schedule run: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil || n == 0 {
		return ScheduleRun{}, false, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE events.schedules
		SET next_run_at = $3, last_run_at = $4, updated_at = now(),
		    executed_runs = executed_runs + $5
		WHERE org_id = $1 AND id = $2`, orgID, scheduleID, nextRunAt, now.UTC(), executed); err != nil {
		return ScheduleRun{}, false, fmt.Errorf("advance schedule next run: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return ScheduleRun{}, false, fmt.Errorf("commit schedule claim: %w", err)
	}
	return sr, true, nil
}

func failStaleRuns(ctx context.Context, tx *sqlx.Tx, scheduleID uuid.UUID, now time.Time, staleAfter time.Duration) error {
	if staleAfter <= 0 {
		return nil
	}
	cutoff := now.Add(-staleAfter).UTC()
	if _, err := tx.ExecContext(ctx, `
		UPDATE events.schedule_runs
		SET result = 'failed', finished_at = $3, error = 'timed out before finishing'
		WHERE schedule_id = $1 AND result = 'running' AND started_at < $2`,
		scheduleID, cutoff, now.UTC()); err != nil {
		return fmt.Errorf("expire stale schedule runs: %w", err)
	}
	return nil
}

func pickClaimResult(ctx context.Context, tx *sqlx.Tx, scheduleID uuid.UUID) (string, error) {
	var inFlight int
	if err := tx.GetContext(ctx, &inFlight, `
		SELECT count(*) FROM events.schedule_runs WHERE schedule_id = $1 AND result = 'running'`, scheduleID); err != nil {
		return "", fmt.Errorf("check running schedule slot: %w", err)
	}
	if inFlight > 0 {
		return ScheduleRunSkipped, nil
	}
	return ScheduleRunRunning, nil
}

// RequestScheduleRun records an ad-hoc manual run of scheduleID at now without
// shifting its recurring next_run_at schedule.
func (s *Store) RequestScheduleRun(ctx context.Context, orgID string, scheduleID uuid.UUID, now time.Time) (ScheduleRun, error) {
	sr := ScheduleRun{
		ID: uuid.New(), OrgID: orgID, ScheduleID: scheduleID,
		ScheduledFor: now.UTC(), StartedAt: now.UTC(), Result: ScheduleRunRunning,
	}
	if _, err := s.db.NamedExecContext(ctx, `
		INSERT INTO events.schedule_runs (id, org_id, schedule_id, scheduled_for, started_at, result)
		VALUES (:id, :org_id, :schedule_id, :scheduled_for, :started_at, :result)`, sr); err != nil {
		return ScheduleRun{}, fmt.Errorf("record requested schedule run: %w", err)
	}
	return sr, nil
}

// FinishScheduleRun updates srID with its terminal result, optional workflow run
// and emitted tick event.
func (s *Store) FinishScheduleRun(ctx context.Context, orgID string, runRowID uuid.UUID, result string, runID, eventID uuid.NullUUID, errText string, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `
		UPDATE events.schedule_runs
		SET result = $3, finished_at = $4, run_id = $5, event_id = $6, error = $7
		WHERE org_id = $1 AND id = $2`,
		orgID, runRowID, result, at.UTC(), runID, eventID, errText); err != nil {
		return fmt.Errorf("finish schedule run: %w", err)
	}
	return nil
}

// ScheduleRuns returns up to limit runs of scheduleID, newest first.
func (s *Store) ScheduleRuns(ctx context.Context, orgID string, scheduleID uuid.UUID, limit int) ([]ScheduleRun, error) {
	if limit <= 0 {
		limit = 50
	}
	var out []ScheduleRun
	if err := s.db.SelectContext(ctx, &out, `
		SELECT id, org_id, schedule_id, scheduled_for, started_at, finished_at, run_id, event_id, result, error
		FROM events.schedule_runs
		WHERE org_id = $1 AND schedule_id = $2
		ORDER BY scheduled_for DESC, started_at DESC LIMIT $3`, orgID, scheduleID, limit); err != nil {
		return nil, fmt.Errorf("list schedule runs: %w", err)
	}
	return out, nil
}

// PruneScheduleRuns removes finished runs older than before or beyond keep most
// recent runs per schedule.
func (s *Store) PruneScheduleRuns(ctx context.Context, orgID string, before time.Time, keep int) (int64, error) {
	if keep < 1 {
		keep = 50
	}
	res, err := s.db.ExecContext(ctx, `
		DELETE FROM events.schedule_runs r
		WHERE r.org_id = $1 AND r.result <> 'running' AND (
			r.scheduled_for < $2 OR r.id IN (
				SELECT id FROM (
					SELECT id, row_number() OVER (PARTITION BY schedule_id ORDER BY scheduled_for DESC, started_at DESC) AS rn
					FROM events.schedule_runs WHERE org_id = $1 AND result <> 'running'
				) ranked WHERE rn > $3
			)
		)`, orgID, before.UTC(), keep)
	if err != nil {
		return 0, fmt.Errorf("prune schedule runs: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// RecordScheduleTick stores a dispatched schedule tick event so runs started
// by a schedule keep origin provenance without entering unmatched grouping.
func (s *Store) RecordScheduleTick(ctx context.Context, orgID string, scheduleID uuid.UUID, slot time.Time, fields jsontext.Value) (uuid.UUID, error) {
	id := uuid.New()
	sourceEventID := fmt.Sprintf("schedule:%s@%s", scheduleID, slot.UTC().Format(time.RFC3339Nano))
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO events.events (id, org_id, declared_event_type, source_event_id, fields, occurred_at, dispatched_at, matched)
		VALUES ($1, $2, 'schedule.tick', $3, $4, $5, $5, true)
		ON CONFLICT DO NOTHING`,
		id, orgID, sourceEventID, fields, slot.UTC())
	if err != nil {
		return uuid.Nil, fmt.Errorf("record schedule tick: %w", err)
	}
	var actual uuid.UUID
	if err := s.db.GetContext(ctx, &actual, `
		SELECT id FROM events.events
		WHERE org_id = $1 AND source_id IS NULL AND declared_event_type = 'schedule.tick' AND source_event_id = $2`,
		orgID, sourceEventID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return id, nil
		}
		return uuid.Nil, fmt.Errorf("read recorded schedule tick: %w", err)
	}
	return actual, nil
}
