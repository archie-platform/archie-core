// Package store holds the runs module's SQL. Every write a worker makes is
// fenced by its lease token, so a worker that lost its lease writes nothing.
package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/internal/platform/notify"
	"github.com/archie-platform/archie-core/modules/audit"
)

// uniqueViolation is the SQLSTATE for a duplicate key, as a unique index raises.
const uniqueViolation = "23505"

// Run states.
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateWaiting   = "waiting"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
	// StateParked is a run stopped for an operator, by a failed step or a
	// workflow.finish step. It is retried from a step.
	StateParked = "parked"
	// StateWaitingApproval and StateDeclined are the other endings a
	// workflow.finish step chooses.
	StateWaitingApproval = "waiting_approval"
	StateDeclined        = "declined"
)

// MarkerBase is where a run's markers are numbered, far above any step a
// workflow takes, so a marker never shifts the position a replay depends on.
const MarkerBase = 1 << 20

// Step outcomes.
const (
	OutcomeDone    = "done"
	OutcomeFailed  = "failed"
	OutcomeUnknown = "unknown"
)

var (
	// ErrLeaseLost means the writer no longer holds the run's lease.
	ErrLeaseLost = errors.New("lease lost")
	// ErrStepExists means the step was already recorded, by this run's replay
	// or by a previous lease holder.
	ErrStepExists = errors.New("step already recorded")
	// ErrNoRun means the organisation has no such run to retry.
	ErrNoRun = errors.New("no such run")
	// ErrNotEnded means the run is still going, or was cancelled, so it has no
	// step to restart from.
	ErrNotEnded = errors.New("run has not ended")
	// ErrNoStep means the run never reached the step it was to retry from.
	ErrNoStep = errors.New("run did not reach that step")
	// ErrEnded means the run has already ended, so there is nothing to cancel.
	ErrEnded = errors.New("run has already ended")
)

// Run is a claimed run.
type Run struct {
	ID         uuid.UUID `db:"id"`
	OrgID      string    `db:"org_id"`
	WorkflowID uuid.UUID `db:"workflow_id"`
	// Workflow is the workflow's name when the run was claimed.
	Workflow string `db:"workflow"`
	// Version is the workflow version the run started under.
	Version  int            `db:"workflow_version"`
	Input    jsontext.Value `db:"input"`
	Attempts int            `db:"attempts"`
	// Dry marks a dry run, and Overlay is the document and policy it runs
	// under; a dry run pins no stored version.
	Dry bool `db:"dry"`
	// Scan into []byte because live runs have a SQL NULL overlay.
	Overlay []byte `db:"overlay"`
	// CallDepth is how many workflow.call steps lie between this run and the
	// run that started the chain.
	CallDepth int `db:"call_depth"`
	// DeadlineAt is the optional event-relative deadline for this run.
	DeadlineAt sql.NullTime `db:"deadline_at"`
	// ClaimableAt is when the run became claimable: its creation, its wake
	// time, or the lease expiry that let a worker claim it again.
	ClaimableAt time.Time `db:"claimable_at"`
}

// Step is one recorded step of a run.
type Step struct {
	RunID   uuid.UUID      `db:"run_id"`
	Seq     int            `db:"seq"`
	Name    string         `db:"name"`
	Outcome string         `db:"outcome"`
	Output  jsontext.Value `db:"output"`
	Error   sql.NullString `db:"error"`
}

// Store is the runs module's Postgres store.
type Store struct {
	db  *sqlx.DB
	rec audit.TxRecorder
	// changed is told after every write that moves a run, so a mounted view
	// re-reads instead of polling.
	changed func()
	// woke is told after the commit of every write that makes a run claimable
	// now, so an idle worker claims it without waiting for a timer.
	woke func()
	// rescheduled is told after a run parks with a wake_at, so the due timer
	// recomputes its deadline.
	rescheduled func()
}

// New returns a store on db.
func New(db *sqlx.DB) *Store {
	return &Store{db: db}
}

// UseChange sets the function told after every write that moves a run.
func (s *Store) UseChange(changed func()) { s.changed = changed }

// UseWake sets the functions told after a commit that makes a run claimable
// (woke) and after a run parks until a time (rescheduled).
func (s *Store) UseWake(woke, rescheduled func()) { s.woke, s.rescheduled = woke, rescheduled }

func (s *Store) wake() {
	if s.woke != nil {
		s.woke()
	}
}

func (s *Store) wakeIf(queued bool) {
	if queued {
		s.wake()
	}
}

func (s *Store) change() {
	if s.changed != nil {
		s.changed()
	}
}

// NewRun is a run to queue.
type NewRun struct {
	OrgID string
	// WorkflowID is uuid.Nil only for a test run of a document that isn't a
	// workflow yet.
	WorkflowID uuid.UUID
	Version    int
	StartKey   string
	Input      jsontext.Value
	Dry        bool
	Overlay    jsontext.Value
	// CallDepth is the depth of a run started by a call.
	CallDepth int
	// ParentSignal is the signal key to send the run that called this one
	// when this run ends; empty for a run nothing waits on.
	ParentSignal string
	// DeadlineAt caps the run (and any approvals it asks) by an absolute
	// event-relative deadline.
	DeadlineAt *time.Time
	// Repository is the repository the run touches, as the same key every run
	// on it computes; empty for a run that names none. Only one run at a time
	// holds a repository.
	Repository string
}

