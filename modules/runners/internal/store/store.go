// Package store holds the runners module's SQL: registration tokens, runners,
// and the leased jobs they carry out.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
)

// Job states.
const (
	StateQueued   = "queued"
	StateLeased   = "leased"
	StateFinished = "finished"
)

// Labels is a set of runner labels, kept as a JSON array.
type Labels []string //nolint:recvcheck // database/sql's Valuer and Scanner idiom

// Value encodes the labels as a JSON array.
func (l Labels) Value() (driver.Value, error) {
	if l == nil {
		return []byte("[]"), nil
	}
	return json.Marshal([]string(l))
}

// Scan decodes a JSON array.
func (l *Labels) Scan(src any) error {
	var raw []byte
	switch v := src.(type) {
	case []byte:
		raw = v
	case string:
		raw = []byte(v)
	default:
		return errors.New("labels: unsupported column type")
	}
	return json.Unmarshal(raw, (*[]string)(l))
}

// Runner is a registered runner.
type Runner struct {
	ID           uuid.UUID    `db:"id"`
	OrgID        string       `db:"org_id"`
	Name         string       `db:"name"`
	Labels       Labels       `db:"labels"`
	RegisteredAt time.Time    `db:"registered_at"`
	LastSeenAt   sql.NullTime `db:"last_seen_at"`
	RevokedAt    sql.NullTime `db:"revoked_at"`
}

// Token is a registration token that has not been used.
type Token struct {
	ID        uuid.UUID `db:"id"`
	Labels    Labels    `db:"labels"`
	ExpiresAt time.Time `db:"expires_at"`
}

// Job is one judged action for a runner.
type Job struct {
	ID             uuid.UUID      `db:"id"`
	OrgID          string         `db:"org_id"`
	InstallationID uuid.UUID      `db:"installation_id"`
	Label          string         `db:"label"`
	Action         string         `db:"action"`
	Input          jsontext.Value `db:"input"`
	IdempotencyKey string         `db:"idempotency_key"`
	Digest         string         `db:"digest"`
	Package        jsontext.Value `db:"package"`
	State          string         `db:"state"`
	RunnerID       uuid.NullUUID  `db:"runner_id"`
	LeaseToken     uuid.NullUUID  `db:"lease_token"`
	LeaseExpiresAt sql.NullTime   `db:"lease_expires_at"`
	Attempts       int            `db:"attempts"`
	Output         string         `db:"output"`
	Failure        string         `db:"failure"`
	Error          string         `db:"error"`
	CreatedAt      time.Time      `db:"created_at"`
	FinishedAt     sql.NullTime   `db:"finished_at"`
}

// Result is how a runner finished a job. Failure is empty on success.
type Result struct {
	Output  string
	Failure string
	Error   string
}

// Store is the runners module's Postgres store.
type Store struct{ db *sqlx.DB }

// New returns a store on db.
func New(db *sqlx.DB) *Store { return &Store{db: db} }

const jobColumns = `id, org_id, installation_id, label, action, input, idempotency_key, digest, package, state,
	runner_id, lease_token, lease_expires_at, attempts, output, failure, error, created_at, finished_at`

// CreateToken stores a registration token by its hash.
func (s *Store) CreateToken(ctx context.Context, id uuid.UUID, orgID, hash string, labels Labels, by string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO runners.registration_tokens (id, org_id, token_hash, labels, created_by, expires_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, orgID, hash, labels, by, expires)
	if err != nil {
		return fmt.Errorf("create registration token: %w", err)
	}
	return nil
}

// Register spends the registration token with the given hash and stores the
// runner it creates, in one statement so a token registers one runner.
func (s *Store) Register(ctx context.Context, tokenHash string, r Runner, credentialHash string) (Runner, bool, error) {
	var out Runner
	err := s.db.GetContext(ctx, &out, `
		WITH spent AS (
			UPDATE runners.registration_tokens SET used_at = now(), runner_id = $2
			WHERE token_hash = $1 AND used_at IS NULL AND expires_at > now()
			RETURNING org_id, labels)
		INSERT INTO runners.runners (id, org_id, name, labels, credential_hash)
		SELECT $2, org_id, $3, labels, $4 FROM spent
		RETURNING id, org_id, name, labels, registered_at, last_seen_at, revoked_at`,
		tokenHash, r.ID, r.Name, credentialHash)
	if errors.Is(err, sql.ErrNoRows) {
		return Runner{}, false, nil
	}
	if err != nil {
		return Runner{}, false, fmt.Errorf("register runner: %w", err)
	}
	return out, true, nil
}

