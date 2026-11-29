// Package guard is the guard context: the types a guard receives and returns,
// and nothing else. A compiled guard and a package guard are called the same
// way, with an Action and a Verdict, and a guard reaches no database, no other
// module's API and no network except through the lookups it is constructed
// with.
package guard

import (
	"context"
	"encoding/json/jsontext"
	"fmt"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
)

// Target, Effect and Installation are the connectors module's data types an
// action carries. They hold no behaviour.
type (
	Target       = connectors.Target
	Effect       = connectors.Effect
	Installation = connectors.Installation
)

// What an action declares about undoing it.
const (
	UndoneAutomatically = connectors.UndoneAutomatically
	Recoverable         = connectors.Recoverable
	Irreversible        = connectors.Irreversible
)

// Run is the run an action belongs to, as a guard may see it.
type Run struct {
	RunID uuid.UUID
	Key   string
}

type runKey struct{}

// WithRun returns ctx carrying the run an action belongs to.
func WithRun(ctx context.Context, r Run) context.Context { return context.WithValue(ctx, runKey{}, r) }

// RunOf is the run ctx carries, or the zero Run.
func RunOf(ctx context.Context) Run {
	r, _ := ctx.Value(runKey{}).(Run)
	return r
}

// Action is one concrete action: the exact operation on the exact target.
type Action struct {
	Connector string `json:"connector"`
	// Installation is the installation Connector resolved to when the action
	// was judged. Executing the decision runs there, whatever scope the
	// approver acts for.
	Installation connectors.Installation `json:"installation"`
	Name         string                  `json:"name"`
	Input        jsontext.Value          `json:"input"`
	Digest       string                  `json:"digest"`
	Target       connectors.Target       `json:"target"`
	Effect       connectors.Effect       `json:"effect"`
}

// ActionType identifies the actions that share an autonomy level: one
// connector's action on one kind of target in one environment.
type ActionType struct {
	Connector   string `json:"connector"`
	Action      string `json:"action"`
	TargetKind  string `json:"target_kind"`
	Environment string `json:"environment"`
}

// ActionType returns the type of the action.
func (a Action) ActionType() ActionType {
	return ActionType{Connector: a.Connector, Action: a.Name, TargetKind: a.Target.Kind, Environment: a.Target.Environment}
}

// Finding is one thing a guard noticed, with what it rests on.
type Finding struct {
	Text     string `json:"text"`
	Evidence string `json:"evidence,omitzero"`
	// Strength is how much the evidence supports the finding: weak, moderate
	// or strong.
	Strength string `json:"strength,omitzero"`
}

// JudgeRecord is what one model judge answered and what it was judged on,
// kept whole so the verdict can be audited without asking the model again.
type JudgeRecord struct {
	Model      string  `json:"model,omitzero"`
	ResultID   string  `json:"result_id,omitzero"`
	Answer     string  `json:"answer,omitzero"`
	Confidence float64 `json:"confidence,omitzero"`
	Reason     string  `json:"reason,omitzero"`
	// Basis is the text the judge was given beyond the action, and
	// BasisDigest its SHA-256.
	Basis       string `json:"basis,omitzero"`
	BasisDigest string `json:"basis_digest,omitzero"`
	// Answers is the judge service's answers as it returned them.
	Answers jsontext.Value `json:"answers,omitzero"`
	// Trusted says the judge has passed its eval; AdvisoryReason says why
	// not when it hasn't.
	Trusted        bool   `json:"trusted,omitzero"`
	AdvisoryReason string `json:"advisory_reason,omitzero"`
	EvalDate       string `json:"eval_date,omitzero"`
	// Request and Response are the exact bodies the judge endpoint was sent
	// and returned, kept for audit.
	Request      jsontext.Value `json:"request,omitzero"`
	Response     jsontext.Value `json:"response,omitzero"`
	EndpointPath string         `json:"endpoint_path,omitzero"`
	HTTPStatus   int            `json:"http_status,omitzero"`
	LatencyMS    int64          `json:"latency_ms,omitzero"`
}

// Verdict is one guard's judgement of one action.
type Verdict struct {
	Guard string `json:"guard"`
	// Version and Digest say which build answered: an extension's own release
	// and package digest, or core's version and build digest for a compiled
	// guard.
	Version    string    `json:"version,omitzero"`
	Digest     string    `json:"digest,omitzero"`
	Ceiling    Level     `json:"ceiling"`
	Findings   []Finding `json:"findings,omitzero"`
	BlindSpots []string  `json:"blind_spots,omitzero"`
	// Judges is every model judgement the verdict rests on.
	Judges []JudgeRecord `json:"judges,omitzero"`
	// Advisory verdicts are recorded and set no ceiling.
	Advisory bool `json:"advisory,omitzero"`
	// Eval is the shipped evaluation result the guard's judge is measured
	// against, so the verdict and the evidence for trusting it travel
	// together. Nil for a guard that asks no model.
	Eval *EvalRecord `json:"eval,omitzero"`
	// Failed says why the guard couldn't answer; its ceiling is then
	// propose and wait.
	Failed string `json:"failed,omitzero"`
	// Owner is the id of the person the impact guard found answering for the
	// target, empty when it found none.
	Owner string `json:"owner,omitzero"`
	// ActionTypeID carries the row id ensured by the precedent guard so record
	// does not need to ensure the action type a second time.
	ActionTypeID uuid.UUID `json:"-"`
}

// Guard judges one concrete action. It has the input and output of a package's judge.
type Guard interface {
	Name() string
	// Advisory guards are recorded but set no ceiling.
	Advisory() bool
	// Judge returns the guard's verdict. An error, a timeout or a verdict
	// with no ceiling holds the action at propose and wait.
	Judge(ctx context.Context, a Action) (Verdict, error)
}

// Level is how much autonomy an action runs with, from the most (act
// quietly) to the least (never). A higher value means less autonomy.
type Level int

// The five levels, in order of decreasing autonomy.
const (
	ActQuietly Level = iota + 1
	ActAndTell
	ProposeAndWait
	Escalate
	Never
)

var levelNames = [...]string{
	ActQuietly:     "act_quietly",
	ActAndTell:     "act_and_tell",
	ProposeAndWait: "propose_and_wait",
	Escalate:       "escalate",
	Never:          "never",
}

func (l Level) String() string {
	if l < ActQuietly || l > Never {
		return fmt.Sprintf("level(%d)", int(l))
	}
	return levelNames[l]
}

// MarshalText writes the level's name.
func (l Level) MarshalText() ([]byte, error) {
	if l < ActQuietly || l > Never {
		return nil, fmt.Errorf("no level %d", int(l))
	}
	return []byte(levelNames[l]), nil
}

// UnmarshalText reads a level's name.
func (l *Level) UnmarshalText(b []byte) error {
	for i, name := range levelNames {
		if name != "" && name == string(b) {
			*l = Level(i)
			return nil
		}
	}
	return fmt.Errorf("no level named %q", b)
}

// Runs reports whether an action at this level runs without waiting for
// anyone.
func (l Level) Runs() bool { return l == ActQuietly || l == ActAndTell }

// Lowest is the level with the least autonomy among levels.
func Lowest(levels ...Level) Level {
	out := ActQuietly
	for _, l := range levels {
		out = max(out, l)
	}
	return out
}
