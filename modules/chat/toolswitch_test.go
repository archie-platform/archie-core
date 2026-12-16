package chat

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"log/slog"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
)

// TestDisabledChatToolIsWithheldAndRefused guards the per-tool chat kill
// switch: a tool an administrator switched off is left out of what chat offers
// the model, and a call naming it anyway is refused before the connector runs.
func TestDisabledChatToolIsWithheldAndRefused(t *testing.T) {
	decl := connectors.Declaration{
		Connector: "iam", Kind: connectors.KindLookup, Name: "who", Description: "Who is on call",
		Privileged: noPrivilegedEffects,
	}
	box := effectsBox{decls: []connectors.Declaration{decl}, tool: &countingTool{}}
	m := &Module{
		orgID: "default", store: &fakeStore{}, log: slog.New(slog.DiscardHandler), hub: hub.New(),
		wake: make(chan struct{}, 1), running: map[uuid.UUID]context.CancelFunc{},
	}
	d := Deps{
		People: fakePeople{alice: person(alice, governance.RoleOwner)},
		Access: governance.NewEngine(governance.ShippedOrgPolicies(governance.DefaultOrgID)), Toolbox: box,
	}
	m.Use(d)
	ctx, err := m.actingAs(t.Context(), d, alice)
	if err != nil {
		t.Fatal(err)
	}
	turn := store.Turn{ID: uuid.New(), SessionID: uuid.New(), Owner: alice}
	name := toolName("iam", "who")
	if _, offered := m.tools(ctx, d, turn)[name]; !offered {
		t.Fatalf("tool %q is not offered before it is switched off", name)
	}

	in := &setChatToolInput{Name: name}
	in.Body.Disabled = true
	if _, err := m.setChatTool(ctx, in); err != nil {
		t.Fatalf("setChatTool = %v", err)
	}
	if _, offered := m.tools(ctx, d, turn)[name]; offered {
		t.Fatalf("tool %q is still offered after it was switched off", name)
	}
	if _, err := m.call(ctx, d, turn, decl, jsontext.Value("{}")); !errors.Is(err, errToolDisabled) {
		t.Fatalf("call = %v, want %v", err, errToolDisabled)
	}
	if box.tool.lookups != 0 {
		t.Fatalf("a switched-off tool ran %d times", box.tool.lookups)
	}
}