// Start inserts a queued run. A run with the same organisation and start key
// is not inserted again; its id is returned instead.
func (s *Store) Start(ctx context.Context, n NewRun) (uuid.UUID, error) {
	key := sql.NullString{String: n.StartKey, Valid: n.StartKey != ""}
	var deadline sql.NullTime
	if n.DeadlineAt != nil && !n.DeadlineAt.IsZero() {
		deadline = sql.NullTime{Time: n.DeadlineAt.UTC(), Valid: true}
	}
	var id uuid.UUID
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		err := tx.GetContext(ctx, &id, `
			INSERT INTO runs.runs (id, org_id, workflow_id, workflow_version, start_key, input, state, dry, overlay, deadline_at, repository)
			VALUES ($1, $2, $3, $4, $5, $6, 'queued', $7, $8, $9, NULLIF($10, ''))
			ON CONFLICT (org_id, start_key) DO NOTHING
			RETURNING id`, uuid.New(), n.OrgID, nullID(n.WorkflowID), n.Version, key, n.Input, n.Dry, nullJSON(n.Overlay), deadline, n.Repository)
		if errors.Is(err, sql.ErrNoRows) && key.Valid {
			return tx.GetContext(ctx, &id, `SELECT id FROM runs.runs WHERE org_id = $1 AND start_key = $2`, n.OrgID, n.StartKey)
		}
		if err != nil {
			return err
		}
		if err := record(ctx, tx, b, "start", "run", id, nil, runSnapshot{
			ID: id, WorkflowID: n.WorkflowID, Version: n.Version, State: StateQueued, Dry: n.Dry, StartKey: n.StartKey,
		}); err != nil {
			return err
		}
		return notify.Notify(ctx, tx, notify.Runs)
	})
	if err != nil {
		return uuid.Nil, fmt.Errorf("start run: %w", err)
	}
	s.change()
	s.wake()
	return id, nil
}

// StartFor inserts a queued run on behalf of a run whose lease the token
// holds. The start key makes it idempotent, so a replayed step or a restarted
// worker gets the run already started. A non-empty ParentSignal links the new
// run to the parent: its ending signals the parent under that key. The start is
// recorded as the parent's own action.
func (s *Store) StartFor(ctx context.Context, token, parent uuid.UUID, n NewRun) (uuid.UUID, error) {
	if n.StartKey == "" {
		return uuid.Nil, errors.New("start run: a run started for another needs a start key")
	}
	var link uuid.NullUUID
	if n.ParentSignal != "" {
		link = uuid.NullUUID{UUID: parent, Valid: true}
	}
	var id uuid.UUID
	ctx = audit.WithAgent(ctx, parent.String())
	err := audit.InTx(ctx, s.db, s.rec, func(tx *sqlx.Tx, b *audit.Batch) error {
		err := tx.GetContext(ctx, &id, `
			INSERT INTO runs.runs (id, org_id, workflow_id, workflow_version, start_key, input, state, parent_run_id, parent_signal, call_depth, repository)
			SELECT $1, $2, $3, $4, $5, $6, 'queued', $7, NULLIF($8, ''), $9, NULLIF($12, '')
			WHERE EXISTS (SELECT 1 FROM runs.runs WHERE id = $10 AND lease_token = $11)
			ON CONFLICT (org_id, start_key) DO NOTHING
			RETURNING id`, uuid.New(), n.OrgID, n.WorkflowID, n.Version, n.StartKey, n.Input, link, n.ParentSignal, n.CallDepth, parent, token, n.Repository)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.GetContext(ctx, &id, `SELECT id FROM runs.runs WHERE org_id = $1 AND start_key = $2`, n.OrgID, n.StartKey)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrLeaseLost
			}
			return err
		}
		if err != nil {
			return err
		}
		if err := record(ctx, tx, b, "start", "run", id, nil, runSnapshot{
			ID: id, WorkflowID: n.WorkflowID, Version: n.Version, State: StateQueued, StartKey: n.StartKey,
		}); err != nil {
			return err
		}
		return notify.Notify(ctx, tx, notify.Runs)
	})
	if errors.Is(err, ErrLeaseLost) {
		return uuid.Nil, ErrLeaseLost
	}
	if err != nil {
		return uuid.Nil, fmt.Errorf("start run: %w", err)
	}
	s.change()
	s.wake()
	return id, nil
}

// claimableRuns is the predicate that makes a run claimable now: queued,
// waiting until a wake time that has passed, or running under a lease that has
// lapsed, and its repository not held by another run. Claim and QueueDepth both
// read it, so the queue's depth counts exactly what a claim would take.
const claimableRuns = `(c.state = 'queued'
			   OR (c.state = 'waiting' AND c.wake_at <= now())
			   OR (c.state = 'running' AND c.lease_expires_at < now()))
			  AND (c.repository IS NULL OR NOT EXISTS (
			      SELECT 1 FROM runs.runs holder
			      WHERE holder.repository = c.repository AND holder.state = 'running' AND holder.id <> c.id))`

