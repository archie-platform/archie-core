package approvals

import (
	"context"
	"database/sql"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/approvals/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
)

type memoryRequestStore struct {
	byID  map[uuid.UUID]store.Request
	byKey map[string]uuid.UUID
}

func newMemoryRequestStore() *memoryRequestStore {
	return &memoryRequestStore{
		byID:  map[uuid.UUID]store.Request{},
		byKey: map[string]uuid.UUID{},
	}
}

func (s *memoryRequestStore) Put(_ context.Context, r store.Request) (store.Request, error) {
	k := r.OrgID + "\x00" + r.RunID.String() + "\x00" + r.Key
	if id, ok := s.byKey[k]; ok {
		return s.byID[id], nil
	}
	s.byKey[k] = r.ID
	s.byID[r.ID] = r
	return r, nil
}

func (s *memoryRequestStore) ByID(_ context.Context, _ string, id uuid.UUID) (store.Request, error) {
	r, ok := s.byID[id]
	if !ok {
		return store.Request{}, ErrNotFound
	}
	return r, nil
}

func (s *memoryRequestStore) Answer(_ context.Context, _ string, id uuid.UUID, state, by, byID, via string, at time.Time) (store.Request, error) {
	r, ok := s.byID[id]
	if !ok {
		return store.Request{}, ErrNotFound
	}
	if r.State != StatePending {
		return r, nil
	}
	r.State = state
	r.AnsweredAt = sql.NullTime{Time: at, Valid: true}
	r.AnsweredBy = sql.NullString{String: by, Valid: by != ""}
	r.AnsweredByID = sql.NullString{String: byID, Valid: byID != ""}
	r.AnsweredVia = sql.NullString{String: via, Valid: via != ""}
	s.byID[id] = r
	return r, nil
}

func (s *memoryRequestStore) Escalate(_ context.Context, _ string, id uuid.UUID, step int, until time.Time, approverID string) (store.Request, bool, error) {
	r, ok := s.byID[id]
	if !ok || r.State != StatePending || r.Step >= step {
		return store.Request{}, false, nil
	}
	r.Step = step
	r.StepDeadline = sql.NullTime{Time: until, Valid: true}
	r.ApproverID = approverID
	s.byID[id] = r
	return r, true, nil
}

func (s *memoryRequestStore) Discard(_ context.Context, _ string, id uuid.UUID, because string) (store.Request, bool, error) {
	r, ok := s.byID[id]
	if !ok || r.State != StateApproved || r.Counted {
		return store.Request{}, false, nil
	}
	r.State = StateDiscarded
	r.DiscardedBecause = sql.NullString{String: because, Valid: true}
	s.byID[id] = r
	return r, true, nil
}

func (s *memoryRequestStore) Count(_ context.Context, _ string, id uuid.UUID) (store.Request, bool, error) {
	r, ok := s.byID[id]
	if !ok || r.State != StateApproved || r.Counted || r.Kind != KindAction {
		return store.Request{}, false, nil
	}
	r.Counted = true
	s.byID[id] = r
	return r, true, nil
}

type recordedDelivery struct {
	method      string
	recipientID string
	key         string
	title       string
	requestID   uuid.UUID
}

type spyDelivery struct {
	sent []recordedDelivery
}

func (d *spyDelivery) Ask(_ context.Context, a deliveries.ApprovalRequest) error {
	d.sent = append(d.sent, recordedDelivery{
		method: "ask", recipientID: a.RecipientID, key: a.Key, title: a.Title, requestID: a.RequestID,
	})
	return nil
}

func (d *spyDelivery) Told(_ context.Context, a deliveries.ApprovalRequest, _ string) error {
	d.sent = append(d.sent, recordedDelivery{
		method: "told", recipientID: a.RecipientID, key: a.Key, title: a.Title, requestID: a.RequestID,
	})
	return nil
}

func (d *spyDelivery) Notify(_ context.Context, n deliveries.Notification) error {
	d.sent = append(d.sent, recordedDelivery{
		method: "notify", recipientID: n.RecipientID, key: n.Key, title: n.Title,
	})
	return nil
}

type spyChanges struct {
	opened    []uuid.UUID
	withdrawn []string
}

func (c *spyChanges) Open(_ context.Context, r Request) error {
	c.opened = append(c.opened, r.ID)
	return nil
}

func (c *spyChanges) Withdraw(_ context.Context, r Request) error {
	c.withdrawn = append(c.withdrawn, r.State+":"+r.ID.String())
	return nil
}

