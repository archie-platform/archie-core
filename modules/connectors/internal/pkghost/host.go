package pkghost

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"time"
)

// Errors an entry point returns.
var (
	// ErrUndeclared means the operation or event type is not in the manifest.
	ErrUndeclared = errors.New("not declared by the package manifest")
	// ErrBadInput means an input doesn't match the operation's schema.
	ErrBadInput = errors.New("input doesn't match the operation's schema")
	// ErrDigestMismatch means the call is not the judged action.
	ErrDigestMismatch = errors.New("call is not the judged action")
	// ErrNoIdempotencyKey refuses an action that carries no key, so a retry
	// can't run it twice.
	ErrNoIdempotencyKey = errors.New("action needs an idempotency key")
	// ErrBadOutput means the script answered in a shape the entry point
	// doesn't define.
	ErrBadOutput = errors.New("package returned an unusable result")
	// ErrNotOffered means the package doesn't define that entry point.
	ErrNotOffered = errors.New("package doesn't offer that entry point")
)

// Entry point names, as the script defines them.
const (
	handlerIntake  = "intake"
	handlerResolve = "resolve"
	handlerRun     = "run"
	handlerTick    = "tick"
	handlerJudge   = "judge"
)

// Caller calls a script's handler with a JSON document and returns its JSON
// result. script.Runtime is the one implementation.
type Caller interface {
	// Has reports whether the script defines the handler.
	Has(handler string) bool
	Call(ctx context.Context, handler string, input []byte) ([]byte, error)
}

// Package is an accepted package: its manifest and the script that serves it.
type Package struct {
	manifest *Manifest
	script   Caller
}

// New returns a package that calls script for the manifest's entry points. It
// refuses a script that lacks a handler the manifest needs, so the mismatch
// surfaces when the package is accepted and not on its first call.
func New(m *Manifest, script Caller) (*Package, error) {
	var need []string
	if len(m.Operations) > 0 {
		need = append(need, handlerRun)
	}
	for _, o := range m.Operations {
		if o.Class == ClassAction || o.Class == ClassDelivery {
			need = append(need, handlerResolve)
			break
		}
	}
	c := m.Capabilities
	for handler, on := range map[string]bool{handlerIntake: c.Intake, handlerTick: c.Tick, handlerJudge: c.Judge} {
		if on {
			need = append(need, handler)
		}
	}
	for _, h := range need {
		if !script.Has(h) {
			return nil, fmt.Errorf("%w: the script defines no %s handler, which the manifest of %q needs", ErrInvalid, h, m.Name)
		}
	}
	return &Package{manifest: m, script: script}, nil
}

// Manifest is what the package declared.
func (p *Package) Manifest() *Manifest { return p.manifest }

// Event is one typed event a package produced.
type Event struct {
	Type          string         `json:"type"`
	SourceEventID string         `json:"source_event_id,omitzero"`
	Fields        jsontext.Value `json:"fields,omitzero"`
	LinkKey       string         `json:"link_key,omitzero"`
	OccurredAt    time.Time      `json:"occurred_at,omitzero"`
}

// Intake verifies a webhook payload against the manifest's descriptor and only
// then passes it to the script's intake, which turns it into events. A payload
// that doesn't verify never reaches the script. key is the shared secret the
// descriptor's secret grant resolves to.
func (p *Package) Intake(ctx context.Context, body []byte, headers map[string]string, key []byte) ([]Event, error) {
	if !p.manifest.Capabilities.Intake {
		return nil, fmt.Errorf("intake: %w", ErrNotOffered)
	}
	if err := p.manifest.Webhook.Verify(body, headers, key); err != nil {
		return nil, err
	}
	return p.IntakeVerified(ctx, body, headers)
}

// IntakeVerified passes a payload to the script's intake without verifying it,
// for a caller that has already done so: the events module verifies each
// source's deliveries before it parses them.
func (p *Package) IntakeVerified(ctx context.Context, body []byte, headers map[string]string) ([]Event, error) {
	if !p.manifest.Capabilities.Intake {
		return nil, fmt.Errorf("intake: %w", ErrNotOffered)
	}
	in, err := json.Marshal(struct {
		Payload string            `json:"payload"`
		Headers map[string]string `json:"headers"`
	}{string(body), headers})
	if err != nil {
		return nil, fmt.Errorf("intake: %w", err)
	}
	out, err := p.script.Call(ctx, handlerIntake, in)
	if err != nil {
		return nil, fmt.Errorf("intake: %w", err)
	}
	var events []Event
	if err := json.Unmarshal(out, &events, json.RejectUnknownMembers(true)); err != nil {
		return nil, fmt.Errorf("intake: %w: %w", ErrBadOutput, err)
	}
	return p.checkEvents(events)
}

