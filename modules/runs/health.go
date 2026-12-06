package runs

import (
	"context"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// RunnerHealth is the state of the workers that execute runs.
type RunnerHealth struct {
	// Workers is the current limit on how many runs execute at once.
	Workers int `json:"workers"`
	// Error is the last failure to claim work, until a claim succeeds again.
	Error   string     `json:"error,omitzero"`
	ErrorAt *time.Time `json:"error_at,omitzero"`
}

// RunCounts is how many runs are in each state that still needs work or a
// person.
type RunCounts struct {
	Queued  int `json:"queued"`
	Running int `json:"running"`
	// Waiting runs wait for a timer or a signal.
	Waiting int `json:"waiting"`
	// WaitingApproval runs ended waiting for an approval.
	WaitingApproval int `json:"waiting_approval"`
	// Parked runs stopped for a person, who retries them from a step.
	Parked int `json:"parked"`
}

type claimFailure struct {
	err string
	at  time.Time
}

// queueRuns is the runs queue's name in the queue metrics.
const queueRuns = "runs"

// reportClaim records a claim attempt, and the claim and its wait when the
// attempt returned a run.
func (e *Engine) reportClaim(run store.Run, claimed bool) {
	q := e.opts.Metrics
	if q == nil {
		return
	}
	q.ClaimAttempt(queueRuns)
	if claimed {
		q.Claimed(queueRuns, time.Since(run.ClaimableAt))
	}
}

// noteClaim records the outcome of a worker's attempt to claim a run.
func (e *Engine) noteClaim(err error) {
	if err == nil {
		e.claimFailure.Store(nil)
		return
	}
	e.claimFailure.Store(&claimFailure{err: err.Error(), at: time.Now()})
}

// Runner reports the current limit on concurrent runs and the last failure to
// claim work.
func (e *Engine) Runner() RunnerHealth {
	h := RunnerHealth{Workers: e.gate.current()}
	if f := e.claimFailure.Load(); f != nil {
		h.Error, h.ErrorAt = f.err, &f.at
	}
	return h
}

// Counts returns how many of orgID's runs are in each state that still needs
// work or a person.
func (e *Engine) Counts(ctx context.Context, orgID string) (RunCounts, error) {
	n, err := e.db.Counts(ctx, orgID)
	if err != nil {
		return RunCounts{}, err
	}
	return RunCounts{
		Queued: n[store.StateQueued], Running: n[store.StateRunning], Waiting: n[store.StateWaiting],
		WaitingApproval: n[store.StateWaitingApproval], Parked: n[store.StateParked],
	}, nil
}

// LastFailed returns orgID's most recently failed run, or nil when none has
// failed.
func (e *Engine) LastFailed(ctx context.Context, orgID string) (*RunView, error) {
	s, ok, err := e.db.LastFailed(ctx, orgID)
	if err != nil || !ok {
		return nil, err
	}
	if s.Workflow == "" && s.WorkflowID != uuid.Nil {
		if name, nerr := e.WorkflowName(ctx, orgID, s.WorkflowID); nerr == nil {
			s.Workflow = name
		}
	}
	v := view(s, nil)
	return &v, nil
}
