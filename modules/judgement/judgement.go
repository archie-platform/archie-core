// Package judgement decides whether a concrete action runs, and runs only the
// action it judged. Hard rules refuse first; every guard then sets a ceiling,
// and the action runs at the lowest one. Each decision is recorded with every
// verdict, so the run's trail and the action type's history can read it.
package judgement

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/guard"
	"github.com/archie-platform/archie-core/modules/judgement/internal/guards/impact"
	"github.com/archie-platform/archie-core/modules/judgement/internal/store"
)

// guardTimeout bounds one guard, so a slow guard holds an action no longer.
const guardTimeout = 10 * time.Second

var (
	// ErrRefused means a hard rule refused the action.
	ErrRefused = errors.New("refused by a hard rule")
	// ErrHeld means the action's level needs someone's approval first.
	ErrHeld = errors.New("held for approval")
	// ErrAltered means the action to run isn't the one that was judged.
	ErrAltered = errors.New("action differs from the one judged")
	// ErrDryRun means the decision was made for a dry run and the action
	// changes something, so it is never executed.
	ErrDryRun = errors.New("dry run: not executed")
	// ErrUnapproved means the action needs an approval it doesn't have, or the
	// approval offered was given for a different action.
	ErrUnapproved = errors.New("not approved")
)

// The guard context's types are judgement's own vocabulary.
type (
	// Action is one concrete action: the exact operation on the exact target.
	Action = guard.Action
	// ActionType identifies the actions that share an autonomy level.
	ActionType = guard.ActionType
	// Finding is one thing a guard noticed, with what it rests on.
	Finding = guard.Finding
	// JudgeRecord is what one model judge answered and what it was judged on.
	JudgeRecord = guard.JudgeRecord
	// Verdict is one guard's judgement of one action.
	Verdict = guard.Verdict
	// Guard judges one concrete action.
	Guard = guard.Guard
	// Level is how much autonomy an action runs with.
	Level = guard.Level
)

// The five levels, in order of decreasing autonomy.
const (
	ActQuietly     = guard.ActQuietly
	ActAndTell     = guard.ActAndTell
	ProposeAndWait = guard.ProposeAndWait
	Escalate       = guard.Escalate
	Never          = guard.Never
)

func lowest(levels ...Level) Level { return guard.Lowest(levels...) }

// HardRule refuses actions outright. Hard rules run before any guard.
type HardRule interface {
	// Refuses reports whether a rule forbids the action: the rule's id and why.
	Refuses(ctx context.Context, a Action) (by, reason string, refused bool)
}

// ObservedFacts are the target facts observed by the impact guard's lookup
// when judging an action. Reassessment compares them alongside Resolve's
// Target so CMDB changes (owner, data class, target count) invalidate stale
// approvals even when Resolve's Target is unchanged.
type ObservedFacts struct {
	Count         int    `json:"count,omitzero"`
	DataClass     string `json:"data_class,omitzero"`
	Owner         string `json:"owner,omitzero"`
	OwnerIdentity string `json:"owner_identity,omitzero"`
}

// Decision is the judgement of one action.
type Decision struct {
	ID           uuid.UUID `json:"id"`
	RunID        uuid.UUID `json:"run_id"`
	Key          string    `json:"key"`
	ActionTypeID uuid.UUID `json:"action_type_id"`
	Action       Action    `json:"action"`
	Level        Level     `json:"level"`
	Verdicts     []Verdict `json:"verdicts"`
	// Facts are the target facts observed by the built-in impact lookup during
	// judgement, nil when no lookup ran.
	Facts *ObservedFacts `json:"facts,omitzero"`
	// RefusedBy names the hard rule that refused the action, if one did.
	RefusedBy string `json:"refused_by,omitzero"`
	// Workflow is the workflow the decision was made for. Execution checks it
	// again, so a held chat action stays prohibited whatever approval it has.
	Workflow string `json:"workflow,omitzero"`
	// ChangeRequest says approval goes through a change request, and
	// ChangeRequestRule which change-request rule said so.
	ChangeRequest     bool      `json:"change_request,omitzero"`
	ChangeRequestRule string    `json:"change_request_rule,omitzero"`
	Reason            string    `json:"reason,omitzero"`
	At                time.Time `json:"at"`
	// Dry marks a decision made for a dry run. It is recorded for the run's
	// trail and counts toward nothing: not spend, not an action type's history.
	Dry bool `json:"dry,omitzero"`
	// Calls are the calls to the connector behind this decision: the resolve
	// that placed its target, the target facts it was judged on, and the
	// invoke that ran it. Each holds the request core sent and the response it
	// received, with credentials removed.
	Calls []connectors.Call `json:"calls,omitzero"`
}

