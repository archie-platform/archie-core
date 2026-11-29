package runs

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/runs/internal/store"
)

// TestAfterApprovalDiscardsAnApprovalThatNoLongerMatchesTheAction checks that
// a changed target, changed observed target facts, changed effect, or stricter
// verdict invalidates the approval.
func TestAfterApprovalDiscardsAnApprovalThatNoLongerMatchesTheAction(t *testing.T) {
	decided := func(level judgement.Level, mutate func(*judgement.Decision)) judgement.Decision {
		facts := judgement.ObservedFacts{Count: 1, DataClass: "temp", Owner: "alice", OwnerIdentity: "servicenow:alice"}
		d := judgement.Decision{
			Level: level,
			Action: judgement.Action{
				Target: connectors.Target{Kind: "service", ID: "api", Environment: "prod"},
				Effect: connectors.Effect{Summary: "restart"},
			},
			Facts: &facts,
		}
		if mutate != nil {
			mutate(&d)
		}
		return d
	}
	approved := decided(judgement.ProposeAndWait, nil)
	tests := []struct {
		name  string
		fresh judgement.Decision
		want  afterwards
	}{
		{name: "an unchanged action uses the existing approval", fresh: decided(judgement.ProposeAndWait, nil), want: runApproval},
		{name: "a stricter verdict requires new approval", fresh: decided(judgement.Escalate, nil), want: reaskPerson},
		{name: "a changed target requires new approval", fresh: decided(judgement.ProposeAndWait, func(d *judgement.Decision) {
			d.Action.Target.ID = "db"
		}), want: reaskPerson},
		{name: "a changed environment requires new approval", fresh: decided(judgement.ProposeAndWait, func(d *judgement.Decision) {
			d.Action.Target.Environment = "staging"
		}), want: reaskPerson},
		{name: "a changed target owner with identical Resolve target requires new approval", fresh: decided(judgement.ProposeAndWait, func(d *judgement.Decision) {
			f := *d.Facts
			f.Owner, f.OwnerIdentity = "bob", "servicenow:bob"
			d.Facts = &f
		}), want: reaskPerson},
		{name: "a changed target data class with identical Resolve target requires new approval", fresh: decided(judgement.ProposeAndWait, func(d *judgement.Decision) {
			f := *d.Facts
			f.DataClass = "customer"
			d.Facts = &f
		}), want: reaskPerson},
		{name: "a changed target count with identical Resolve target requires new approval", fresh: decided(judgement.ProposeAndWait, func(d *judgement.Decision) {
			f := *d.Facts
			f.Count = 4
			d.Facts = &f
		}), want: reaskPerson},
		{name: "a changed effect requires new approval", fresh: decided(judgement.ProposeAndWait, func(d *judgement.Decision) {
			d.Action.Effect.Summary = "delete"
		}), want: reaskPerson},
		{name: "a refusal discards the approval", fresh: decided(judgement.Never, nil), want: refuseAction},
		{name: "a verdict that lets it run needs no approval", fresh: decided(judgement.ActAndTell, nil), want: runFresh},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, why := afterApproval(approved, tt.fresh)
			if got != tt.want {
				t.Fatalf("afterApproval = %v (%s), want %v", got, why, tt.want)
			}
			if (got == reaskPerson || got == refuseAction) && why == "" {
				t.Fatal("a discarded approval gives no reason")
			}
		})
	}
}

// signalAfter is a worker store whose answer arrives once the run has waited
// that many times, as when a person answers during a later escalation step.
type signalAfter struct {
	fakeWork
	waits   int
	arrives int
}

func (s *signalAfter) Signalled(context.Context, uuid.UUID, string) (jsontext.Value, bool, error) {
	s.waits++
	if s.arrives > 0 && s.waits >= s.arrives {
		return jsontext.Value(`{"approved":true,"by":"Second"}`), true, nil
	}
	return nil, false, nil
}

