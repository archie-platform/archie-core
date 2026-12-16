package chat

import (
	"context"
	"encoding/json/jsontext"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/judgement"
)

// recordAudit captures the audit rows chat writes.
type recordAudit struct{ rows []audit.Event }

func (r *recordAudit) Record(_ context.Context, e audit.Event) error {
	r.rows = append(r.rows, e)
	return nil
}

// TestChatToolDecisionsCarryConversationAndTurn guards the chat audit view: a
// tool call and the taint it causes each leave a row naming the person, the
// conversation and the turn, with the decision as the outcome.
func TestChatToolDecisionsCarryConversationAndTurn(t *testing.T) {
	fs := &fakeStore{sessions: map[uuid.UUID]store.Session{}, turns: map[uuid.UUID]store.Turn{}, events: map[uuid.UUID][]store.Event{}}
	decl := untrustedLookup()
	m, d, session := taintDeps(t, fs, trustBox{decls: []connectors.Declaration{decl}}, &taintJudge{level: judgement.ActQuietly})
	rec := &recordAudit{}
	m.UseAuditEvents(rec)
	ctx, err := m.actingAs(t.Context(), d, alice)
	if err != nil {
		t.Fatal(err)
	}
	turn := store.Turn{ID: uuid.New(), SessionID: session, Owner: alice}
	if _, err := m.call(ctx, d, turn, decl, jsontext.Value(`{}`)); err != nil {
		t.Fatalf("call = %v", err)
	}
	want := map[string]string{auditActionTool: auditAllowed, auditActionTaint: auditTainted}
	for _, row := range rec.rows {
		detail, _ := row.Detail.(map[string]any)
		if row.ActorID != alice {
			t.Fatalf("actor = %q, want %q", row.ActorID, alice)
		}
		if detail["session_id"] != session.String() || detail["turn_id"] != turn.ID.String() {
			t.Fatalf("detail = %#v, want the conversation and turn", detail)
		}
		if outcome, ok := want[row.Action]; !ok || row.Outcome != outcome {
			t.Fatalf("row = %s/%s, want one of %v", row.Action, row.Outcome, want)
		}
		delete(want, row.Action)
	}
	if len(want) != 0 {
		t.Fatalf("missing audit rows: %v", want)
	}
}
