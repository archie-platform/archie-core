package timing

import (
	"context"
	"fmt"
	"time"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// Calendar says whether the organisation's schedule holds changing actions
// now: business hours and blackout windows.
type Calendar interface {
	Hold(ctx context.Context, now time.Time) (reason string, held bool, err error)
}

// Name is the guard's name in verdicts.
const Name = "timing"

// Guard holds every action that changes something at propose and wait outside
// business hours and inside a blackout. Reading is never held.
type Guard struct {
	Calendar Calendar
	// Clock is the time the guard reads. Nil is the wall clock.
	Clock guard.Clock
}

func (Guard) Name() string { return Name }

func (Guard) Description() string {
	return "Holds changing actions outside business hours and during blackout windows."
}

// Advisory is false.
func (Guard) Advisory() bool { return false }

// Judge returns the timing ceiling.
func (t Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	if a.Effect.ReadOnly {
		return guard.Verdict{Ceiling: guard.ActQuietly}, nil
	}
	reason, held, err := t.Calendar.Hold(ctx, t.Clock.Now())
	if err != nil {
		return guard.Verdict{}, fmt.Errorf("read schedule: %w", err)
	}
	if held {
		return guard.Verdict{Ceiling: guard.ProposeAndWait, Findings: []guard.Finding{{Text: reason}}}, nil
	}
	return guard.Verdict{Ceiling: guard.ActQuietly}, nil
}
