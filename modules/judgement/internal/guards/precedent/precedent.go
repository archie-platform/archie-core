package precedent

import (
	"context"
	"fmt"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// ActionTypeLevels reports the level and id of an action type.
type ActionTypeLevels interface {
	Level(ctx context.Context, c guard.ActionType, readOnly bool) (guard.Level, uuid.UUID, error)
}

// Name is the guard's name in verdicts.
const Name = "precedent"

// Guard sets a ceiling from the action type's current level. An action type
// starts at its default (read-only action types act quietly, every other action type
// proposes and waits) and stays wherever its history has put it.
type Guard struct {
	ActionTypes ActionTypeLevels
}

func (Guard) Name() string { return Name }

func (Guard) Description() string {
	return "Sets a ceiling from the action type's current autonomy level."
}

// Advisory is false.
func (Guard) Advisory() bool { return false }

// Judge returns the action type's level.
func (p Guard) Judge(ctx context.Context, a guard.Action) (guard.Verdict, error) {
	level, id, err := p.ActionTypes.Level(ctx, a.ActionType(), a.Effect.ReadOnly)
	if err != nil {
		return guard.Verdict{}, fmt.Errorf("read action type level: %w", err)
	}
	return guard.Verdict{Ceiling: level, ActionTypeID: id, Findings: []guard.Finding{{Text: "this action type is at " + level.String()}}}, nil
}