// Claim takes the oldest run that is queued, due to wake, or whose lease has
// expired, and whose repository no running run holds. SKIP LOCKED only keeps
// claimers from waiting on each other; correctness rests on the lease token
// every later write is fenced by, and on the unique index that stops two runs
// holding one repository.
func (s *Store) Claim(ctx context.Context, owner string, token uuid.UUID, ttl time.Duration) (Run, bool, error) {
	var run Run
	err := s.db.GetContext(ctx, &run, `
		UPDATE runs.runs r
		SET state = 'running', lease_token = $1, lease_owner = $2,
		    lease_expires_at = now() + make_interval(secs => $3),
		    attempts = attempts + 1, updated_at = now()
		FROM (
			SELECT c.id,
			       CASE WHEN c.state = 'queued' THEN c.created_at
			            WHEN c.state = 'waiting' THEN c.wake_at
			            ELSE c.lease_expires_at END AS claimable_at
			FROM runs.runs c
			WHERE `+claimableRuns+`
			ORDER BY c.created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1) c
		WHERE r.id = c.id
		RETURNING r.id, r.org_id, r.workflow_id, '' AS workflow, r.workflow_version, r.input, r.attempts, r.dry, r.overlay, r.call_depth, r.deadline_at, c.claimable_at`, token, owner, ttl.Seconds())
	if errors.Is(err, sql.ErrNoRows) {
		return Run{}, false, nil
	}
	// Another worker claimed a run on the same repository between this claim's
	// search and its write. That run holds the repository now, so the next
	// claim finds a run somewhere else.
	if repositoryHeld(err) {
		return Run{}, false, nil
	}
	if err != nil {
		return Run{}, false, fmt.Errorf("claim run: %w", err)
	}
	s.change()
	return run, true, nil
}

// NextDue returns how long until the earliest wake_at of a waiting run or
// lease expiry of a running one, measured by the database clock so a host
// clock that runs ahead cannot fire early. ok is false when neither exists. A
// negative duration means a run is already due.
func (s *Store) NextDue(ctx context.Context) (d time.Duration, ok bool, err error) {
	var secs sql.NullFloat64
	err = s.db.GetContext(ctx, &secs, `
		SELECT EXTRACT(EPOCH FROM (min(due) - now()))::float8
		FROM (
			SELECT min(wake_at) AS due FROM runs.runs WHERE state = 'waiting'
			UNION ALL
			SELECT min(lease_expires_at) FROM runs.runs WHERE state = 'running'
		) AS t`)
	if err != nil {
		return 0, false, fmt.Errorf("next due run: %w", err)
	}
	if !secs.Valid {
		return 0, false, nil
	}
	return time.Duration(secs.Float64 * float64(time.Second)), true, nil
}

// QueueDepth returns how many runs are claimable now and how long the oldest
// has been claimable.
func (s *Store) QueueDepth(ctx context.Context) (int, time.Duration, error) {
	var d struct {
		Claimable int     `db:"claimable"`
		Oldest    float64 `db:"oldest"`
	}
	err := s.db.GetContext(ctx, &d, `
		SELECT count(*) AS claimable,
		       coalesce(EXTRACT(EPOCH FROM (now() - min(CASE WHEN c.state = 'queued' THEN c.created_at
	                                                     WHEN c.state = 'waiting' THEN c.wake_at
	                                                     ELSE c.lease_expires_at END))), 0)::float8 AS oldest
		FROM runs.runs c
		WHERE `+claimableRuns)
	if err != nil {
		return 0, 0, fmt.Errorf("read runs queue depth: %w", err)
	}
	return d.Claimable, time.Duration(d.Oldest * float64(time.Second)), nil
}

// RenewLease extends the lease while the token still holds it.
func (s *Store) RenewLease(ctx context.Context, id, token uuid.UUID, ttl time.Duration) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE runs.runs SET lease_expires_at = now() + make_interval(secs => $3), updated_at = now()
		WHERE id = $1 AND lease_token = $2`, id, token, ttl.Seconds())
	if err != nil {
		return false, fmt.Errorf("renew lease: %w", err)
	}
	return affected(res) == 1, nil
}

// Steps returns a run's recorded steps in order.
func (s *Store) Steps(ctx context.Context, id uuid.UUID) ([]Step, error) {
	var steps []Step
	if err := s.db.SelectContext(ctx, &steps, `
		SELECT run_id, seq, name, outcome, coalesce(output, 'null') AS output, error FROM runs.steps
		WHERE run_id = $1 ORDER BY seq`, id); err != nil {
		return nil, fmt.Errorf("load steps: %w", err)
	}
	return steps, nil
}

// RecordStep writes a step if the token holds the lease and the step is new.
func (s *Store) RecordStep(ctx context.Context, token uuid.UUID, step Step) error {
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO runs.steps (run_id, seq, name, outcome, output, error)
		SELECT $1, $2, $3, $4, $5, $6
		WHERE EXISTS (SELECT 1 FROM runs.runs WHERE id = $1 AND lease_token = $7)
		ON CONFLICT (run_id, seq) DO NOTHING`,
		step.RunID, step.Seq, step.Name, step.Outcome, nullJSON(step.Output), step.Error, token)
	if err != nil {
		return fmt.Errorf("record step: %w", err)
	}
	if affected(res) == 1 {
		return nil
	}
	return s.whyNotWritten(ctx, step.RunID, token)
}