// Tick hands a package the state core keeps for it and returns the events it
// found and the state to keep, nil when it is unchanged.
func (p *Package) Tick(ctx context.Context, state jsontext.Value) (events []Event, next jsontext.Value, err error) {
	if !p.manifest.Capabilities.Tick {
		return nil, nil, fmt.Errorf("tick: %w", ErrNotOffered)
	}
	if len(state) == 0 {
		state = jsontext.Value(`null`)
	}
	out, err := p.script.Call(ctx, handlerTick, state)
	if err != nil {
		return nil, nil, fmt.Errorf("tick: %w", err)
	}
	var res struct {
		Events []Event        `json:"events"`
		State  jsontext.Value `json:"state"`
	}
	if err := json.Unmarshal(out, &res, json.RejectUnknownMembers(true)); err != nil {
		return nil, nil, fmt.Errorf("tick: %w: %w", ErrBadOutput, err)
	}
	events, err = p.checkEvents(res.Events)
	return events, res.State, err
}

// checkEvents refuses an event of a type the manifest never declared or whose
// fields break the declared schema.
func (p *Package) checkEvents(events []Event) ([]Event, error) {
	for _, e := range events {
		schema, ok := p.manifest.events[e.Type]
		if !ok {
			return nil, fmt.Errorf("event type %q: %w", e.Type, ErrUndeclared)
		}
		if err := validateAgainst(schema, e.Fields); err != nil {
			return nil, fmt.Errorf("event %q: %w: %w", e.Type, ErrBadInput, err)
		}
	}
	return events, nil
}

// Target is what an operation acts on.
type Target struct {
	Kind        string `json:"kind"`
	ID          string `json:"id,omitzero"`
	Environment string `json:"environment,omitzero"`
	Disposable  bool   `json:"disposable,omitzero"`
}

// Resolution is an operation's target and the effect it would have there.
type Resolution struct {
	Target Target
	Effect Effect
}

// Resolve works out the target and effect of one concrete input, for judgement
// before it runs. The declared effect is a floor: a resolution may add a
// privileged effect for this input but can't remove one, and can't call an
// operation read-only that the manifest declared as writing.
func (p *Package) Resolve(ctx context.Context, name string, input jsontext.Value) (Resolution, error) {
	op, err := p.operation(name, input)
	if err != nil {
		return Resolution{}, err
	}
	if op.Class != ClassAction && op.Class != ClassDelivery {
		return Resolution{}, fmt.Errorf("resolve %q: %w: only an action or a delivery has a target", name, ErrNotOffered)
	}
	in, err := json.Marshal(struct {
		Operation string         `json:"operation"`
		Input     jsontext.Value `json:"input"`
	}{name, Canonical(input)})
	if err != nil {
		return Resolution{}, fmt.Errorf("resolve %q: %w", name, err)
	}
	out, err := p.script.Call(ctx, handlerResolve, in)
	if err != nil {
		return Resolution{}, fmt.Errorf("resolve %q: %w", name, err)
	}
	var res struct {
		Target Target `json:"target"`
		Effect Effect `json:"effect"`
	}
	if err := json.Unmarshal(out, &res, json.RejectUnknownMembers(true)); err != nil {
		return Resolution{}, fmt.Errorf("resolve %q: %w: %w", name, ErrBadOutput, err)
	}
	if res.Target.Kind == "" {
		return Resolution{}, fmt.Errorf("resolve %q: %w: no target kind", name, ErrBadOutput)
	}
	e := res.Effect
	e.ReadOnly = e.ReadOnly && op.Effect.ReadOnly
	e.PrivilegeChange = e.PrivilegeChange || op.Effect.PrivilegeChange
	e.SecretAccess = e.SecretAccess || op.Effect.SecretAccess
	if e.Reversibility == "" {
		e.Reversibility = op.Effect.Reversibility
	}
	return Resolution{Target: res.Target, Effect: e}, nil
}

// Call is one judged operation to run. Digest is what the judgement covered.
type Call struct {
	Operation      string
	Input          jsontext.Value
	IdempotencyKey string
	// Digest is the digest of the operation and input as judged.
	Digest string
}

// Output is what run returned. Secret says the value is a secret and must
// never be logged, recorded or displayed. OutcomeUnknown says the package
// can't confirm what its effect did. Pending says the package started the
// action and it is still running; a later task.finished event for its
// idempotency key reports the result.
type Output struct {
	Value          string
	Secret         bool
	OutcomeUnknown bool
	Pending        bool
}

