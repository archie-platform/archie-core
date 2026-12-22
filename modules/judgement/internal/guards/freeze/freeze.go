package freeze

import (
	"context"
	"fmt"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// Freezes says whether the organisation has frozen its actions.
type Freezes interface {
	Frozen(ctx context.Context) (bool, error)
}

// Name is the guard's name in verdicts.
const Name = "freeze"

// Guard holds every action that changes something at propose and wait while
// the organisation is frozen. It never changes an action type's level, so lifting the
// freeze puts every action type back where it stood.
type Guard struct {
	Freezes Freezes
}

func (Guard) Name() string { return Name }

func (Guard) Description() string {
	return "Holds changing actions while the organisation is frozen."
}

// Advisory is false.
func (Guard) Advisory() bool { return false }

// Judge returns the freeze's ceiling.
func (f Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	frozen, err := f.Freezes.Frozen(ctx)
	if err != nil {
		return guard.Verdict{}, fmt.Errorf("read freeze: %w", err)
	}
	v := guard.Verdict{Ceiling: Ceiling(frozen, a.Effect.ReadOnly)}
	if v.Ceiling != guard.ActQuietly {
		v.Findings = []guard.Finding{{Text: "the organisation is frozen"}}
	}
	return v, nil
}

// Ceiling is the ceiling a freeze sets: a frozen organisation holds every
// action that changes something at propose and wait, and leaves reading alone.
// The action type levels aren't touched, so lifting the freeze restores them.
func Ceiling(frozen, readOnly bool) guard.Level {
	if frozen && !readOnly {
		return guard.ProposeAndWait
	}
	return guard.ActQuietly
}