// ByCredential returns the runner whose credential has the given hash and
// notes that it was seen.
func (s *Store) ByCredential(ctx context.Context, hash string) (Runner, bool, error) {
	var r Runner
	err := s.db.GetContext(ctx, &r, `
		UPDATE runners.runners SET last_seen_at = now() WHERE credential_hash = $1
		RETURNING id, org_id, name, labels, registered_at, last_seen_at, revoked_at`, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return Runner{}, false, nil
	}
	if err != nil {
		return Runner{}, false, fmt.Errorf("find runner: %w", err)
	}
	return r, true, nil
}

// List returns an organisation's runners, oldest first.
func (s *Store) List(ctx context.Context, orgID string) ([]Runner, error) {
	var out []Runner
	if err := s.db.SelectContext(ctx, &out, `
		SELECT id, org_id, name, labels, registered_at, last_seen_at, revoked_at
		FROM runners.runners WHERE org_id = $1 ORDER BY registered_at, id`, orgID); err != nil {
		return nil, fmt.Errorf("list runners: %w", err)
	}
	return out, nil
}

// Revoke stops a runner from leasing or reporting, and reports whether it
// existed.
func (s *Store) Revoke(ctx context.Context, orgID string, id uuid.UUID) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE runners.runners SET revoked_at = COALESCE(revoked_at, now()) WHERE org_id = $1 AND id = $2`, orgID, id)
	if err != nil {
		return false, fmt.Errorf("revoke runner: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Enqueue stores a job, or returns the one already stored for the same
// installation and idempotency key.
func (s *Store) Enqueue(ctx context.Context, j Job) (Job, error) {
	var out Job
	if j.IdempotencyKey == "" {
		err := s.db.GetContext(ctx, &out, `
			INSERT INTO runners.jobs (id, org_id, installation_id, label, action, input, idempotency_key, digest, package)
			VALUES ($1, $2, $3, $4, $5, $6, '', $7, $8) RETURNING `+jobColumns,
			j.ID, j.OrgID, j.InstallationID, j.Label, j.Action, []byte(j.Input), j.Digest, []byte(j.Package))
		if err != nil {
			return Job{}, fmt.Errorf("enqueue job: %w", err)
		}
		return out, nil
	}
	err := s.db.GetContext(ctx, &out, `
		INSERT INTO runners.jobs (id, org_id, installation_id, label, action, input, idempotency_key, digest, package)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		ON CONFLICT (org_id, installation_id, idempotency_key) WHERE (idempotency_key <> '')
		DO UPDATE SET idempotency_key = EXCLUDED.idempotency_key
		RETURNING `+jobColumns,
		j.ID, j.OrgID, j.InstallationID, j.Label, j.Action, []byte(j.Input), j.IdempotencyKey, j.Digest, []byte(j.Package))
	if err != nil {
		return Job{}, fmt.Errorf("enqueue job: %w", err)
	}
	return out, nil
}

// Job returns one job.
func (s *Store) Job(ctx context.Context, orgID string, id uuid.UUID) (Job, error) {
	var j Job
	if err := s.db.GetContext(ctx, &j, `SELECT `+jobColumns+` FROM runners.jobs WHERE org_id = $1 AND id = $2`, orgID, id); err != nil {
		return Job{}, fmt.Errorf("read job: %w", err)
	}
	return j, nil
}

// Claim leases the oldest job a runner with these labels may take: one that is
// queued, or whose lease expired while it had attempts left. SKIP LOCKED only
// keeps claimers from waiting on each other; correctness rests on the lease
// token every later write is fenced by.
func (s *Store) Claim(ctx context.Context, r Runner, token uuid.UUID, ttl time.Duration, maxAttempts int) (Job, bool, error) {
	var j Job
	err := s.db.GetContext(ctx, &j, `
		UPDATE runners.jobs SET state = 'leased', runner_id = $1, lease_token = $2,
		    lease_expires_at = now() + make_interval(secs => $3), attempts = attempts + 1
		WHERE id = (
			SELECT id FROM runners.jobs
			WHERE org_id = $4 AND attempts < $5
			  AND label IN (SELECT jsonb_array_elements_text($6::jsonb))
			  AND (state = 'queued' OR (state = 'leased' AND lease_expires_at < now()))
			ORDER BY created_at
			FOR UPDATE SKIP LOCKED
			LIMIT 1)
		RETURNING `+jobColumns, r.ID, token, ttl.Seconds(), r.OrgID, maxAttempts, labelsJSON(r.Labels))
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, false, nil
	}
	if err != nil {
		return Job{}, false, fmt.Errorf("claim job: %w", err)
	}
	return j, true, nil
}

func labelsJSON(l Labels) []byte {
	raw, err := json.Marshal([]string(l))
	if err != nil {
		return []byte("[]")
	}
	return raw
}

// Renew extends a lease while the runner still holds it.
func (s *Store) Renew(ctx context.Context, id, runnerID, token uuid.UUID, ttl time.Duration) (bool, error) {
	res, err := s.db.ExecContext(ctx, `
		UPDATE runners.jobs SET lease_expires_at = now() + make_interval(secs => $4)
		WHERE id = $1 AND state = 'leased' AND runner_id = $2 AND lease_token = $3`, id, runnerID, token, ttl.Seconds())
	if err != nil {
		return false, fmt.Errorf("renew lease: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// AppendLogs adds log lines while the runner still holds the lease.
func (s *Store) AppendLogs(ctx context.Context, id, runnerID, token uuid.UUID, lines []string) (bool, error) {
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("append logs: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var held bool
	if err := tx.GetContext(ctx, &held, `
		SELECT EXISTS (SELECT 1 FROM runners.jobs WHERE id = $1 AND state = 'leased' AND runner_id = $2 AND lease_token = $3
		               FOR UPDATE)`, id, runnerID, token); err != nil {
		return false, fmt.Errorf("append logs: %w", err)
	}
	if !held {
		return false, nil
	}
	for _, line := range lines {
		if _, err := tx.ExecContext(ctx, `INSERT INTO runners.job_logs (job_id, line) VALUES ($1, $2)`, id, line); err != nil {
			return false, fmt.Errorf("append logs: %w", err)
		}
	}
	return true, tx.Commit()
}

// Logs returns a job's log lines in order.
func (s *Store) Logs(ctx context.Context, id uuid.UUID) ([]string, error) {
	var out []string
	if err := s.db.SelectContext(ctx, &out, `SELECT line FROM runners.job_logs WHERE job_id = $1 ORDER BY seq`, id); err != nil {
		return nil, fmt.Errorf("read logs: %w", err)
	}
	return out, nil
}

// Finish records a job's result while the runner still holds the lease.
func (s *Store) Finish(ctx context.Context, id, runnerID, token uuid.UUID, res Result) (bool, error) {
	r, err := s.db.ExecContext(ctx, `
		UPDATE runners.jobs SET state = 'finished', finished_at = now(), lease_token = NULL, lease_expires_at = NULL,
		    output = $4, failure = $5, error = $6
		WHERE id = $1 AND state = 'leased' AND runner_id = $2 AND lease_token = $3`,
		id, runnerID, token, res.Output, res.Failure, res.Error)
	if err != nil {
		return false, fmt.Errorf("finish job: %w", err)
	}
	n, err := r.RowsAffected()
	return n == 1, err
}

// GiveUp finishes a job nobody can carry out: one that waited queued longer
// than queueTTL, or whose lease expired with no attempts left. It leaves any
// other job alone.
func (s *Store) GiveUp(ctx context.Context, id uuid.UUID, queueTTL time.Duration, maxAttempts int, queuedRes, leasedRes Result) (bool, error) {
	r, err := s.db.ExecContext(ctx, `
		UPDATE runners.jobs SET state = 'finished', finished_at = now(), lease_token = NULL, lease_expires_at = NULL,
		    output = '',
		    failure = CASE WHEN state = 'queued' THEN $4 ELSE $6 END,
		    error = CASE WHEN state = 'queued' THEN $5 ELSE $7 END
		WHERE id = $1 AND (
		    (state = 'queued' AND created_at < now() - make_interval(secs => $2))
		 OR (state = 'leased' AND lease_expires_at < now() AND attempts >= $3))`,
		id, queueTTL.Seconds(), maxAttempts, queuedRes.Failure, queuedRes.Error, leasedRes.Failure, leasedRes.Error)
	if err != nil {
		return false, fmt.Errorf("give up job: %w", err)
	}
	n, err := r.RowsAffected()
	return n == 1, err
}