// Run calls the script's run with exactly the judged operation and input. A
// call whose digest isn't the judged one is refused before the script runs.
func (p *Package) Run(ctx context.Context, c Call) (Output, error) {
	if Digest(c.Operation, c.Input) != c.Digest {
		return Output{}, fmt.Errorf("run %q: %w", c.Operation, ErrDigestMismatch)
	}
	op, err := p.operation(c.Operation, c.Input)
	if err != nil {
		return Output{}, err
	}
	if (op.Class == ClassAction || !op.Effect.ReadOnly) && c.IdempotencyKey == "" {
		return Output{}, fmt.Errorf("run %q: %w", c.Operation, ErrNoIdempotencyKey)
	}
	in, err := json.Marshal(struct {
		Operation      string         `json:"operation"`
		Input          jsontext.Value `json:"input"`
		IdempotencyKey string         `json:"idempotency_key,omitzero"`
	}{c.Operation, Canonical(c.Input), c.IdempotencyKey})
	if err != nil {
		return Output{}, fmt.Errorf("run %q: %w", c.Operation, err)
	}
	out, err := p.script.Call(ctx, handlerRun, in)
	if err != nil {
		return Output{}, fmt.Errorf("run %q: %w", c.Operation, err)
	}
	var res struct {
		Output         string `json:"output"`
		OutcomeUnknown bool   `json:"outcome_unknown"`
		Pending        bool   `json:"pending"`
	}
	if err := json.Unmarshal(out, &res, json.RejectUnknownMembers(true)); err != nil {
		return Output{}, fmt.Errorf("run %q: %w: %w", c.Operation, ErrBadOutput, err)
	}
	return Output{Value: res.Output, Secret: op.Class == ClassSecret, OutcomeUnknown: res.OutcomeUnknown, Pending: res.Pending}, nil
}

func (p *Package) operation(name string, input jsontext.Value) (operation, error) {
	op, ok := p.manifest.ops[name]
	if !ok {
		return operation{}, fmt.Errorf("operation %q: %w", name, ErrUndeclared)
	}
	if err := validateAgainst(op.input, input); err != nil {
		return operation{}, fmt.Errorf("operation %q: %w: %w", name, ErrBadInput, err)
	}
	return op, nil
}

// Action is one concrete action put to a guard package.
type Action struct {
	Operation string         `json:"operation"`
	Input     jsontext.Value `json:"input"`
	Digest    string         `json:"digest"`
	Target    Target         `json:"target"`
	Effect    Effect         `json:"effect"`
	// Diagnosis and Evidence are what the proposing agent concluded and read.
	Diagnosis string     `json:"diagnosis,omitzero"`
	Evidence  []Evidence `json:"evidence,omitzero"`
}

// Evidence is one tool result the agent read.
type Evidence struct {
	Source string `json:"source"`
	Text   string `json:"text"`
}

// Finding is one thing a guard noticed. Strength is weak, moderate or strong,
// or empty when the guard didn't say.
type Finding struct {
	Text     string `json:"text"`
	Evidence string `json:"evidence,omitzero"`
	Strength string `json:"strength,omitzero"`
}

// Verdict is a guard package's answer. Ceiling is 1 (act quietly) to 5
// (never), or 0 when the guard gave none.
type Verdict struct {
	Ceiling    int       `json:"ceiling"`
	Findings   []Finding `json:"findings,omitzero"`
	BlindSpots []string  `json:"blind_spots,omitzero"`
}

// Judge puts one action to a guard package.
func (p *Package) Judge(ctx context.Context, a Action) (Verdict, error) {
	if !p.manifest.Capabilities.Judge {
		return Verdict{}, fmt.Errorf("judge: %w", ErrNotOffered)
	}
	in, err := json.Marshal(a)
	if err != nil {
		return Verdict{}, fmt.Errorf("judge: %w", err)
	}
	out, err := p.script.Call(ctx, handlerJudge, in)
	if err != nil {
		return Verdict{}, fmt.Errorf("judge: %w", err)
	}
	var v Verdict
	if err := json.Unmarshal(out, &v, json.RejectUnknownMembers(true)); err != nil {
		return Verdict{}, fmt.Errorf("judge: %w: %w", ErrBadOutput, err)
	}
	if v.Ceiling < 0 || v.Ceiling > 5 {
		return Verdict{}, fmt.Errorf("judge: %w: ceiling %d is outside 0 to 5", ErrBadOutput, v.Ceiling)
	}
	for _, f := range v.Findings {
		if !slices.Contains([]string{"", "weak", "moderate", "strong"}, f.Strength) {
			return Verdict{}, fmt.Errorf("judge: %w: finding strength %q", ErrBadOutput, f.Strength)
		}
	}
	return v, nil
}

// Digest is the SHA-256 of an operation and its input. It is the identity of
// a judged action: spelling the input differently doesn't change it.
func Digest(operation string, input jsontext.Value) string {
	h := sha256.New()
	h.Write([]byte(operation))
	h.Write([]byte{0})
	h.Write(Canonical(input))
	return hex.EncodeToString(h.Sum(nil))
}

// Canonical is the form an input is hashed and sent in. Two spellings of the
// same JSON are the same action: an input that has been through a step record
// or a decision body comes back spelled differently, and an action must still
// run as the one judged. RFC 8785's form keeps a number's exact digits, so two
// large ids stay two actions.
func Canonical(input jsontext.Value) jsontext.Value {
	out := slices.Clone(input)
	if err := out.Canonicalize(jsontext.CanonicalizeRawInts(false)); err != nil {
		return input
	}
	return out
}