// Suspend releases the lease and parks the run until wakeAt or a signal for
// waitingFor. A signal that arrived before the park queues the run at once.
func (s *Store) Suspend(ctx context.Context, id, token uuid.UUID, wakeAt *time.Time, waitingFor string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("suspend run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var state string
	err = tx.GetContext(ctx, &state, `
		UPDATE runs.runs r
		SET state = CASE WHEN $4 <> '' AND EXISTS (
		                SELECT 1 FROM runs.signals s WHERE s.run_id = r.id AND s.key = $4)
		            THEN 'queued' ELSE 'waiting' END,
		    wake_at = $3, waiting_for = NULLIF($4, ''),
		    lease_token = NULL, lease_owner = NULL, lease_expires_at = NULL, updated_at = now()
		WHERE id = $1 AND lease_token = $2
		RETURNING state`, id, token, wakeAt, waitingFor)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return fmt.Errorf("suspend run: %w", err)
	}
	if state == StateQueued {
		if err := notify.Notify(ctx, tx, notify.Runs); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("suspend run: %w", err)
	}
	s.change()
	switch {
	case state == StateQueued:
		s.wake()
	case wakeAt != nil && s.rescheduled != nil:
		s.rescheduled()
	}
	return nil
}

// Ended describes how a run ended. Error is the failure text, and Detail is
// the ending's explanation, such as a workflow.finish step's detail.
type Ended struct {
	State  string
	Result jsontext.Value
	Error  string
	Detail string
	// Outputs are the outputs the workflow declares and the run wrote, as a
	// JSON object.
	Outputs jsontext.Value
}

