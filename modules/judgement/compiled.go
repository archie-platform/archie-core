package judgement

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/google/uuid"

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

// builtInGuardNamespace is the UUID v5 namespace for compiled guards' stable
// IDs. Each compiled guard's key is permanent so renaming a guard keeps its ID.
var builtInGuardNamespace = uuid.MustParse("9f7e1c4a-5b2d-4c8e-9a10-3d6f8b2c4e71")

func builtInGuardID(key string) uuid.UUID {
	return uuid.NewSHA1(builtInGuardNamespace, []byte(key))
}

// builtGuard records which build of core answered, as an extension records its
// package digest, and carries the compiled guard's stable ID.
type builtGuard struct {
	Guard
	id              uuid.UUID
	version, digest string
}

func (b builtGuard) ID() uuid.UUID   { return b.id }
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
	version = info.Main.Version
	if version == "(devel)" {
		version = ""
	}
	return version, hex.EncodeToString(sum[:])
}

// CompiledGuards returns the guards compiled into core, in the order they are
// recorded. Each is called through the same Guard interface as a package guard
// and carries the build's version and digest.
func CompiledGuards(l Lookups) []Guard {
	facts := l.Facts
	if facts != nil {
		facts = recordingFacts{inner: facts}
	}
	entries := []struct {
		key   string
		guard Guard
	}{
		{"impact", impact.Guard{Lookup: facts, Defaults: l.Defaults}},
		{"reversibility", reversibility.Guard{}},
		{"precedent", precedent.Guard{ActionTypes: l.ActionTypes}},
		{"provenance", provenance.Guard{Events: l.Events}},
		{"timing", timing.Guard{Calendar: l.Calendar, Clock: l.Clock}},
		{"cost", cost.Guard{Budgets: l.Budgets, Counts: l.Counts, Clock: l.Clock}},
		{"freeze", freeze.Guard{Freezes: l.Freezes}},
		{"integrity", integrity.Guard{Model: l.Judge, Assets: guardPrompts{}, Clock: l.Clock}},
		{"policy", policy.Guard{Policy: l.Policy, Model: l.Judge, Assets: guardPrompts{}, Clock: l.Clock}},
		{"confidence", confidence.Guard{Model: l.Judge, Assets: guardPrompts{}, Clock: l.Clock}},
	}
	version, digest := buildIdentity()
	guards := make([]Guard, len(entries))
	for i, e := range entries {
		guards[i] = builtGuard{Guard: e.guard, id: builtInGuardID(e.key), version: version, digest: digest}
	}
	return guards
}
