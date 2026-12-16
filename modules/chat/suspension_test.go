package chat

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
)

// fakeIdentities is a People source that also answers identity lookups, as the
// governance module does, so the lifecycle check can see the suspended state.
type fakeIdentities struct {
	fakePeople
	lifecycle map[string]governance.Lifecycle
}

func (f fakeIdentities) Get(_ context.Context, id governance.IdentityID) (governance.Identity, error) {
	lifecycle, ok := f.lifecycle[string(id)]
	if !ok {
		return governance.Identity{}, errors.New("no such identity")
	}
	return governance.Identity{ID: id, Kind: governance.KindUser, DisplayName: string(id), Lifecycle: lifecycle}, nil
}

// TestSuspendedOwnerStopsActingInChat guards the suspension boundary: a
// suspended person's conversation cannot act for them, so a queued or
// in-flight turn ends rather than reaching tools on their behalf.
func TestSuspendedOwnerStopsActingInChat(t *testing.T) {
	people := fakeIdentities{
		fakePeople: fakePeople{alice: person(alice, governance.RoleOwner)},
		lifecycle:  map[string]governance.Lifecycle{alice: governance.LifecycleSuspended},
	}
	decl := connectors.Declaration{Connector: "iam", Kind: connectors.KindLookup, Name: "who", Privileged: noPrivilegedEffects}
	box := effectsBox{decls: []connectors.Declaration{decl}, tool: &countingTool{}}
	d := Deps{People: people, Access: governance.NewEngine(governance.ShippedOrgPolicies(governance.DefaultOrgID)), Toolbox: box}
	m := &Module{
		orgID: "default", log: slog.New(slog.DiscardHandler), hub: hub.New(),
		store: &fakeStore{sessions: map[uuid.UUID]store.Session{}, turns: map[uuid.UUID]store.Turn{}, events: map[uuid.UUID][]store.Event{}},
	}
	_, err := m.actingAs(t.Context(), d, alice)
	if err == nil || !strings.Contains(err.Error(), "suspended") {
		t.Fatalf("actingAs for a suspended owner = %v, want a refusal naming the suspension", err)
	}

	people.lifecycle[alice] = governance.LifecycleActive
	ctx, err := m.actingAs(t.Context(), d, alice)
	if err != nil {
		t.Fatalf("actingAs for an active owner = %v", err)
	}

	// Suspended mid-turn: the next tool call with the turn's context is refused
	// before the connector runs.
	people.lifecycle[alice] = governance.LifecycleSuspended
	turn := store.Turn{ID: uuid.New(), SessionID: uuid.New(), Owner: alice}
	if _, err := m.call(ctx, d, turn, decl, jsontext.Value("{}")); err == nil || !strings.Contains(err.Error(), "suspended") {
		t.Fatalf("call after suspension = %v, want a refusal naming the suspension", err)
	}
	if box.tool.lookups != 0 {
		t.Fatalf("a tool ran %d times for a suspended owner", box.tool.lookups)
	}
}