// escalations records what the run asked of approvals.
type escalations struct {
	steps   []int
	expired int
	// stored is an answer approvals recorded without the run's signal arriving.
	stored *approvals.Answer
}

func (e *escalations) Ask(context.Context, uuid.UUID, string, []judgement.Decision, []governance.PathStep) (approvals.Request, error) {
	return approvals.Request{}, nil
}

func (e *escalations) Escalate(_ context.Context, _ uuid.UUID, step int, _ governance.PathStep) error {
	e.steps = append(e.steps, step)
	return nil
}

func (e *escalations) Expire(context.Context, uuid.UUID) error {
	if e.stored == nil {
		e.expired++
	}
	return nil
}

func (e *escalations) Answered(context.Context, uuid.UUID) (approvals.Answer, bool, error) {
	if e.stored == nil {
		return approvals.Answer{}, false, nil
	}
	return *e.stored, true, nil
}

func (e *escalations) Accept(context.Context, uuid.UUID) error { return nil }

func (e *escalations) Discard(context.Context, uuid.UUID, string) error { return nil }

// TestWaitThroughPathMovesOnAtEachDeadlineAndExpiresAtTheEnd guards the timed
// escalation path: an unanswered request passes to each next step in order,
// the last step's expiry settles it as expired with nothing acted on, and an
// answer at any step stops the escalation there. An answer that approvals
// recorded but could not signal to the run is read from approvals, so it is
// never lost to an expiry.
func TestWaitThroughPathMovesOnAtEachDeadlineAndExpiresAtTheEnd(t *testing.T) {
	// A zero deadline has passed by the time it is waited on.
	step := func(person string) governance.PathStep { return governance.PathStep{Account: person} }
	tests := []struct {
		name         string
		path         []governance.PathStep
		arrives      int
		stored       *approvals.Answer
		wantSteps    []int
		wantExpired  int
		wantAnswered bool
	}{
		{name: "one step with no answer expires without escalating", path: []governance.PathStep{step("a")}, wantExpired: 1},
		{name: "every step runs out and then the request expires", path: []governance.PathStep{step("a"), step("b"), step("c")}, wantSteps: []int{1, 2}, wantExpired: 1},
		{name: "an answer at the second step stops the escalation", path: []governance.PathStep{step("a"), step("b"), step("c")}, arrives: 2, wantSteps: []int{1}, wantAnswered: true},
		{name: "an answer recorded but never signalled is used instead of expiring", path: []governance.PathStep{step("a"), step("b")}, stored: &approvals.Answer{Approved: true, By: "Alice"}, wantAnswered: true},
		{name: "an answer at the first step prevents escalation", path: []governance.PathStep{step("a"), step("b")}, arrives: 1, wantAnswered: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			work := &signalAfter{arrives: tt.arrives}
			rc := newContext(context.Background(), work, store.Run{ID: uuid.New()}, uuid.New(), nil)
			ask := &escalations{stored: tt.stored}
			answer, expired, err := waitThroughPath(rc, ask, "k", approvals.Request{ID: uuid.New()}, tt.path)
			if err != nil {
				t.Fatalf("waitThroughPath: %v", err)
			}
			if !slices.Equal(ask.steps, tt.wantSteps) || ask.expired != tt.wantExpired {
				t.Fatalf("escalated %v and expired %d times, want %v and %d", ask.steps, ask.expired, tt.wantSteps, tt.wantExpired)
			}
			if expired != (tt.wantExpired > 0) || answer.Approved != tt.wantAnswered {
				t.Fatalf("expired = %v, approved = %v", expired, answer.Approved)
			}
		})
	}
}

