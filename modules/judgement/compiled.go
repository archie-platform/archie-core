package judgement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/archie-platform/archie-core/internal/platform/prompts"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/confidence"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/cost"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/freeze"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/impact"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/integrity"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/policy"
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
	// PolicyRules supplies the organisation's plain-language policy.
	PolicyRules = policy.Rules
	// JudgeModel asks the organisation's judge model questions.
	JudgeModel = guard.Classifier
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
	// Policy supplies the rules the policy guard judges against. With none the
	// guard has nothing to check.
	Policy PolicyRules
	// Judge answers the questions the model-backed guards ask. With none they
	// record that they did not judge.
	Judge JudgeModel
	// Clock is the time the guards read. Nil is the wall clock.
	Clock guard.Clock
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

// guardPrompts serves the questions the compiled guards ask the judge model
// from the prompts package.
type guardPrompts struct{}

func (guardPrompts) Prompt(name string) ([]byte, error) { return prompts.Guard(name) }

// builtGuard records which build of core answered, as an extension records its
// package digest.
type builtGuard struct {
	Guard
	version, digest string
}

func (b builtGuard) Version() string { return b.version }
func (b builtGuard) Digest() string  { return b.digest }

// buildIdentity is the version of this build of core and a digest of its
// revision. A build without version control information digests only its main
// module, so two such builds are not told apart.
func buildIdentity() (version, digest string) {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "unknown", ""
	}
	parts := []string{info.Main.Path + "@" + info.Main.Version}
	for _, s := range info.Settings {
		if s.Key == "vcs.revision" || s.Key == "vcs.modified" {
			parts = append(parts, s.Key+"="+s.Value)
		}
	}
	sum := sha256.Sum256([]byte(strings.Join(parts, "\n")))
	return info.Main.Version, hex.EncodeToString(sum[:])
}

// CompiledGuards returns the guards compiled into core, in the order they are
// recorded. Each is called through the same Guard interface as a package guard
// and carries the build's version and digest.
func CompiledGuards(l Lookups) ([]Guard, error) {
	facts := l.Facts
	if facts != nil {
		facts = recordingFacts{inner: facts}
	}
	integrityGuard, err := integrity.New(l.Judge, guardPrompts{}, l.Clock)
	if err != nil {
		return nil, fmt.Errorf("integrity guard: %w", err)
	}
	guards := []Guard{
		impact.Guard{Lookup: facts, Defaults: l.Defaults},
		reversibility.Guard{},
		precedent.Guard{ActionTypes: l.ActionTypes},
		provenance.Guard{Events: l.Events},
		timing.Guard{Calendar: l.Calendar},
		cost.Guard{Budgets: l.Budgets, Counts: l.Counts},
		freeze.Guard{Freezes: l.Freezes},
		integrityGuard,
		policy.Guard{Policy: l.Policy, Model: l.Judge, Assets: guardPrompts{}, Clock: l.Clock},
		confidence.Guard{Model: l.Judge, Assets: guardPrompts{}, Clock: l.Clock},
	}
	version, digest := buildIdentity()
	for i, g := range guards {
		guards[i] = builtGuard{Guard: g, version: version, digest: digest}
	}
	return guards, nil
}
