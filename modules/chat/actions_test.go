package chat

import (
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/judgement"
)

// stateStore keeps one action and applies Move's guarded state change.
type stateStore struct {
	*fakeStore
	action store.Action
}

func (s *stateStore) Open(context.Context) ([]store.Action, error) {
	return []store.Action{s.action}, nil
}

func (s *stateStore) Move(_ context.Context, _ uuid.UUID, from, to, result string) (bool, error) {
	if s.action.State != from {
		return false, nil
	}
	s.action.State, s.action.Result = to, result
	return true, nil
}

// heldJudge judges every action as held for approval, and counts the runs.
type heldJudge struct {
	Judge
	ran int
}

func (j *heldJudge) Assess(_ context.Context, req judgement.Request) (judgement.Decision, error) {
	return judgement.Decision{
		Key: req.Key, RunID: req.RunID, Level: judgement.Escalate,
		Action: judgement.Action{
			Connector: req.Connector, Name: req.Action, Input: req.Input,
			Target: connectors.Target{Kind: "mailbox", ID: "inbox"},
		},
	}, nil
}

func (j *heldJudge) ExecuteApproved(context.Context, judgement.Decision, judgement.Approval, jsontext.Value, string) (string, error) {
	j.ran++
	return "ran", nil
}

// acceptApprover fails Accept while down is set.
type acceptApprover struct {
	fakeApprover
	down bool
}

func (a *acceptApprover) Accept(context.Context, uuid.UUID) error {
	if a.down {
		return errors.New("approvals are unavailable")
	}
	return nil
}

type quietNotifier struct{}

func (quietNotifier) Notify(context.Context, deliveries.Notification) error { return nil }

// TestFailedAcceptLeavesActionApproved guards against recording an approved
// action as started before Accept succeeded: after a failed Accept the next
// sweep must retry it, not settle it as unknown ("started before a restart").
func TestFailedAcceptLeavesActionApproved(t *testing.T) {
	fs := &fakeStore{sessions: map[uuid.UUID]store.Session{}, turns: map[uuid.UUID]store.Turn{}, events: map[uuid.UUID][]store.Event{}}
	judge := &heldJudge{}
	m, d, session := taintDeps(t, fs, trustBox{}, &taintJudge{})
	approver := &acceptApprover{down: true}
	d.Judge, d.Approver, d.Notifier = judge, approver, quietNotifier{}

	turn := store.Turn{ID: uuid.New(), SessionID: session, Owner: alice}
	held := judgement.Decision{
		Key: "k", Level: judgement.Escalate,
		Action: judgement.Action{Connector: "mail", Name: "send", Input: jsontext.Value(`{"to":"a"}`), Target: connectors.Target{Kind: "mailbox", ID: "inbox"}},
	}
	decision, _ := json.Marshal(held)
	id, request := uuid.New(), uuid.New()
	binding := bindingFor("default", id, request, turn, held, []string{alice}, time.Now().Add(time.Hour))
	rawBinding, _ := json.Marshal(binding)
	digest, err := binding.Digest()
	if err != nil {
		t.Fatal(err)
	}
	answer, _ := json.Marshal(approvals.Answer{RequestID: request, Approved: true, By: alice})
	ss := &stateStore{fakeStore: fs, action: store.Action{
		ID: id, TurnID: turn.ID, Owner: alice, Key: "k", Decision: decision, RequestID: request,
		State: actionApproved, Answer: answer, Binding: rawBinding, BindingDigest: digest,
	}}
	m.store = ss
	m.Use(d)
	m.hub = hub.New()
	m.log = slog.New(slog.DiscardHandler)

	m.settleActions(t.Context())
	if ss.action.State != actionApproved || judge.ran != 0 {
		t.Fatalf("after a failed accept: state %q, ran %d; want approved, 0", ss.action.State, judge.ran)
	}
	m.settleActions(t.Context())
	if ss.action.State != actionApproved {
		t.Fatalf("next sweep moved a never-started action to %q", ss.action.State)
	}

	approver.down = false
	m.settleActions(t.Context())
	if ss.action.State != actionSucceeded || judge.ran != 1 {
		t.Fatalf("after accept recovered: state %q, ran %d; want succeeded, 1", ss.action.State, judge.ran)
	}
}

// openFails is a store whose held actions can't be read.
type openFails struct{ *stateStore }

func (openFails) Open(context.Context) ([]store.Action, error) {
	return nil, errors.New("the database is down")
}

// TestSweepWaitsOnTheNextDeadline guards the work loop's schedule (#142): a held
// action that is not yet due is left alone and the sweep reports how long until
// it is, so an idle instance sleeps on the deadline instead of polling, and a
// step that failed asks for a retry rather than the fallback.
func TestSweepWaitsOnTheNextDeadline(t *testing.T) {
	fs := &fakeStore{sessions: map[uuid.UUID]store.Session{}, turns: map[uuid.UUID]store.Turn{}, events: map[uuid.UUID][]store.Event{}}
	m, d, _ := taintDeps(t, fs, trustBox{}, &taintJudge{})
	m.Use(d)

	ss := &stateStore{fakeStore: fs, action: store.Action{ID: uuid.New(), State: actionWaiting, StepDue: time.Now().Add(time.Minute)}}
	m.store = ss
	due, failed := m.settleActions(t.Context())
	if failed {
		t.Fatal("an action due in a minute was reported as a failed step")
	}
	if due <= 0 || due > time.Minute {
		t.Fatalf("due = %v, want the action's deadline within a minute", due)
	}

	m.store = openFails{ss}
	if _, failed := m.settleActions(t.Context()); !failed {
		t.Fatal("a store that couldn't be read didn't ask for a retry")
	}
}
