package cost

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// Budgets says how many actions one run, and the organisation in a day, may
// take.
type Budgets interface {
	ActionBudgets(ctx context.Context) (perRun, perDay int, err error)
}

// ActionCounts says how many changing actions were judged for a run, and in
// the day before now, not counting the attempt named key.
type ActionCounts interface {
	Actions(ctx context.Context, runID uuid.UUID, key string, now time.Time) (inRun, inDay int, err error)
}

// Name is the guard's name in verdicts.
const Name = "cost"

// Guard holds an action that changes something at propose and wait once its run
// or the organisation's day has used its action budget. Reading is free.
type Guard struct {
	Budgets Budgets
	Counts  ActionCounts
	// Now is the clock; nil means time.Now.
	Now func() time.Time
}

func (Guard) Name() string { return Name }

// Advisory is false.
func (Guard) Advisory() bool { return false }

// Judge returns the cost ceiling.
func (c Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	if a.Effect.ReadOnly {
		return guard.Verdict{Ceiling: guard.ActQuietly}, nil
	}
	perRun, perDay, err := c.Budgets.ActionBudgets(ctx)
	if err != nil {
		return guard.Verdict{}, fmt.Errorf("read budgets: %w", err)
	}
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	run := guard.RunOf(ctx)
	inRun, inDay, err := c.Counts.Actions(ctx, run.RunID, run.Key, now())
	if err != nil {
		return guard.Verdict{}, fmt.Errorf("count actions: %w", err)
	}
	var findings []guard.Finding
	if inRun >= perRun {
		findings = append(findings, guard.Finding{Text: fmt.Sprintf("this run has used its budget of %d actions", perRun)})
	}
	if inDay >= perDay {
		findings = append(findings, guard.Finding{Text: fmt.Sprintf("the organisation has used its budget of %d actions for the day", perDay)})
	}
	if len(findings) > 0 {
		return guard.Verdict{Ceiling: guard.ProposeAndWait, Findings: findings}, nil
	}
	return guard.Verdict{Ceiling: guard.ActQuietly}, nil
}