// Owner is the id of the person who answers for the decision's target, or empty
// when the impact guard found none. Only the built-in guard's word counts, so
// an extension can't name who is asked.
func (d Decision) Owner() string {
	for _, v := range d.Verdicts {
		if v.Guard == impact.Name && v.Owner != "" {
			return v.Owner
		}
	}
	if d.Facts != nil && d.Facts.Owner != "" {
		return d.Facts.Owner
	}
	return ""
}

// TargetFacts returns the target facts observed when judging d, falling back to
// the impact guard's recorded owner when Facts is nil.
func (d Decision) TargetFacts() ObservedFacts {
	if d.Facts != nil {
		f := *d.Facts
		if f.Owner == "" {
			f.Owner = d.Owner()
		}
		return f
	}
	if owner := d.Owner(); owner != "" {
		return ObservedFacts{Owner: owner}
	}
	return ObservedFacts{}
}

// Request asks for one action to be judged. Key identifies the attempt to run
// it: the same key is the same decision, so a replayed step never judges
// twice.
type Request struct {
	RunID     uuid.UUID
	Key       string
	Connector string
	Action    string
	Input     jsontext.Value
	// Workflow is the workflow the run executes, the principal hard rules see.
	Workflow string
	// Diagnosis and Evidence are what the proposing agent concluded and read,
	// for guards that weigh the reasoning behind an action. Both may be empty.
	Diagnosis string
	Evidence  []Evidence
	// Dry judges the action for a dry run: the decision is recorded apart from
	// the history autonomy and budgets count, and it is never executed unless
	// the action only reads.
	Dry bool
	// Overlay is policy text a dry run judges under as if it were published.
	Overlay *PolicyOverlay
}

// Tools finds the tool that resolves and runs an action. Tool resolves a
// connector's name for the scope ctx acts for. Installed finds the tool of an
// installation a decision already recorded.
type Tools interface {
	Tool(ctx context.Context, name string) (connectors.Tool, bool)
	Installed(id string) (connectors.Tool, bool)
}

// FailureRecorder is told when an action failed, so the action type loses
// the autonomy it had.
type FailureRecorder interface {
	Failed(ctx context.Context, c ActionType) error
}

type recorder interface {
	EnsureActionType(ctx context.Context, c store.ActionType) (store.ActionType, error)
	Record(ctx context.Context, d store.Decision) (store.Decision, error)
	ForRun(ctx context.Context, orgID string, runID uuid.UUID) ([]store.Decision, error)
	AppendCall(ctx context.Context, orgID string, id uuid.UUID, call string) error
}

// callCollector keeps the connector calls one judgement made, so the decision
// body records what core sent and received.
type callCollector struct {
	mu    sync.Mutex
	calls []connectors.Call
}

// RecordConnectorCall keeps one call. Guards judge in parallel, so the
// collector is safe for concurrent use.
func (c *callCollector) RecordConnectorCall(_ context.Context, call connectors.Call) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls = append(c.calls, call)
}

// take returns the calls collected so far.
func (c *callCollector) take() []connectors.Call {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.calls)
}

// Module judges one organisation's actions.
type Module struct {
	orgID  string
	tools  Tools
	rules  []HardRule
	guards []Guard
	store  recorder
	// queries reads the decisions a guard's last judgement is found in.
	queries *store.Store
	failed  FailureRecorder
	// changeRules decides whether approval goes through a change request.
	changeRules ChangeRules
	// extensions are the guard extensions asked alongside the built-in guards.
	extensions GuardExtensions
	// audit records each extension guard's verdict in the audit trail.
	audit audit.Recorder
	// timeout bounds one guard; zero means guardTimeout.
	timeout time.Duration
	log     *slog.Logger
	now     func() time.Time
}

// UseAudit configures the audit recorder notified of every extension guard
// evaluation, tied to the package digest that answered.
func (m *Module) UseAudit(r audit.Recorder) { m.audit = r }

// UseChangeRules makes the module ask rules whether a held action's approval
// goes through a change request.
func (m *Module) UseChangeRules(r ChangeRules) { m.changeRules = r }

// UseExtensions makes the module ask every running guard extension alongside
// its built-in guards, on each decision.
func (m *Module) UseExtensions(e GuardExtensions) { m.extensions = e }

// NewModule returns the judgement module for orgID, with its hard rules and
// guards. An action that fails is reported to failed.
func NewModule(db *sqlx.DB, log *slog.Logger, orgID string, tools Tools, rules []HardRule, guards []Guard, failed FailureRecorder) *Module {
	s := store.New(db)
	return &Module{orgID: orgID, tools: tools, rules: rules, guards: guards, store: s, queries: s, failed: failed, log: log, now: time.Now}
}