// TestApprovalsAddressPromptsEscalationsAndExpiryToTargetApprover guards that
// Ask addresses path[0].Account, Escalate sends an actionable escalated prompt
// addressed to the next approver (or a notice for change requests) and updates
// approver_id, Expire routes the expiry report to the targeted approver, and
// an empty approver path leaves RecipientID empty for broadcast.
func TestApprovalsAddressPromptsEscalationsAndExpiryToTargetApprover(t *testing.T) {
	decision := func(cr bool) judgement.Decision {
		return judgement.Decision{
			ID: uuid.New(), ActionTypeID: uuid.New(), Key: "step:1",
			Level: judgement.ProposeAndWait, ChangeRequest: cr,
			Action: judgement.Action{
				Connector: "host", Name: "restart", Digest: "dig-1",
				Installation: connectors.Installation{ID: uuid.New(), Scope: connectors.ScopeInstance},
				Target:       connectors.Target{Kind: "host", ID: "web-1", Environment: "staging"},
			},
		}
	}

	t.Run("channel approval routes ask, escalation prompt, and expiry report to each targeted approver", func(t *testing.T) {
		st := newMemoryRequestStore()
		tell := &spyDelivery{}
		m := &Module{
			orgID: "default", requests: st, tell: tell,
			log: slog.New(slog.DiscardHandler), now: time.Now,
		}
		path := []governance.PathStep{
			{Account: "alice", Name: "Alice", DeadlineMS: time.Minute.Milliseconds()},
			{Account: "bob", Name: "Bob", DeadlineMS: time.Minute.Milliseconds()},
		}
		req, err := m.Ask(t.Context(), uuid.New(), "approval:k1", []judgement.Decision{decision(false)}, path)
		if err != nil {
			t.Fatalf("Ask: %v", err)
		}
		if req.ApproverID != "alice" {
			t.Fatalf("req.ApproverID = %q, want alice", req.ApproverID)
		}
		if err := m.Escalate(t.Context(), req.ID, 1, path[1]); err != nil {
			t.Fatalf("Escalate: %v", err)
		}
		if got := st.byID[req.ID].ApproverID; got != "bob" {
			t.Fatalf("stored ApproverID after escalate = %q, want bob", got)
		}
		if err := m.Expire(t.Context(), req.ID); err != nil {
			t.Fatalf("Expire: %v", err)
		}
		want := []string{
			"ask:alice",
			"ask:bob",
			"told:bob",
			"notify:bob",
		}
		var got []string
		for _, d := range tell.sent {
			got = append(got, d.method+":"+d.recipientID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("deliveries = %q, want %q", got, want)
		}
		if tell.sent[1].requestID != req.ID || !strings.HasPrefix(tell.sent[1].title, "Approval escalated:") {
			t.Fatalf("escalated prompt = %+v, want request_id %s and escalated title", tell.sent[1], req.ID)
		}
		if !strings.HasPrefix(tell.sent[3].title, "Approval timed out:") {
			t.Fatalf("expiry report = %+v, want timed out title", tell.sent[3])
		}
	})

	t.Run("unaddressed escalation path broadcasts with empty recipient", func(t *testing.T) {
		st := newMemoryRequestStore()
		tell := &spyDelivery{}
		m := &Module{
			orgID: "default", requests: st, tell: tell,
			log: slog.New(slog.DiscardHandler), now: time.Now,
		}
		path := []governance.PathStep{{DeadlineMS: time.Minute.Milliseconds()}}
		req, err := m.Ask(t.Context(), uuid.New(), "approval:k2", []judgement.Decision{decision(false)}, path)
		if err != nil {
			t.Fatalf("Ask: %v", err)
		}
		if err := m.Expire(t.Context(), req.ID); err != nil {
			t.Fatalf("Expire: %v", err)
		}
		for _, d := range tell.sent {
			if d.recipientID != "" {
				t.Fatalf("unaddressed delivery carried recipient %q", d.recipientID)
			}
		}
	})

	t.Run("change-request escalation sends addressed notice and discard withdraws change request", func(t *testing.T) {
		st := newMemoryRequestStore()
		tell := &spyDelivery{}
		changes := &spyChanges{}
		m := &Module{
			orgID: "default", requests: st, tell: tell, changes: changes,
			log: slog.New(slog.DiscardHandler), now: time.Now,
		}
		path := []governance.PathStep{
			{Account: "alice", Name: "Alice", DeadlineMS: time.Minute.Milliseconds()},
			{Account: "bob", Name: "Bob", DeadlineMS: time.Minute.Milliseconds()},
		}
		req, err := m.Ask(t.Context(), uuid.New(), "approval:k3", []judgement.Decision{decision(true)}, path)
		if err != nil {
			t.Fatalf("Ask: %v", err)
		}
		if len(changes.opened) != 1 || len(tell.sent) != 0 {
			t.Fatalf("change-request Ask opened=%d sent=%d, want 1 and 0", len(changes.opened), len(tell.sent))
		}
		if err := m.Escalate(t.Context(), req.ID, 1, path[1]); err != nil {
			t.Fatalf("Escalate: %v", err)
		}
		if len(tell.sent) != 1 || tell.sent[0].method != "notify" || tell.sent[0].recipientID != "bob" {
			t.Fatalf("change-request Escalate sent %+v, want notify to bob", tell.sent)
		}
		// Simulate approval by bob, then discard on target change.
		if _, err := st.Answer(t.Context(), "default", req.ID, StateApproved, "Bob", "bob", "servicenow", time.Now()); err != nil {
			t.Fatalf("Answer: %v", err)
		}
		if err := m.Discard(t.Context(), req.ID, "the target changed since it was approved"); err != nil {
			t.Fatalf("Discard: %v", err)
		}
		if len(changes.withdrawn) != 1 || changes.withdrawn[0] != StateDiscarded+":"+req.ID.String() {
			t.Fatalf("withdrawn = %q, want discarded change request withdrawal", changes.withdrawn)
		}
		if got := tell.sent[len(tell.sent)-1]; got.method != "told" || got.recipientID != "bob" {
			t.Fatalf("discard notice = %+v, want told to bob", got)
		}
	})
}