// Finish records how a run ended while the token holds the lease, and tells
// the run waiting on it, if any, in the same transaction so that a crash
// cannot leave the parent waiting for a run that has ended.
func (s *Store) Finish(ctx context.Context, id, token uuid.UUID, e Ended) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		UPDATE runs.runs
		SET state = $3, result = $4, error = NULLIF($5, ''), detail = NULLIF($6, ''), outputs = $7,
		    finished_at = now(), updated_at = now(),
		    lease_token = NULL, lease_owner = NULL, lease_expires_at = NULL
		WHERE id = $1 AND lease_token = $2`, id, token, e.State, nullJSON(e.Result), e.Error, e.Detail, nullJSON(e.Outputs))
	if err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	if affected(res) == 0 {
		return ErrLeaseLost
	}
	queued, err := signalParent(ctx, tx, id)
	if err != nil {
		return err
	}
	if queued {
		if err := notify.Notify(ctx, tx, notify.Runs); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("finish run: %w", err)
	}
	s.change()
	s.wakeIf(queued)
	return nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// signalParent tells the run that called this one how it ended, and wakes it
// if it is waiting. Only an ending an operator or the caller must act on
// counts: a run waiting for approval has not ended, and its caller keeps
// waiting. The first ending wins, so a later retry of a parked child does not
// change what the parent was told. A parent that has already ended is not told
// at all: nothing reads the signal, and a cancelled parent must stay cancelled.
// It reports whether it queued the parent.
func signalParent(ctx context.Context, q execer, id uuid.UUID) (bool, error) {
	res, err := q.ExecContext(ctx, `
		WITH ended AS (
			SELECT parent_run_id, parent_signal,
			       jsonb_build_object('state', state, 'detail', coalesce(detail, ''),
			                          'error', coalesce(error, ''), 'outputs', coalesce(outputs, 'null'::jsonb)) AS payload
			FROM runs.runs
			WHERE id = $1 AND parent_signal IS NOT NULL
			  AND state IN ('succeeded', 'failed', 'cancelled', 'parked', 'declined')),
		sent AS (
			INSERT INTO runs.signals (run_id, key, payload)
			SELECT e.parent_run_id, e.parent_signal, e.payload FROM ended e
			JOIN runs.runs p ON p.id = e.parent_run_id
			WHERE p.state NOT IN ('succeeded', 'failed', 'cancelled', 'declined')
			ON CONFLICT (run_id, key) DO NOTHING)
		UPDATE runs.runs r SET state = 'queued', wake_at = NULL, updated_at = now()
		FROM ended e
		WHERE r.id = e.parent_run_id AND r.state = 'waiting' AND r.waiting_for = e.parent_signal`, id)
	if err != nil {
		return false, fmt.Errorf("signal parent run: %w", err)
	}
	return affected(res) > 0, nil
}

// restartable are the states a run may be restarted from: it has ended, or it
// is parked for an operator.
var restartable = []string{StateParked, StateFailed, StateSucceeded, StateDeclined}

// Retry queues an ended or parked run to run again from a step, keeping what the steps
// before it recorded: the run replays them without repeating their effects.
// from names the step; empty means the step the run last reached. What that
// step and every later one recorded is forgotten, including the markers that
// stop an effect starting twice, so the step runs afresh.
func (s *Store) Retry(ctx context.Context, orgID string, id uuid.UUID, from string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("retry run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	b := audit.NewBatch(s.rec)
	var state string
	err = tx.GetContext(ctx, &state, `SELECT state FROM runs.runs WHERE org_id = $1 AND id = $2 AND NOT dry FOR UPDATE`, orgID, id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNoRun
	case err != nil:
		return fmt.Errorf("retry run: %w", err)
	case !slices.Contains(restartable, state):
		return ErrNotEnded
	}
	var at struct {
		Marker   int `db:"marker"`
		FirstSeq int `db:"first_seq"`
	}
	err = tx.GetContext(ctx, &at, `
		SELECT seq AS marker, (output #>> '{}')::int AS first_seq FROM runs.steps
		WHERE run_id = $1 AND name LIKE 'at:%' AND ($2 = '' OR name = 'at:' || $2)
		ORDER BY seq DESC LIMIT 1`, id, from)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNoStep
	}
	if err != nil {
		return fmt.Errorf("find step: %w", err)
	}
	// A call being retried starts a fresh child: the old one is detached, so
	// its ending no longer reaches this run, and the signal it already sent is
	// forgotten.
	if _, err := tx.ExecContext(ctx, `
		WITH retried AS (
			SELECT 'call:' || substr(name, length('call-start:') + 1) AS signal FROM runs.steps
			WHERE run_id = $1 AND name LIKE 'call-start:%' AND ((seq >= $2 AND seq < $3) OR seq >= $4)),
		gone AS (
			DELETE FROM runs.signals WHERE run_id = $1 AND key IN (SELECT signal FROM retried))
		UPDATE runs.runs SET parent_run_id = NULL, parent_signal = NULL, start_key = NULL
		WHERE parent_run_id = $1 AND parent_signal IN (SELECT signal FROM retried)`,
		id, at.FirstSeq, MarkerBase, at.Marker); err != nil {
		return fmt.Errorf("detach calls: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM runs.steps WHERE run_id = $1 AND ((seq >= $2 AND seq < $3) OR seq >= $4)`,
		id, at.FirstSeq, MarkerBase, at.Marker); err != nil {
		return fmt.Errorf("forget steps: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE runs.runs
		SET state = 'queued', result = NULL, outputs = NULL, error = NULL, detail = NULL, finished_at = NULL,
		    wake_at = NULL, waiting_for = NULL, updated_at = now()
		WHERE id = $1`, id); err != nil {
		return fmt.Errorf("queue run: %w", err)
	}
	if err := record(ctx, tx, b, "retry", "run", id,
		runSnapshot{ID: id, State: state}, runSnapshot{ID: id, State: StateQueued, From: from}); err != nil {
		return err
	}
	if err := notify.Notify(ctx, tx, notify.Runs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("retry run: %w", err)
	}
	b.Committed()
	s.change()
	s.wake()
	return nil
}

// Signal stores a signal for a run and queues the run if it is waiting for it.
func (s *Store) Signal(ctx context.Context, id uuid.UUID, key string, payload jsontext.Value) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("signal run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO runs.signals (run_id, key, payload) VALUES ($1, $2, $3)
		ON CONFLICT (run_id, key) DO NOTHING`, id, key, payload); err != nil {
		return fmt.Errorf("store signal: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE runs.runs SET state = 'queued', wake_at = NULL, updated_at = now()
		WHERE id = $1 AND state = 'waiting' AND waiting_for = $2`, id, key); err != nil {
		return fmt.Errorf("wake run: %w", err)
	}
	if err := notify.Notify(ctx, tx, notify.Runs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("signal run: %w", err)
	}
	s.change()
	s.wake()
	return nil
}

// SignalForOrg stores a signal for a run in orgID and queues the run if it is
// waiting for it. A run that does not exist in orgID is ignored.
func (s *Store) SignalForOrg(ctx context.Context, orgID string, id uuid.UUID, key string, payload jsontext.Value) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("signal run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.ExecContext(ctx, `
		INSERT INTO runs.signals (run_id, key, payload)
		SELECT id, $3, $4 FROM runs.runs WHERE id = $1 AND org_id = $2
		ON CONFLICT (run_id, key) DO NOTHING`, id, orgID, key, payload)
	if err != nil {
		return fmt.Errorf("store signal: %w", err)
	}
	woke, err := tx.ExecContext(ctx, `
		UPDATE runs.runs SET state = 'queued', wake_at = NULL, updated_at = now()
		WHERE id = $1 AND org_id = $2 AND state = 'waiting' AND waiting_for = $3`, id, orgID, key)
	if err != nil {
		return fmt.Errorf("wake run: %w", err)
	}
	if affected(woke) > 0 {
		if err := notify.Notify(ctx, tx, notify.Runs); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("signal run: %w", err)
	}
	if affected(res) > 0 || affected(woke) > 0 {
		s.change()
	}
	if affected(woke) > 0 {
		s.wake()
	}
	return nil
}

// Signalled returns the payload of a run's signal, if one arrived.
func (s *Store) Signalled(ctx context.Context, id uuid.UUID, key string) (jsontext.Value, bool, error) {
	var payload jsontext.Value
	err := s.db.GetContext(ctx, &payload, `SELECT payload FROM runs.signals WHERE run_id = $1 AND key = $2`, id, key)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("read signal: %w", err)
	}
	return payload, true, nil
}

// cancelDepth bounds how far Cancel follows workflow.call children. It matches
// the call depth limit a call chain is started under.
const cancelDepth = 5

// Cancel asks a run, and every run it started through workflow.call, to stop.
// A run not currently held ends at once; a held one sees the request at its
// next step and its worker ends it. The named run must belong to the
// organisation and must not have ended: ending is a terminal state, so there
// is nothing left to cancel. Already-ended descendants are left alone. Only
// the named run tells its own caller: the descendants' callers are being
// cancelled in the same transaction.
func (s *Store) Cancel(ctx context.Context, orgID string, id uuid.UUID, by string) error {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("cancel run: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	b := audit.NewBatch(s.rec)
	var state string
	err = tx.GetContext(ctx, &state, `SELECT state FROM runs.runs WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrNoRun
	case err != nil:
		return fmt.Errorf("cancel run: %w", err)
	case state == StateSucceeded || state == StateFailed || state == StateCancelled || state == StateDeclined:
		return ErrEnded
	}
	stopped, err := stopTree(ctx, tx, id)
	if err != nil {
		return err
	}
	if err := recordCancel(ctx, tx, stopped, by); err != nil {
		return err
	}
	queued, err := signalParent(ctx, tx, id)
	if err != nil {
		return err
	}
	var after string
	if err := tx.GetContext(ctx, &after, `SELECT state FROM runs.runs WHERE id = $1`, id); err != nil {
		return fmt.Errorf("cancel run: %w", err)
	}
	ids := make([]string, 0, len(stopped))
	for _, stoppedID := range stopped {
		ids = append(ids, stoppedID.String())
	}
	if err := record(ctx, tx, b, "cancel", "run", id,
		runSnapshot{ID: id, State: state}, runSnapshot{ID: id, State: after, Stopped: ids}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("cancel run: %w", err)
	}
	b.Committed()
	s.change()
	s.wakeIf(queued)
	return nil
}

// stepCancel names the trail entry a stopped run records.
const stepCancel = "cancel"

// cancelEntry is what that entry holds: the principal that asked for the stop.
// When the run stopped is the entry's own time.
type cancelEntry struct {
	By string `json:"by,omitzero"`
}

// stopTree marks a run and the runs it called cancelled, returning the runs it
// stopped. A run already executing is asked to stop and ends at its next step.
func stopTree(ctx context.Context, tx *sqlx.Tx, id uuid.UUID) ([]uuid.UUID, error) {
	rows, err := tx.QueryContext(ctx, `
		WITH RECURSIVE tree(id, depth) AS (
			SELECT id, 0 FROM runs.runs WHERE id = $1
			UNION ALL
			SELECT c.id, t.depth + 1 FROM runs.runs c JOIN tree t ON c.parent_run_id = t.id
			WHERE t.depth < $2)
		UPDATE runs.runs
		SET cancel_requested = true, updated_at = now(),
		    state = CASE WHEN state IN ('queued', 'waiting', 'parked', 'waiting_approval') THEN 'cancelled' ELSE state END,
		    finished_at = CASE WHEN state IN ('queued', 'waiting', 'parked', 'waiting_approval') THEN now() ELSE finished_at END
		WHERE id IN (SELECT id FROM tree) AND state NOT IN ('succeeded', 'failed', 'cancelled', 'declined')
		RETURNING id`,
		id, cancelDepth)
	if err != nil {
		return nil, fmt.Errorf("cancel run: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var stopped []uuid.UUID
	for rows.Next() {
		var stoppedID uuid.UUID
		if err := rows.Scan(&stoppedID); err != nil {
			return nil, fmt.Errorf("cancel run: %w", err)
		}
		stopped = append(stopped, stoppedID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("cancel run: %w", err)
	}
	return stopped, nil
}

// recordCancel writes the entry a stop leaves on each run's trail.
func recordCancel(ctx context.Context, tx *sqlx.Tx, stopped []uuid.UUID, by string) error {
	entry, err := json.Marshal(cancelEntry{By: by})
	if err != nil {
		return fmt.Errorf("cancel run: %w", err)
	}
	for _, stoppedID := range stopped {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO runs.steps (run_id, seq, name, outcome, output)
			VALUES ($1, COALESCE((SELECT max(seq) FROM runs.steps WHERE run_id = $1), 0) + 1, $2, 'done', $3::json)`,
			stoppedID, stepCancel, entry); err != nil {
			return fmt.Errorf("cancel run: %w", err)
		}
	}
	return nil
}

// CancelRequested reports whether a run has been asked to stop.
func (s *Store) CancelRequested(ctx context.Context, id uuid.UUID) (bool, error) {
	var requested bool
	if err := s.db.GetContext(ctx, &requested, `SELECT cancel_requested FROM runs.runs WHERE id = $1`, id); err != nil {
		return false, fmt.Errorf("read cancel request: %w", err)
	}
	return requested, nil
}

// Summary is a run as a list shows it.
type Summary struct {
	ID         uuid.UUID      `db:"id"`
	WorkflowID uuid.UUID      `db:"workflow_id"`
	Workflow   string         `db:"workflow"`
	Version    int            `db:"workflow_version"`
	State      string         `db:"state"`
	Attempts   int            `db:"attempts"`
	Error      sql.NullString `db:"error"`
	Detail     sql.NullString `db:"detail"`
	CreatedAt  time.Time      `db:"created_at"`
	FinishedAt sql.NullTime   `db:"finished_at"`
	Dry        bool           `db:"dry"`
}

// Detail is a run with its input and result. A run that failed has no result,
// which the row holds as NULL and every reader gets as JSON null, as a step
// with no output does.
type Detail struct {
	Summary
	Input  jsontext.Value `db:"input"`
	Result jsontext.Value `db:"result"`
	// Outputs are the outputs a succeeded run wrote, as JSON null when it
	// wrote none.
	Outputs jsontext.Value `db:"outputs"`
	// Overlay is the document a dry run executes; a live run has none.
	Overlay []byte `db:"overlay"`
}

// Recorded is a step with the time it was recorded.
type Recorded struct {
	Step
	RecordedAt time.Time `db:"recorded_at"`
}

// RunFilter narrows a run list. Its zero value takes every run an organisation
// has, up to the limit.
type RunFilter struct {
	// Workflow, when valid, keeps only that workflow's runs.
	Workflow uuid.NullUUID
	// WorkflowIDsSet, when true, restricts runs to WorkflowIDs (plus runs with
	// no workflow when MatchNoWorkflow is true). Used for sys_query filters on
	// workflow names resolved before SQL pagination.
	WorkflowIDsSet  bool
	WorkflowIDs     []uuid.UUID
	MatchNoWorkflow bool
	// Conditions holds parsed sys_query predicates pushed into SQL before LIMIT.
	Conditions []httpapi.Condition
	// Dry keeps only dry runs when true and only live ones when false. A nil
	// keeps both.
	Dry   *bool
	Since *time.Time
	Until *time.Time
	Limit int
}

var runSQLColumns = httpapi.SQLColumns{
	"id":    "r.id::text",
	"state": "r.state",
	"error": "coalesce(r.error, '')",
}

// Recent returns the runs that match filter, newest first. Every predicate
// applies before the limit, so a limit counts matching rows rather than rows
// discarded after reading.
func (s *Store) Recent(ctx context.Context, orgID string, f RunFilter) ([]Summary, error) {
	if f.WorkflowIDsSet && !f.MatchNoWorkflow && len(f.WorkflowIDs) == 0 {
		return []Summary{}, nil
	}
	clauses := []string{
		"r.org_id = $1",
		"($2::uuid IS NULL OR r.workflow_id = $2)",
		"($3::boolean IS NULL OR r.dry = $3)",
		"($4::timestamptz IS NULL OR r.created_at >= $4)",
		"($5::timestamptz IS NULL OR r.created_at <= $5)",
	}
	args := []any{orgID, f.Workflow, f.Dry, f.Since, f.Until}
	if f.WorkflowIDsSet {
		switch {
		case f.MatchNoWorkflow && len(f.WorkflowIDs) == 0:
			clauses = append(clauses, "r.workflow_id IS NULL")
		case f.MatchNoWorkflow:
			clauses = append(clauses, fmt.Sprintf("(r.workflow_id IS NULL OR r.workflow_id = ANY($%d))", len(args)+1))
			args = append(args, f.WorkflowIDs)
		default:
			clauses = append(clauses, fmt.Sprintf("r.workflow_id = ANY($%d)", len(args)+1))
			args = append(args, f.WorkflowIDs)
		}
	}
	sqlClauses, sqlArgs, err := httpapi.SQLWhere(f.Conditions, runSQLColumns, len(args)+1)
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	clauses = append(clauses, sqlClauses...)
	args = append(args, sqlArgs...)
	args = append(args, f.Limit)
	query := `SELECT r.id, r.workflow_id, '' AS workflow, r.workflow_version, r.state, r.attempts, r.error, r.detail, r.created_at, r.finished_at, r.dry
		FROM runs.runs r
		WHERE ` + strings.Join(clauses, " AND ") + fmt.Sprintf(" ORDER BY r.created_at DESC LIMIT $%d", len(args))
	var out []Summary
	if err := s.db.SelectContext(ctx, &out, query, args...); err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	return out, nil
}

// RunWorkflowIDs returns the workflow_id for each run in ids belonging to orgID.
func (s *Store) RunWorkflowIDs(ctx context.Context, orgID string, ids []uuid.UUID) (map[uuid.UUID]uuid.UUID, error) {
	if len(ids) == 0 {
		return map[uuid.UUID]uuid.UUID{}, nil
	}
	var rows []struct {
		ID         uuid.UUID     `db:"id"`
		WorkflowID uuid.NullUUID `db:"workflow_id"`
	}
	if err := s.db.SelectContext(ctx, &rows, `
		SELECT id, workflow_id FROM runs.runs WHERE org_id = $1 AND id = ANY($2)`, orgID, ids); err != nil {
		return nil, fmt.Errorf("list run workflows: %w", err)
	}
	out := make(map[uuid.UUID]uuid.UUID, len(rows))
	for _, r := range rows {
		if r.WorkflowID.Valid {
			out[r.ID] = r.WorkflowID.UUID
		}
	}
	return out, nil
}

// Detail returns one of an organisation's runs; ok is false when it has none
// with that id.
func (s *Store) Detail(ctx context.Context, orgID string, id uuid.UUID) (Detail, bool, error) {
	var d Detail
	err := s.db.GetContext(ctx, &d, `
		SELECT r.id, r.workflow_id, '' AS workflow, r.workflow_version, r.state, r.attempts, r.error, r.detail, r.created_at, r.finished_at, r.dry, r.input,
		    coalesce(r.result, 'null') AS result, coalesce(r.outputs, 'null') AS outputs, r.overlay
		FROM runs.runs r WHERE r.org_id = $1 AND r.id = $2`, orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return Detail{}, false, nil
	}
	if err != nil {
		return Detail{}, false, fmt.Errorf("read run: %w", err)
	}
	return d, true, nil
}

// RecordedSteps returns a run's steps in order, with when each was recorded.
func (s *Store) RecordedSteps(ctx context.Context, id uuid.UUID) ([]Recorded, error) {
	var out []Recorded
	if err := s.db.SelectContext(ctx, &out, `
		SELECT run_id, seq, name, outcome, coalesce(output, 'null') AS output, error, recorded_at FROM runs.steps
		WHERE run_id = $1 ORDER BY seq`, id); err != nil {
		return nil, fmt.Errorf("load steps: %w", err)
	}
	return out, nil
}

// whyNotWritten tells a lost lease from a step that already exists.
func (s *Store) whyNotWritten(ctx context.Context, id, token uuid.UUID) error {
	var holds bool
	if err := s.db.GetContext(ctx, &holds, `
		SELECT COALESCE(lease_token = $2, false) FROM runs.runs WHERE id = $1`, id, token); err != nil {
		return fmt.Errorf("check lease: %w", err)
	}
	if !holds {
		return ErrLeaseLost
	}
	return ErrStepExists
}

func affected(res sql.Result) int64 {
	n, err := res.RowsAffected()
	if err != nil {
		return 0
	}
	return n
}

// repositoryHeld reports whether err is the index refusing a second running run
// on one repository.
func repositoryHeld(err error) bool {
	var pgerr *pgconn.PgError
	return errors.As(err, &pgerr) && pgerr.Code == uniqueViolation &&
		pgerr.ConstraintName == "runs_one_holder_per_repository"
}

// nullID stores uuid.Nil as NULL.
func nullID(id uuid.UUID) uuid.NullUUID {
	return uuid.NullUUID{UUID: id, Valid: id != uuid.Nil}
}

func nullJSON(v jsontext.Value) any {
	if len(v) == 0 {
		return nil
	}
	return []byte(v)
}

// Counts returns how many of an organisation's runs are in each state.
func (s *Store) Counts(ctx context.Context, orgID string) (map[string]int, error) {
	var rows []struct {
		State string `db:"state"`
		N     int    `db:"n"`
	}
	if err := s.db.SelectContext(ctx, &rows, `
		SELECT state, count(*) AS n FROM runs.runs
		WHERE org_id = $1 AND NOT dry AND state IN ('queued', 'running', 'waiting', 'waiting_approval', 'parked')
		GROUP BY state`, orgID); err != nil {
		return nil, fmt.Errorf("count runs: %w", err)
	}
	out := make(map[string]int, len(rows))
	for _, r := range rows {
		out[r.State] = r.N
	}
	return out, nil
}

// LastFailed returns an organisation's most recently failed run; ok is false
// when none has failed.
func (s *Store) LastFailed(ctx context.Context, orgID string) (Summary, bool, error) {
	var out Summary
	err := s.db.GetContext(ctx, &out, `
		SELECT r.id, r.workflow_id, '' AS workflow, r.workflow_version, r.state, r.attempts, r.error, r.detail, r.created_at, r.finished_at, r.dry FROM runs.runs r
		WHERE r.org_id = $1 AND NOT r.dry AND r.state = 'failed'
		ORDER BY coalesce(r.finished_at, r.created_at) DESC LIMIT 1`, orgID)
	if errors.Is(err, sql.ErrNoRows) {
		return Summary{}, false, nil
	}
	if err != nil {
		return Summary{}, false, fmt.Errorf("read last failed run: %w", err)
	}
	return out, true, nil
}