// Assess judges one action and records the decision. Judging the same key
// again returns the recorded decision.
func (m *Module) Assess(ctx context.Context, req Request) (Decision, error) {
	tool, ok := m.tools.Tool(ctx, req.Connector)
	if !ok {
		return Decision{}, fmt.Errorf("%q isn't running", req.Connector)
	}
	calls := &callCollector{}
	ctx = connectors.WithRecorder(ctx, calls)
	res, err := tool.Resolve(ctx, req.Action, req.Input)
	if err != nil {
		return Decision{}, fmt.Errorf("resolve %s %s: %w", req.Connector, req.Action, err)
	}
	a := Action{
		Connector: req.Connector, Installation: tool.Installation(), Name: req.Action, Input: req.Input,
		Digest: connectors.Digest(req.Action, req.Input), Target: res.Target, Effect: res.Effect,
	}
	d := m.decide(withRun(ctx, RunContext{RunID: req.RunID, Key: req.Key, Workflow: req.Workflow, Diagnosis: req.Diagnosis, Evidence: req.Evidence, Overlay: req.Overlay}), a)
	d.ID, d.RunID, d.Key, d.At, d.Dry = uuid.New(), req.RunID, req.Key, m.now().UTC(), req.Dry
	d.Workflow = req.Workflow
	d.Calls = calls.take()
	rec, err := m.record(ctx, d)
	// Verdicts past the compiled guards came from guard extensions; each is
	// recorded in the audit trail tied to the package digest that answered.
	m.auditExtensionEvals(ctx, rec, len(m.guards))
	return rec, err
}

// auditExtensionEvals records one audit event for each extension guard's
// verdict on the decision, with the standing it gave and the package digest
// it came from.
func (m *Module) auditExtensionEvals(ctx context.Context, d Decision, from int) {
	for _, v := range d.Verdicts[from:] {
		outcome := "held"
		switch {
		case v.Failed != "":
			outcome = "failed"
		case v.Ceiling.Runs():
			outcome = "allowed"
		}
		var evalDates []string
		for _, j := range v.Judges {
			if j.EvalDate != "" {
				evalDates = append(evalDates, j.EvalDate)
			}
		}
		audit.Emit(ctx, m.audit, m.log, audit.Event{
			Category:     "extensions",
			Action:       "guard.evaluated",
			ActorID:      string(governance.SystemID),
			ResourceKind: "guard_package",
			ResourceID:   v.Digest,
			Outcome:      outcome,
			Detail: map[string]any{
				"guard": v.Guard, "version": v.Version, "ceiling": v.Ceiling.String(),
				"advisory": v.Advisory, "failed": v.Failed, "eval_dates": evalDates,
				"connector": d.Action.Connector, "action": d.Action.Name, "run_id": d.RunID.String(),
			},
		})
	}
}

// decide runs the hard rules, then every guard in parallel, and folds their
// ceilings: the action runs at the lowest.
func (m *Module) decide(ctx context.Context, a Action) Decision {
	if reason, prohibited := chatProhibition(runFrom(ctx).Workflow, a); prohibited {
		return chatRefusal(a, reason)
	}
	for _, r := range m.rules {
		if by, reason, refused := r.Refuses(ctx, a); refused {
			return Decision{Action: a, Level: Never, RefusedBy: by, Reason: reason, Verdicts: []Verdict{}}
		}
	}
	guards := slices.Clone(m.guards)
	if m.extensions != nil {
		for _, e := range m.extensions.Guards(ctx) {
			guards = append(guards, extensionGuard{e})
		}
	}
	factsRec := &factsRecorder{}
	ctx = context.WithValue(ctx, factsRecorderKey{}, factsRec)
	verdicts := make([]Verdict, len(guards))
	var wg sync.WaitGroup
	for i, g := range guards {
		wg.Go(func() { verdicts[i] = judge(ctx, g, a, m.guardTimeout()) })
	}
	wg.Wait()
	ceilings := []Level{}
	var actionTypeID uuid.UUID
	for _, v := range verdicts {
		if v.ActionTypeID != uuid.Nil {
			actionTypeID = v.ActionTypeID
		}
		if !v.Advisory {
			ceilings = append(ceilings, v.Ceiling)
		}
	}
	level := ProposeAndWait
	if len(ceilings) > 0 {
		level = lowest(ceilings...)
	}
	d := Decision{ActionTypeID: actionTypeID, Action: a, Level: level, Verdicts: verdicts, Facts: factsRec.get()}
	// A change request is a way to approve, so only a held action has one.
	if m.changeRules != nil && level > ActAndTell && level < Never {
		d.ChangeRequestRule, d.ChangeRequest = m.changeRules.Requires(ctx, a, level, verdicts)
	}
	return d
}

