// Package runners serves remote runners: processes on other hosts that connect
// outbound only, lease the judged connector actions of installations marked for
// their label, run them with credentials held on their own side, and report
// results and logs back. Judgement stays in this process; a runner executes
// only what it is handed and refuses an action whose digest differs from the
// judged one.
//
// Jobs live in Postgres. A runner leases a job for a limited time, every write
// is fenced by the lease token, and a lease that expires makes the job
// claimable again, so a crash of either side loses no accepted work.
package runners

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/runners/internal/store"
)

var (
	// ErrUnauthenticated means a runner credential is missing, unknown or revoked.
	ErrUnauthenticated = errors.New("runner credential not accepted")
	// ErrNotLeased means the job is not leased to this runner under this token,
	// so it may neither report on it nor renew it.
	ErrNotLeased = errors.New("job is not leased to this runner")
	// ErrBadToken means a registration token is unknown, expired or already used.
	ErrBadToken = errors.New("registration token not accepted")
	// ErrAltered means a job already queued under the same idempotency key is a
	// different action.
	ErrAltered = errors.New("a different action is already queued under this idempotency key")
)

// Options tune the module. Zero values take the defaults.
type Options struct {
	// LeaseTTL is how long a runner holds a job without renewing it.
	LeaseTTL time.Duration
	// QueueTTL is how long a job may wait for a runner before it fails.
	QueueTTL time.Duration
	// MaxAttempts bounds how often a job is leased. A job whose lease expires
	// on its last attempt fails with an unknown outcome, because the runner may
	// have run it.
	MaxAttempts int
	// Poll is how often waiting calls look at the database when nothing in this
	// process woke them: a lease that expired, or a job another instance wrote.
	Poll time.Duration
}

func (o Options) withDefaults() Options {
	if o.LeaseTTL <= 0 {
		o.LeaseTTL = 60 * time.Second
	}
	if o.QueueTTL <= 0 {
		o.QueueTTL = 10 * time.Minute
	}
	if o.MaxAttempts <= 0 {
		o.MaxAttempts = 3
	}
	if o.Poll <= 0 {
		o.Poll = 30 * time.Second
	}
	return o
}

// runnerStore is what the module needs to register and identify runners.
type runnerStore interface {
	CreateToken(ctx context.Context, id uuid.UUID, orgID, hash string, labels store.Labels, by string, expires time.Time) error
	Register(ctx context.Context, tokenHash string, r store.Runner, credentialHash string) (store.Runner, bool, error)
	ByCredential(ctx context.Context, hash string) (store.Runner, bool, error)
	List(ctx context.Context, orgID string) ([]store.Runner, error)
	Revoke(ctx context.Context, orgID string, id uuid.UUID) (bool, error)
}

// jobStore is what the module needs to queue, lease and finish jobs.
type jobStore interface {
	Enqueue(ctx context.Context, j store.Job) (store.Job, error)
	Job(ctx context.Context, orgID string, id uuid.UUID) (store.Job, error)
	Claim(ctx context.Context, r store.Runner, token uuid.UUID, ttl time.Duration, maxAttempts int) (store.Job, bool, error)
	Renew(ctx context.Context, id, runnerID, token uuid.UUID, ttl time.Duration) (bool, error)
	AppendLogs(ctx context.Context, id, runnerID, token uuid.UUID, lines []string) (bool, error)
	Logs(ctx context.Context, id uuid.UUID) ([]string, error)
	Finish(ctx context.Context, id, runnerID, token uuid.UUID, res store.Result) (bool, error)
	GiveUp(ctx context.Context, id uuid.UUID, queueTTL time.Duration, maxAttempts int, queuedRes, leasedRes store.Result) (bool, error)
}

// Module registers runners and carries judged actions to them.
type Module struct {
	runners runnerStore
	jobs    jobStore
	log     *slog.Logger
	orgID   string
	opts    Options
	now     func() time.Time
	changed broadcast
}

