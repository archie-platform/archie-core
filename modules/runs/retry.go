package runs

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// maxRetryAttempts bounds retry.attempts, which counts every run of the step,
// the first included.
const maxRetryAttempts = 10

// retryMark is the journal entry for one failed attempt. WakeAt is fixed when
// the entry is first recorded, so a restart during the backoff resumes at the
// same time instead of starting the wait again.
type retryMark struct {
	Attempt int       `json:"attempt"`
	Of      int       `json:"of"`
	Error   string    `json:"error"`
	WakeAt  time.Time `json:"wake_at"`
}

// retryable reports whether a step's failure may run it again. An unknown
// outcome never does: the effect may already have happened (R15).
func retryable(err error) bool {
	return stepFailed(err) && !errors.Is(err, ErrOutcomeUnknown)
}

// retryBackoff parses the policy's wait between attempts. An empty backoff
// retries at once.
func retryBackoff(policy *RetryPolicy) (time.Duration, error) {
	if policy == nil || policy.Backoff == "" {
		return 0, nil
	}
	backoff, err := time.ParseDuration(policy.Backoff)
	if err != nil || backoff < 0 {
		return 0, fmt.Errorf("%q is not a duration such as 30s", policy.Backoff)
	}
	return backoff, nil
}

// errAttemptFailed stands for an attempt whose failure is recorded in the
// journal and is not run again.
var errAttemptFailed = errors.New("attempt failed")

// retryEntryName is the journal name of failed attempt n of a step.
func retryEntryName(name string, n int) string { return fmt.Sprintf("retry:%s:%d", name, n) }

// retryEntry finds where failed attempt n of the step was journaled.
func (rc *Context) retryEntry(name string, n int) (int, bool) {
	want := retryEntryName(name, n)
	for seq, s := range rc.saved {
		if s.Name == want {
			return seq, true
		}
	}
	return 0, false
}

// attempt runs a step, and runs it again after each failure until it has run
// policy.Attempts times. Every failed attempt is journaled before the wait, so
// replay passes through the earlier attempts and the count survives a restart.
func attempt(rc *Context, name string, policy *RetryPolicy, run func() (StepResult, error)) (StepResult, error) {
	attempts := 1
	var backoff time.Duration
	if policy != nil {
		attempts = policy.Attempts
		// Saving the workflow has already refused a backoff that does not parse.
		backoff, _ = retryBackoff(policy)
	}
	for n := 1; ; n++ {
		var res StepResult
		var err error
		if seq, ok := rc.retryEntry(name, n); ok {
			// The entry is the attempt's recorded failure. Executing the step
			// again could take a different path, so replay skips it.
			rc.next, err = seq, errAttemptFailed
		} else {
			res, err = run()
		}
		if err == nil || n >= attempts || !retryable(err) {
			return res, err
		}
		if err := rc.retryAfter(name, n, attempts, backoff, err); err != nil {
			return StepResult{}, err
		}
	}
}

// retryAfter journals failed attempt n of a step and suspends the run until the
// backoff has passed. The run waits in the store with a wake time, so no worker
// sleeps. A dry run only journals.
func (rc *Context) retryAfter(name string, n, of int, backoff time.Duration, cause error) error {
	mark, err := rc.Step(retryEntryName(name, n), func(context.Context, string) (retryMark, error) {
		return retryMark{Attempt: n, Of: of, Error: cause.Error(), WakeAt: time.Now().Add(backoff).UTC()}, nil
	})
	if err != nil {
		return err
	}
	if !rc.Dry() && time.Now().Before(mark.WakeAt) {
		return rc.suspend(&mark.WakeAt, "")
	}
	return nil
}