// TestCapPathToDeadlineAndExpiry guards the event-relative deadline contract
// ("within X of this event"): an escalation path is capped to the remaining
// budget until the event deadline so escalation and expiry cannot overshoot it.
func TestCapPathToDeadlineAndExpiry(t *testing.T) {
	path := []governance.PathStep{
		{Account: "a", DeadlineMS: (10 * time.Minute).Milliseconds()},
		{Account: "b", DeadlineMS: (10 * time.Minute).Milliseconds()},
	}
	capped := capPathToDeadline(path, 6*time.Minute)
	if capped[0].Deadline() != 6*time.Minute || capped[1].Deadline() != 0 {
		t.Fatalf("capped deadlines = [%v, %v], want [6m, 0s]", capped[0].Deadline(), capped[1].Deadline())
	}
	zeroed := capPathToDeadline(path, -time.Second)
	work := &signalAfter{}
	rc := newContext(context.Background(), work, store.Run{ID: uuid.New()}, uuid.New(), nil)
	ask := &escalations{}
	_, expired, err := waitThroughPath(rc, ask, "k", approvals.Request{ID: uuid.New()}, zeroed)
	if err != nil {
		t.Fatalf("waitThroughPath: %v", err)
	}
	if !expired || len(ask.steps) != 1 || ask.expired != 1 {
		t.Fatalf("got expired=%v steps=%v expiredCount=%d, want true [1] 1", expired, ask.steps, ask.expired)
	}
}

// scriptedFacts returns each entry in turn for consecutive Impact guard lookups.
type scriptedFacts struct {
	calls int
	seq   []judgement.TargetFacts
}

func (s *scriptedFacts) Facts(context.Context, connectors.Target) (judgement.TargetFacts, error) {
	idx := min(s.calls, len(s.seq)-1)
	s.calls++
	return s.seq[idx], nil
}

// factsJudge looks up scripted CMDB target facts on every Assess call while
// keeping Resolve's connectors.Target unchanged, so tests exercise target-change
// detection on CMDB facts (owner, data class, target count).
type factsJudge struct {
	facts    *scriptedFacts
	target   connectors.Target
	effect   connectors.Effect
	executed []string
}

func (j *factsJudge) Assess(ctx context.Context, req judgement.Request) (judgement.Decision, error) {
	action := judgement.Action{
		Connector: req.Connector, Name: req.Action, Input: req.Input,
		Digest: connectors.Digest(req.Action, req.Input),
		Target: j.target, Effect: j.effect,
	}
	f, err := j.facts.Facts(ctx, j.target)
	if err != nil {
		return judgement.Decision{}, err
	}
	observed := judgement.ObservedFacts{
		Count: f.Count, DataClass: f.DataClass, Owner: f.Owner, OwnerIdentity: f.OwnerIdentity,
	}
	return judgement.Decision{
		ID: uuid.New(), Key: req.Key, ActionTypeID: uuid.New(),
		Action: action, Level: judgement.ProposeAndWait, Facts: &observed,
		Verdicts: []judgement.Verdict{{Guard: "impact", Ceiling: judgement.ProposeAndWait, Owner: f.Owner}},
	}, nil
}

func (j *factsJudge) Execute(_ context.Context, d judgement.Decision, _ jsontext.Value, _ string) (string, error) {
	j.executed = append(j.executed, "unattended:"+d.Action.Name)
	return "ok", nil
}

func (j *factsJudge) ExecuteApproved(_ context.Context, d judgement.Decision, a judgement.Approval, _ jsontext.Value, _ string) (string, error) {
	if !a.Covers(d) {
		return "", judgement.ErrUnapproved
	}
	j.executed = append(j.executed, a.ByID+":"+d.Action.Name)
	return "ok", nil
}

func (j *factsJudge) ForRun(context.Context, uuid.UUID) ([]judgement.Decision, error) {
	return nil, nil
}

type ownerPathSettings struct {
	onePersonPath
	delegate governance.PathStep
}

func (s ownerPathSettings) EscalationPath(_ context.Context, owner string, _ bool) ([]governance.PathStep, error) {
	path := []governance.PathStep{{Account: owner, Name: owner}}
	if s.delegate.Account != "" && s.delegate.Account != owner {
		path = append(path, s.delegate)
	}
	return path, nil
}