// broadcast wakes every waiter once. A waiter takes the channel before it reads
// the database, so a change committed after that read still wakes it.
type broadcast struct {
	mu sync.Mutex
	ch chan struct{}
}

func (b *broadcast) wait() <-chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch == nil {
		b.ch = make(chan struct{})
	}
	return b.ch
}

func (b *broadcast) fire() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.ch != nil {
		close(b.ch)
		b.ch = nil
	}
}

var _ connectors.Remote = (*Module)(nil)

// New returns the runners module for orgID.
func New(db *sqlx.DB, log *slog.Logger, orgID string, opts Options) *Module {
	st := store.New(db)
	return &Module{runners: st, jobs: st, log: log, orgID: orgID, opts: opts.withDefaults(), now: time.Now}
}

// Runner is a registered runner as the API shows it.
type Runner struct {
	ID           uuid.UUID  `json:"id"`
	Name         string     `json:"name"`
	Labels       []string   `json:"labels"`
	RegisteredAt time.Time  `json:"registered_at"`
	LastSeenAt   *time.Time `json:"last_seen_at,omitzero"`
	Revoked      bool       `json:"revoked"`
}

func runnerOf(r store.Runner) Runner {
	out := Runner{ID: r.ID, Name: r.Name, Labels: slices.Clone([]string(r.Labels)), RegisteredAt: r.RegisteredAt, Revoked: r.RevokedAt.Valid}
	if out.Labels == nil {
		out.Labels = []string{}
	}
	if r.LastSeenAt.Valid {
		t := r.LastSeenAt.Time
		out.LastSeenAt = &t
	}
	return out
}

// Secret prefixes tell an operator which secret they are looking at.
const (
	tokenPrefix      = "arreg_"
	credentialPrefix = "arrun_"
)

// newSecret returns a random secret and its hash. Only the hash is stored.
func newSecret(prefix string) (secret, hash string, err error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", "", fmt.Errorf("generate secret: %w", err)
	}
	secret = prefix + base64.RawURLEncoding.EncodeToString(b[:])
	return secret, hashOf(secret), nil
}

func hashOf(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}

// NewToken stores a registration token for runners carrying labels and returns
// it. It is shown once: only its hash is kept.
func (m *Module) NewToken(ctx context.Context, labels []string, ttl time.Duration, by string) (token string, expires time.Time, err error) {
	if len(labels) == 0 {
		return "", time.Time{}, errors.New("a runner needs at least one label")
	}
	for _, l := range labels {
		if !connectors.ValidRunnerLabel(l) {
			return "", time.Time{}, fmt.Errorf("runner label %q must be lowercase letters, digits, dots, hyphens and underscores", l)
		}
	}
	token, hash, err := newSecret(tokenPrefix)
	if err != nil {
		return "", time.Time{}, err
	}
	expires = m.now().Add(ttl)
	if err := m.runners.CreateToken(ctx, uuid.New(), m.orgID, hash, store.Labels(labels), by, expires); err != nil {
		return "", time.Time{}, err
	}
	return token, expires, nil
}

// Enrol exchanges a registration token for a runner and its credential. The
// token works once.
func (m *Module) Enrol(ctx context.Context, token, name string) (Runner, string, error) {
	credential, hash, err := newSecret(credentialPrefix)
	if err != nil {
		return Runner{}, "", err
	}
	r, ok, err := m.runners.Register(ctx, hashOf(token), store.Runner{ID: uuid.New(), Name: name}, hash)
	if err != nil {
		return Runner{}, "", err
	}
	if !ok {
		return Runner{}, "", ErrBadToken
	}
	return runnerOf(r), credential, nil
}

