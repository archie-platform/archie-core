package runners

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/runners/internal/store"
)

// fakeJobs holds jobs and runners in memory. It only implements what the
// checks under test reach; the embedded interface panics on anything else.
type fakeJobs struct {
	jobStore
	runnerStore
	jobs    map[uuid.UUID]store.Job
	runners map[string]store.Runner
	written []uuid.UUID
}

func (f *fakeJobs) Job(_ context.Context, _ string, id uuid.UUID) (store.Job, error) {
	j, ok := f.jobs[id]
	if !ok {
		return store.Job{}, sql.ErrNoRows
	}
	return j, nil
}

func (f *fakeJobs) ByCredential(_ context.Context, hash string) (store.Runner, bool, error) {
	r, ok := f.runners[hash]
	return r, ok, nil
}

func (f *fakeJobs) Finish(_ context.Context, id, _, _ uuid.UUID, _ store.Result) (bool, error) {
	f.written = append(f.written, id)
	return true, nil
}

func (f *fakeJobs) AppendLogs(_ context.Context, id, _, _ uuid.UUID, _ []string) (bool, error) {
	f.written = append(f.written, id)
	return true, nil
}

func (f *fakeJobs) Renew(context.Context, uuid.UUID, uuid.UUID, uuid.UUID, time.Duration) (bool, error) {
	return true, nil
}

// TestRunnerCanOnlyReportOnItsOwnLease guards the runner boundary: a runner
// may report on, or extend, only a job that is leased to it under the token it
// was given, and a revoked or unknown credential is not a runner. A runner that
// reached another runner's job could forge its result.
func TestRunnerCanOnlyReportOnItsOwnLease(t *testing.T) {
	owner, other := uuid.New(), uuid.New()
	token := uuid.New()
	leased := store.Job{
		ID: uuid.New(), State: store.StateLeased,
		RunnerID: uuid.NullUUID{UUID: owner, Valid: true}, LeaseToken: uuid.NullUUID{UUID: token, Valid: true},
	}
	queued := store.Job{ID: uuid.New(), State: store.StateQueued}
	finished := store.Job{
		ID: uuid.New(), State: store.StateFinished, RunnerID: uuid.NullUUID{UUID: owner, Valid: true},
	}
	revoked := store.Runner{ID: uuid.New(), RevokedAt: sql.NullTime{Time: time.Now(), Valid: true}}
	live := store.Runner{ID: owner}

	for _, tt := range []struct {
		name   string
		runner uuid.UUID
		job    store.Job
		token  uuid.UUID
		want   error
	}{
		{"holder with its token", owner, leased, token, nil},
		{"another runner", other, leased, token, ErrNotLeased},
		{"holder with another token", owner, leased, uuid.New(), ErrNotLeased},
		{"a job nobody leased", owner, queued, token, ErrNotLeased},
		{"a finished job", owner, finished, token, ErrNotLeased},
		{"an unknown job", owner, store.Job{ID: uuid.New()}, token, ErrNotLeased},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for name, report := range map[string]func(*Module, store.Runner) error{
				"result": func(m *Module, r store.Runner) error {
					return m.Submit(t.Context(), r, tt.job.ID, tt.token, connectors.RemoteResult{Output: "forged"})
				},
				"heartbeat": func(m *Module, r store.Runner) error {
					return m.Heartbeat(t.Context(), r, tt.job.ID, tt.token, []string{"line"})
				},
			} {
				fake := &fakeJobs{jobs: map[uuid.UUID]store.Job{leased.ID: leased, queued.ID: queued, finished.ID: finished}}
				m := &Module{jobs: fake, opts: Options{}.withDefaults(), now: time.Now}
				err := report(m, store.Runner{ID: tt.runner})
				if !errors.Is(err, tt.want) {
					t.Errorf("%s: err = %v, want %v", name, err, tt.want)
				}
				if tt.want != nil && len(fake.written) > 0 {
					t.Errorf("%s: wrote to the job despite refusing", name)
				}
			}
		})
	}

	fake := &fakeJobs{runners: map[string]store.Runner{hashOf(credentialPrefix + "revoked"): revoked, hashOf(credentialPrefix + "live"): live}}
	m := &Module{runners: fake}
	for _, tt := range []struct {
		credential string
		ok         bool
	}{
		{credentialPrefix + "live", true},
		{credentialPrefix + "revoked", false},
		{credentialPrefix + "unknown", false},
		{"live", false},
		{"", false},
	} {
		_, err := m.Authenticate(t.Context(), tt.credential)
		if (err == nil) != tt.ok {
			t.Errorf("Authenticate(%q) = %v, want ok=%v", tt.credential, err, tt.ok)
		}
	}
}
