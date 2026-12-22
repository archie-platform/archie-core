package reversibility

import (
	"context"
	"errors"

	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
)

// Name is the guard's name in verdicts.
const Name = "reversibility"

// Guard sets a ceiling from whether the action can be undone, as the
// connector declares it.
type Guard struct{}

func (Guard) Name() string { return Name }

func (Guard) Description() string {
	return "Sets a ceiling from whether the declared action can be undone."
}

// Advisory is false: the declaration is data, not a model's opinion.
func (Guard) Advisory() bool { return false }

// Judge maps the declared reversibility to a ceiling. An action that declares
// none lacks the evidence this guard needs.
func (Guard) Judge(_ context.Context, a guard.Action) (guard.Verdict, error) {
	switch {
	case a.Effect.ReadOnly:
		return guard.Verdict{Ceiling: guard.ActQuietly}, nil
	case a.Effect.Reversibility == guard.UndoneAutomatically:
		return guard.Verdict{Ceiling: guard.ActQuietly, Findings: []guard.Finding{{Text: "undone automatically"}}}, nil
	case a.Effect.Reversibility == guard.Recoverable || a.Target.Disposable:
		return guard.Verdict{Ceiling: guard.ActAndTell, Findings: []guard.Finding{{Text: "recoverable, or the target is disposable"}}}, nil
	case a.Effect.Reversibility == guard.Irreversible:
		return guard.Verdict{Ceiling: guard.ProposeAndWait, Findings: []guard.Finding{{Text: "irreversible"}}}, nil
	}
	return guard.Verdict{}, errors.New("the connector declares no reversibility for this action")
}