// Authenticate resolves a runner credential. A revoked runner is refused.
func (m *Module) Authenticate(ctx context.Context, credential string) (store.Runner, error) {
	if !strings.HasPrefix(credential, credentialPrefix) {
		return store.Runner{}, ErrUnauthenticated
	}
	r, ok, err := m.runners.ByCredential(ctx, hashOf(credential))
	if err != nil {
		return store.Runner{}, err
	}
	if !ok || r.RevokedAt.Valid {
		return store.Runner{}, ErrUnauthenticated
	}
	return r, nil
}

// Runners lists the registered runners.
func (m *Module) Runners(ctx context.Context) ([]Runner, error) {
	rows, err := m.runners.List(ctx, m.orgID)
	if err != nil {
		return nil, err
	}
	out := make([]Runner, 0, len(rows))
	for _, r := range rows {
		out = append(out, runnerOf(r))
	}
	return out, nil
}

// Revoke stops a runner from leasing or reporting.
func (m *Module) Revoke(ctx context.Context, id uuid.UUID) (bool, error) {
	return m.runners.Revoke(ctx, m.orgID, id)
}

// Lease is a job leased to a runner.
type Lease struct {
	JobID uuid.UUID `json:"job_id"`
	// Token fences every later write for the job.
	Token uuid.UUID             `json:"token"`
	Call  connectors.RemoteCall `json:"call"`
}

// LeaseJob waits up to wait for a job a runner with r's labels may take and
// leases it. It returns nil when none arrived.
func (m *Module) LeaseJob(ctx context.Context, r store.Runner, wait time.Duration) (*Lease, error) {
	deadline := m.now().Add(wait)
	for {
		woke := m.changed.wait()
		token := uuid.New()
		j, ok, err := m.jobs.Claim(ctx, r, token, m.opts.LeaseTTL, m.opts.MaxAttempts)
		if err != nil {
			return nil, err
		}
		if ok {
			return leaseOf(j, token)
		}
		left := deadline.Sub(m.now())
		if left <= 0 {
			return nil, nil //nolint:nilnil // no job within the wait is the normal answer of a long poll
		}
		select {
		case <-ctx.Done():
			return nil, nil //nolint:nilnil // the runner hung up
		case <-woke:
		case <-time.After(min(m.opts.Poll, left)):
		}
	}
}

func leaseOf(j store.Job, token uuid.UUID) (*Lease, error) {
	call := connectors.RemoteCall{
		Installation: j.InstallationID, Label: j.Label, Action: j.Action, Input: j.Input,
		IdempotencyKey: j.IdempotencyKey, Digest: j.Digest,
	}
	if err := json.Unmarshal(j.Package, &call.Package); err != nil {
		return nil, fmt.Errorf("job %s: decode package: %w", j.ID, err)
	}
	return &Lease{JobID: j.ID, Token: token, Call: call}, nil
}

// held checks that j is leased to runner under token. Reports and renewals
// from anyone else are refused.
func held(j store.Job, runner, token uuid.UUID) error {
	if j.State != store.StateLeased || !j.RunnerID.Valid || j.RunnerID.UUID != runner ||
		!j.LeaseToken.Valid || subtle.ConstantTimeCompare(j.LeaseToken.UUID[:], token[:]) != 1 {
		return ErrNotLeased
	}
	return nil
}

// Heartbeat appends log lines to a job and extends its lease. With no lines it
// only extends the lease.
func (m *Module) Heartbeat(ctx context.Context, r store.Runner, id, token uuid.UUID, lines []string) error {
	j, err := m.jobs.Job(ctx, m.orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotLeased
	}
	if err != nil {
		return err
	}
	if err := held(j, r.ID, token); err != nil {
		return err
	}
	ok, err := m.jobs.AppendLogs(ctx, id, r.ID, token, lines)
	if err == nil && ok {
		ok, err = m.jobs.Renew(ctx, id, r.ID, token, m.opts.LeaseTTL)
	}
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotLeased
	}
	return nil
}