// routingApprover records each approval lifecycle event with the targeted
// approver ID so end-to-end run tests verify prompts, escalations, expiry
// reports, discards, and accepts.
type routingApprover struct {
	approverByReq map[uuid.UUID]string
	events        []string
	accepted      []uuid.UUID
	discarded     []uuid.UUID
}

func (a *routingApprover) Ask(_ context.Context, _ uuid.UUID, _ string, ds []judgement.Decision, path []governance.PathStep) (approvals.Request, error) {
	if a.approverByReq == nil {
		a.approverByReq = map[uuid.UUID]string{}
	}
	id := uuid.New()
	target := path[0].Account
	a.approverByReq[id] = target
	a.events = append(a.events, "ask:"+target)
	return approvals.Request{ID: id, State: approvals.StatePending, Decision: ds[0], ApproverID: target}, nil
}

func (a *routingApprover) Escalate(_ context.Context, id uuid.UUID, step int, to governance.PathStep) error {
	a.approverByReq[id] = to.Account
	a.events = append(a.events, "escalate:"+strconv.Itoa(step)+":"+to.Account)
	return nil
}

func (a *routingApprover) Expire(_ context.Context, id uuid.UUID) error {
	a.events = append(a.events, "expire:"+a.approverByReq[id])
	return nil
}

func (a *routingApprover) Answered(context.Context, uuid.UUID) (approvals.Answer, bool, error) {
	return approvals.Answer{}, false, nil
}

func (a *routingApprover) Accept(_ context.Context, id uuid.UUID) error {
	a.accepted = append(a.accepted, id)
	a.events = append(a.events, "accept:"+a.approverByReq[id])
	return nil
}

func (a *routingApprover) Discard(_ context.Context, id uuid.UUID, _ string) error {
	a.discarded = append(a.discarded, id)
	a.events = append(a.events, "discard:"+a.approverByReq[id])
	return nil
}

// roundSignals answers each distinct approval wait key in order with the next
// configured answer, or leaves it unanswered when the slice is empty.
type roundSignals struct {
	fakeWork
	answers []approvals.Answer
	byKey   map[string]int
}

func (s *roundSignals) Signalled(_ context.Context, _ uuid.UUID, key string) (jsontext.Value, bool, error) {
	if len(s.answers) == 0 {
		return nil, false, nil
	}
	if s.byKey == nil {
		s.byKey = map[string]int{}
	}
	idx, ok := s.byKey[key]
	if !ok {
		idx = len(s.byKey)
		s.byKey[key] = idx
	}
	if idx >= len(s.answers) {
		return nil, false, nil
	}
	raw, err := json.Marshal(s.answers[idx])
	return raw, true, err
}

