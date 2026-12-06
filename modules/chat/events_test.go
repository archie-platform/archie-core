package chat

import (
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/governance"
)

// eventsFake is the events module's read side: one event a trigger matched but
// did not run, and one group nothing matched.
type eventsFake struct {
	matched *bool
	limit   int
}

func (f *eventsFake) RecentEvents(_ context.Context, limit int, matched *bool) ([]events.EventSummary, error) {
	f.limit, f.matched = limit, matched
	return []events.EventSummary{{
		ID: uuid.New(), Source: "uptime", DeclaredEventType: "alert.raised", ReceivedAt: time.Now(), Matched: true,
		Dispatches: []events.Dispatch{{Trigger: "page-the-on-call", Outcome: events.OutcomeDisabled, Reason: json.RawMessage(`"the workflow restart-api is disabled"`)}},
	}}, nil
}

func (f *eventsFake) UnmatchedGroups(context.Context, int) ([]events.UnmatchedGroup, error) {
	return []events.UnmatchedGroup{{ID: uuid.New(), Source: "uptime", DeclaredEventType: "alert.cleared", Count: 3}}, nil
}

// TestTheAgentCanSayWhyNothingRan guards the regression that a denied, disabled
// or unmatched dispatch looked like no activity at all: the agent whose run list
// is empty reads what arrived and what the trigger did about it.
func TestTheAgentCanSayWhyNothingRan(t *testing.T) {
	session := uuid.New()
	fs := &fakeStore{
		sessions: map[uuid.UUID]store.Session{session: {ID: session, Owner: alice}},
		turns:    map[uuid.UUID]store.Turn{}, events: map[uuid.UUID][]store.Event{},
	}
	fake := &eventsFake{}
	d := Deps{
		People:  fakePeople{alice: person(alice, governance.RoleAdmin)},
		Access:  governance.NewEngine(governance.ShippedOrgPolicies(governance.DefaultOrgID)),
		Toolbox: fakeToolbox{},
		Events:  fake,
	}
	m := &Module{orgID: "default", store: fs, log: slog.New(slog.DiscardHandler), hub: hub.New()}
	ctx, err := m.actingAs(t.Context(), d, alice)
	if err != nil {
		t.Fatal(err)
	}
	set := m.tools(ctx, d, store.Turn{ID: uuid.New(), Owner: alice})

	for _, name := range []string{"event_list", "group_list"} {
		if _, ok := set[name]; !ok {
			t.Fatalf("the agent is not offered %q", name)
		}
	}

	out, err := set["event_list"].Execute(ctx, `{"limit":5}`)
	if err != nil {
		t.Fatalf("event_list: %v", err)
	}
	for _, want := range []string{"alert.raised", "page-the-on-call", "disabled", "restart-api is disabled"} {
		if !strings.Contains(out, want) {
			t.Errorf("event_list output does not carry %q: %s", want, out)
		}
	}
	if fake.limit != 5 {
		t.Errorf("limit = %d, want the caller's 5", fake.limit)
	}

	groups, err := set["group_list"].Execute(ctx, `{}`)
	if err != nil {
		t.Fatalf("group_list: %v", err)
	}
	if !strings.Contains(groups, "alert.cleared") {
		t.Errorf("group_list output does not name the group: %s", groups)
	}
}