// judge asks one guard, turning a failure, a timeout or a missing ceiling
// into propose and wait. A panic is a failure too.
func judge(ctx context.Context, g Guard, a Action, timeout time.Duration) (v Verdict) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	failed := func(why string) Verdict {
		v := Verdict{Guard: g.Name(), Ceiling: ProposeAndWait, Advisory: g.Advisory(), Failed: why}
		if e, ok := g.(identified); ok {
			v.Version, v.Digest = e.Version(), e.Digest()
		}
		return v
	}
	defer func() {
		if r := recover(); r != nil {
			v = failed(fmt.Sprintf("panicked: %v", r))
		}
	}()
	got, err := g.Judge(ctx, a)
	switch {
	case err != nil:
		return failed(err.Error())
	case got.Ceiling < ActQuietly || got.Ceiling > Never:
		return failed("returned no ceiling")
	}
	got.Guard, got.Advisory = g.Name(), g.Advisory()
	if e, ok := g.(identified); ok {
		got.Version, got.Digest = e.Version(), e.Digest()
	}
	return got
}

func (m *Module) guardTimeout() time.Duration {
	if m.timeout > 0 {
		return m.timeout
	}
	return guardTimeout
}

// Execute runs a decided action if its level lets it run and the input is
// exactly the one judged. key is the idempotency key the connector honours.
func (m *Module) Execute(ctx context.Context, d Decision, input jsontext.Value, key string) (string, error) {
	if reason, prohibited := chatProhibition(d.Workflow, d.Action); prohibited {
		return "", fmt.Errorf("%w: %s: %s", ErrRefused, chatProhibitionRule, reason)
	}
	switch {
	case d.Level == Never:
		return "", fmt.Errorf("%w: %s: %s", ErrRefused, d.RefusedBy, d.Reason)
	case !d.Level.Runs():
		return "", fmt.Errorf("%w at %s", ErrHeld, d.Level)
	case connectors.Digest(d.Action.Name, input) != d.Action.Digest:
		return "", ErrAltered
	case d.Dry && !d.Action.Effect.ReadOnly && !d.Action.Target.Disposable:
		return "", ErrDryRun
	}
	return m.invoke(ctx, d, input, key)
}

// invoke runs the judged action. A failure, or an outcome nobody can confirm,
// drops the action type to propose and wait at once, whatever level it ran at.
func (m *Module) invoke(ctx context.Context, d Decision, input jsontext.Value, key string) (string, error) {
	tool, ok := m.tools.Installed(d.Action.Installation.ID.String())
	if !ok {
		return "", fmt.Errorf("%q isn't running", d.Action.Connector)
	}
	calls := &callCollector{}
	ctx = connectors.WithRecorder(ctx, calls)
	out, err := tool.Invoke(ctx, connectors.Invocation{Action: d.Action.Name, Input: input, IdempotencyKey: key, Digest: d.Action.Digest})
	m.keepCalls(ctx, d.ID, calls.take())
	// A shutdown cancels the call without the action having gone wrong, a
	// pending action is still running, and a dry run's failure is not evidence
	// about the action type.
	if err != nil && m.failed != nil && !d.Dry && !errors.Is(err, context.Canceled) && !errors.Is(err, connectors.ErrPending) {
		if ferr := m.failed.Failed(ctx, d.Action.ActionType()); ferr != nil {
			return out, errors.Join(err, fmt.Errorf("tighten action type: %w", ferr))
		}
	}
	return out, err
}

// ActionFailed records that a previously pending action ended in failure or an
// unconfirmed outcome, tightening its action type the same way a synchronous
// failure does.
func (m *Module) ActionFailed(ctx context.Context, d Decision) error {
	if m.failed == nil || d.Dry {
		return nil
	}
	return m.failed.Failed(ctx, d.Action.ActionType())
}

// keepCalls adds the connector calls one invoke made to its decision body, so
// the executed action's request and response sit with the judgement that let
// it run.
func (m *Module) keepCalls(ctx context.Context, id uuid.UUID, calls []connectors.Call) {
	if id == uuid.Nil {
		return
	}
	for _, call := range calls {
		raw, err := json.Marshal(call)
		if err != nil {
			m.log.ErrorContext(ctx, "encode connector call", "decision", id, "error", err)
			continue
		}
		if err := m.store.AppendCall(ctx, m.orgID, id, string(raw)); err != nil {
			m.log.ErrorContext(ctx, "record connector call", "decision", id, "error", err)
		}
	}
}