// TestEndToEndEscalationExpiryAndTargetChangeChecks guards the two end-to-end
// approval lifecycle checks:
//  1. Escalation expiry: an unanswered request asks the owner, escalates to the
//     delegate, expires with the expiry report addressed to the final targeted
//     approver, and executes nothing.
//  2. Target-change detection beyond Resolve: when CMDB target facts (owner and
//     data class) change after approval while Resolve's target stays identical,
//     reassessment discards the first approval without counting it, re-asks the
//     new owner, and runs the action once only after the new owner approves.
func TestEndToEndEscalationExpiryAndTargetChangeChecks(t *testing.T) {
	t.Run("escalation expiry addresses owner, escalates to delegate, expires without acting", func(t *testing.T) {
		facts := &scriptedFacts{seq: []judgement.TargetFacts{
			{Count: 1, DataClass: "temp", Owner: "alice", OwnerIdentity: "servicenow:alice"},
		}}
		judge := &factsJudge{
			facts:  facts,
			target: connectors.Target{Kind: "host", ID: "web-1", Environment: "staging"},
			effect: connectors.Effect{Reversibility: connectors.Irreversible, Summary: "clean temp"},
		}
		initial, err := judge.Assess(t.Context(), judgement.Request{
			Key: "act:1", Connector: "host", Action: "clean", Input: jsontext.Value(`{"path":"/tmp"}`),
		})
		if err != nil {
			t.Fatalf("initial Assess: %v", err)
		}
		ask := &routingApprover{}
		settings := ownerPathSettings{delegate: governance.PathStep{Account: "bob", Name: "Bob"}}
		rc := newContext(t.Context(), &roundSignals{}, store.Run{ID: uuid.New()}, uuid.New(), nil)

		out, err := settleOne(rc, judge, ask, settings, initial)
		if err != nil {
			t.Fatalf("settleOne: %v", err)
		}
		if out.State != approvals.StateExpired {
			t.Fatalf("outcome state = %q, want %q", out.State, approvals.StateExpired)
		}
		if len(judge.executed) != 0 {
			t.Fatalf("executed = %q, want no execution on expiry", judge.executed)
		}
		if len(ask.accepted) != 0 {
			t.Fatalf("accepted = %d, want 0", len(ask.accepted))
		}
		wantEvents := []string{"ask:alice", "escalate:1:bob", "expire:bob"}
		if !slices.Equal(ask.events, wantEvents) {
			t.Fatalf("events = %q, want %q", ask.events, wantEvents)
		}
	})

	t.Run("CMDB target-facts change discards first approval and re-routes to the new owner", func(t *testing.T) {
		facts := &scriptedFacts{seq: []judgement.TargetFacts{
			{Count: 1, DataClass: "temp", Owner: "alice", OwnerIdentity: "servicenow:alice"},
			// Before execution, ownership and data class change while Resolve target stays web-1/staging.
			{Count: 1, DataClass: "customer", Owner: "bob", OwnerIdentity: "servicenow:bob"},
			// Reassessment after Bob approves sees the same updated facts.
			{Count: 1, DataClass: "customer", Owner: "bob", OwnerIdentity: "servicenow:bob"},
		}}
		judge := &factsJudge{
			facts:  facts,
			target: connectors.Target{Kind: "host", ID: "web-1", Environment: "staging"},
			effect: connectors.Effect{Reversibility: connectors.Irreversible, Summary: "clean temp"},
		}
		initial, err := judge.Assess(t.Context(), judgement.Request{
			Key: "act:1", Connector: "host", Action: "clean", Input: jsontext.Value(`{"path":"/tmp"}`),
		})
		if err != nil {
			t.Fatalf("initial Assess: %v", err)
		}
		ask := &routingApprover{}
		work := &roundSignals{answers: []approvals.Answer{
			{Approved: true, By: "Alice", ByID: "alice", Via: "telegram"},
			{Approved: true, By: "Bob", ByID: "bob", Via: "slack"},
		}}
		rc := newContext(t.Context(), work, store.Run{ID: uuid.New()}, uuid.New(), nil)

		out, err := settleOne(rc, judge, ask, ownerPathSettings{}, initial)
		if err != nil {
			t.Fatalf("settleOne: %v", err)
		}
		if out.State != approvals.StateApproved || out.By != "Bob" {
			t.Fatalf("outcome = %+v, want approved by Bob", out)
		}
		if len(ask.discarded) != 1 {
			t.Fatalf("discarded = %d, want 1 (Alice's stale approval)", len(ask.discarded))
		}
		if len(ask.accepted) != 1 || ask.accepted[0] == ask.discarded[0] {
			t.Fatalf("accepted = %v, discarded = %v; want only Bob's approval counted", ask.accepted, ask.discarded)
		}
		if !slices.Equal(judge.executed, []string{"bob:clean"}) {
			t.Fatalf("executed = %q, want [bob:clean]", judge.executed)
		}
		wantEvents := []string{"ask:alice", "discard:alice", "ask:bob", "accept:bob"}
		if !slices.Equal(ask.events, wantEvents) {
			t.Fatalf("events = %q, want %q", ask.events, wantEvents)
		}
	})
}
