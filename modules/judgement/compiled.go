package judgement

import (
	"context"
	"sync"

	"github.com/archie-platform/archie-core/modules/connectors"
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

type factsRecorderKey struct{}

type factsRecorder struct {
	mu    sync.Mutex
	facts *ObservedFacts
}

func (r *factsRecorder) record(f TargetFacts) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.facts = &ObservedFacts{
		Count: f.Count, DataClass: f.DataClass, Owner: f.Owner, OwnerIdentity: f.OwnerIdentity,
	}
}

func (r *factsRecorder) get() *ObservedFacts {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.facts == nil {
		return nil
	}
	cp := *r.facts
	return &cp
}

// recordingFacts wraps the impact guard's lookup so the decision records the
// exact target facts observed during judgement.
type recordingFacts struct {
	inner TargetLookup
}

func (r recordingFacts) Facts(ctx context.Context, t connectors.Target) (TargetFacts, error) {
	got, err := r.inner.Facts(ctx, t)
	if err != nil {
		return TargetFacts{}, err
	}
	if rec, ok := ctx.Value(factsRecorderKey{}).(*factsRecorder); ok && rec != nil {
		rec.record(got)
	}
	return got, nil
}

// CompiledGuards returns the guards compiled into core, in the order they are
// recorded. Each is called through the same Guard interface as a package guard.
func CompiledGuards(l Lookups) []Guard {
	facts := l.Facts
	if facts != nil {
		facts = recordingFacts{inner: facts}
	}
	return []Guard{
		impact.Guard{Lookup: facts, Defaults: l.Defaults},
		reversibility.Guard{},
		precedent.Guard{ActionTypes: l.ActionTypes},
		provenance.Guard{Events: l.Events},
		timing.Guard{Calendar: l.Calendar},
		cost.Guard{Budgets: l.Budgets, Counts: l.Counts},
		freeze.Guard{Freezes: l.Freezes},
	}
}