// Submit records the result of a job leased to r.
func (m *Module) Submit(ctx context.Context, r store.Runner, id, token uuid.UUID, res connectors.RemoteResult) error {
	j, err := m.jobs.Job(ctx, m.orgID, id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotLeased
	}
	if err != nil {
		return err
	}
	if err := held(j, r.ID, token); err != nil {
		return err
	}
	ok, err := m.jobs.Finish(ctx, id, r.ID, token, store.Result{Output: res.Output, Failure: string(res.Failure), Error: res.Error})
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotLeased
	}
	m.changed.fire()
	return nil
}

// Run queues a judged action for a runner and waits for its result. A call
// made again with the same idempotency key, as a resumed run does after a
// restart, finds the job already queued or finished instead of queueing
// another. It returns when the runner reports, when no runner takes the job
// within the queue time, or when ctx ends; the job stays queued in that last
// case, so a restart resumes it.
func (m *Module) Run(ctx context.Context, call connectors.RemoteCall) (connectors.RemoteResult, error) {
	pkg, err := json.Marshal(call.Package)
	if err != nil {
		return connectors.RemoteResult{}, fmt.Errorf("encode package: %w", err)
	}
	woke := m.changed.wait()
	j, err := m.jobs.Enqueue(ctx, store.Job{
		ID: uuid.New(), OrgID: m.orgID, InstallationID: call.Installation, Label: call.Label, Action: call.Action,
		Input: call.Input, IdempotencyKey: call.IdempotencyKey, Digest: call.Digest, Package: jsontext.Value(pkg),
	})
	if err != nil {
		return connectors.RemoteResult{}, err
	}
	if j.Digest != call.Digest {
		return connectors.RemoteResult{}, ErrAltered
	}
	m.changed.fire()
	return m.await(ctx, j, woke)
}

// await waits for job j to finish, giving it up once no runner takes it in time
// or its runner stops answering.
func (m *Module) await(ctx context.Context, j store.Job, woke <-chan struct{}) (connectors.RemoteResult, error) {
	for {
		if j.State == store.StateFinished {
			return connectors.RemoteResult{Output: j.Output, Failure: connectors.Failure(j.Failure), Error: j.Error}, nil
		}
		if _, err := m.jobs.GiveUp(ctx, j.ID, m.opts.QueueTTL, m.opts.MaxAttempts,
			store.Result{Failure: string(connectors.FailureOther), Error: "no runner with the label took the action in time"},
			store.Result{Failure: string(connectors.FailureOutcomeUnknown), Error: "the runner stopped answering after it took the action"}); err != nil {
			return connectors.RemoteResult{}, err
		}
		select {
		case <-ctx.Done():
			return connectors.RemoteResult{}, ctx.Err()
		case <-woke:
		case <-time.After(m.opts.Poll):
		}
		woke = m.changed.wait()
		var err error
		if j, err = m.jobs.Job(ctx, m.orgID, j.ID); err != nil {
			return connectors.RemoteResult{}, err
		}
	}
}

// JobView is a job and what its runner logged.
type JobView struct {
	ID       uuid.UUID `json:"id"`
	Label    string    `json:"label"`
	Action   string    `json:"action"`
	State    string    `json:"state" enum:"queued,leased,finished"`
	Attempts int       `json:"attempts"`
	Failure  string    `json:"failure,omitzero"`
	Error    string    `json:"error,omitzero"`
	Logs     []string  `json:"logs"`
}

// JobView returns a job with its logs.
func (m *Module) JobView(ctx context.Context, id uuid.UUID) (JobView, error) {
	j, err := m.jobs.Job(ctx, m.orgID, id)
	if err != nil {
		return JobView{}, err
	}
	logs, err := m.jobs.Logs(ctx, id)
	if err != nil {
		return JobView{}, err
	}
	if logs == nil {
		logs = []string{}
	}
	return JobView{ID: j.ID, Label: j.Label, Action: j.Action, State: j.State, Attempts: j.Attempts, Failure: j.Failure, Error: j.Error, Logs: logs}, nil
}
