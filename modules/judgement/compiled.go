package judgement

import (
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/cost"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/freeze"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/impact"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/precedent"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/provenance"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/reversibility"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/timing"
)

// The lookups the compiled guards are constructed with. A guard reads nothing
// else.
type (
	// Events says where a run came from.
	Events = provenance.Events
	// ActionTypeLevels reports the level of an action type.
	ActionTypeLevels = precedent.ActionTypeLevels
	// TargetLookup supplies the facts a target's declaration lacks.
	TargetLookup = impact.TargetLookup
	// DefaultOwners says whether the organisation has a default owner.
	DefaultOwners = impact.DefaultOwners
	// Calendar says whether the organisation's schedule holds changes now.
	Calendar = timing.Calendar
	// Budgets says how many actions a run and a day may take.
	Budgets = cost.Budgets
	// ActionCounts says how many changing actions a run and a day have had.
	ActionCounts = cost.ActionCounts
	// Freezes says whether the organisation has frozen its actions.
	Freezes = freeze.Freezes
)

// Lookups are everything the compiled guards read.
type Lookups struct {
	Facts       TargetLookup
	Defaults    DefaultOwners
	ActionTypes ActionTypeLevels
	Events      Events
	Calendar    Calendar
	Budgets     Budgets
	Counts      ActionCounts
	Freezes     Freezes
}

// CompiledGuards returns the guards compiled into core, in the order they are
// recorded. Each is called through the same Guard interface as a package guard.
func CompiledGuards(l Lookups) []Guard {
	return []Guard{
		impact.Guard{Lookup: l.Facts, Defaults: l.Defaults},
		reversibility.Guard{},
		precedent.Guard{ActionTypes: l.ActionTypes},
		provenance.Guard{Events: l.Events},
		timing.Guard{Calendar: l.Calendar},
		cost.Guard{Budgets: l.Budgets, Counts: l.Counts},
		freeze.Guard{Freezes: l.Freezes},
	}
}