// Binding names one judged action: the decision, and the digest of the action
// it judged.
type Binding struct {
	DecisionID uuid.UUID `json:"decision_id"`
	Digest     string    `json:"digest"`
}

// Bind is the binding of d's action.
func Bind(d Decision) Binding {
	return Binding{DecisionID: d.ID, Digest: d.Action.Digest}
}

// Approval is a person's permission to run judged actions given in one act: an
// action, or a sequence approved together. It names each decision and its
// action's digest, so it covers those actions and nothing else, and it says
// who gave it and when.
type Approval struct {
	// Bindings are the actions the person approved, in the order they run.
	Bindings []Binding `json:"bindings"`
	By       string    `json:"by"`
	// ByID is the approver's immutable identity ID; By holds their display name.
	ByID string    `json:"by_id,omitzero"`
	At   time.Time `json:"at"`
}

// Covers reports whether the approval was given for d's action.
func (a Approval) Covers(d Decision) bool {
	return slices.Contains(a.Bindings, Bind(d))
}

// ExecuteApproved runs an action a person approved. A refusal still refuses,
// and an approval that names another decision or another action runs nothing.
// The action that runs is the one judged, whatever input comes with it.
func (m *Module) ExecuteApproved(ctx context.Context, d Decision, a Approval, input jsontext.Value, key string) (string, error) {
	if reason, prohibited := chatProhibition(d.Workflow, d.Action); prohibited {
		return "", fmt.Errorf("%w: %s: %s", ErrRefused, chatProhibitionRule, reason)
	}
	switch {
	case d.Level == Never:
		return "", fmt.Errorf("%w: %s: %s", ErrRefused, d.RefusedBy, d.Reason)
	case !a.Covers(d):
		return "", fmt.Errorf("%w: the approval names another action", ErrUnapproved)
	case connectors.Digest(d.Action.Name, input) != d.Action.Digest:
		return "", ErrAltered
	case d.Dry && !d.Action.Effect.ReadOnly && !d.Action.Target.Disposable:
		return "", ErrDryRun
	}
	return m.invoke(ctx, d, input, key)
}

// ForRun returns a run's decisions in the order they were made.
func (m *Module) ForRun(ctx context.Context, runID uuid.UUID) ([]Decision, error) {
	rows, err := m.store.ForRun(ctx, m.orgID, runID)
	if err != nil {
		return nil, err
	}
	out := make([]Decision, 0, len(rows))
	for _, r := range rows {
		var d Decision
		if err := json.Unmarshal(r.Body, &d); err != nil {
			return nil, fmt.Errorf("decision %s: %w", r.ID, err)
		}
		d.ActionTypeID = r.ActionTypeID
		out = append(out, d)
	}
	return out, nil
}

func (m *Module) record(ctx context.Context, d Decision) (Decision, error) {
	c := d.Action.ActionType()
	// Ensure the action type row exists even when the precedent guard did not
	// run (for instance a hard-rule refusal or a test module without precedent).
	if d.ActionTypeID == uuid.Nil {
		actionType, err := m.store.EnsureActionType(ctx, store.ActionType{
			ID: uuid.New(), OrgID: m.orgID, Connector: c.Connector, Action: c.Action,
			TargetKind: c.TargetKind, Environment: c.Environment,
			ReadOnly: d.Action.Effect.ReadOnly, Level: DefaultLevel(d.Action.Effect.ReadOnly).String(),
		})
		if err != nil {
			return Decision{}, err
		}
		d.ActionTypeID = actionType.ID
	}
	body, err := json.Marshal(d)
	if err != nil {
		return Decision{}, fmt.Errorf("encode decision: %w", err)
	}
	row, err := m.store.Record(ctx, store.Decision{
		ID: d.ID, OrgID: m.orgID, RunID: d.RunID, Key: d.Key, ActionTypeID: d.ActionTypeID,
		Connector: c.Connector, Action: c.Action, TargetKind: c.TargetKind, Environment: c.Environment,
		InstallationID: d.Action.Installation.ID, InstallationScope: d.Action.Installation.Scope,
		Level: d.Level.String(), Dry: d.Dry, Body: body,
	})
	if err != nil {
		return Decision{}, err
	}
	if row.ID == d.ID {
		return d, nil
	}
	var kept Decision
	if err := json.Unmarshal(row.Body, &kept); err != nil {
		return Decision{}, fmt.Errorf("decision %s: %w", row.ID, err)
	}
	kept.ActionTypeID = row.ActionTypeID
	return kept, nil
}
