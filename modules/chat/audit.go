package chat

import (
	"context"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/chat/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// chatAuditCategory is the audit category chat's rows are filed under.
const chatAuditCategory = "chat"

// Audit actions for what chat decided without changing a stored row of its
// own. A tool or approval row carries its decision as the outcome: allowed,
// refused or held. A session taint transition is its own action.
const (
	auditActionTool     = "tool"
	auditActionApproval = "approval"
	auditActionTaint    = "taint"
)

// Audit outcomes of a chat decision.
const (
	auditAllowed = "allowed"
	auditRefused = "refused"
	auditHeld    = "held"
	// auditTainted is the outcome of a session becoming tainted.
	auditTainted = "tainted"
)

// UseAuditEvents records the chat decisions that change no stored row: a tool
// call's outcome, a taint transition and an approval's answer. Every row names
// the conversation and turn it belongs to in its detail.
func (m *Module) UseAuditEvents(r audit.Recorder) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.events = r
}

// note records one chat audit event, correlated to the conversation and turn
// that caused it. A module with no recorder (tests, or a build that wires
// none) records nothing and never fails a turn.
func (m *Module) note(ctx context.Context, t store.Turn, action, outcome string, detail map[string]any) {
	m.mu.Lock()
	rec := m.events
	m.mu.Unlock()
	if rec == nil {
		return
	}
	row := make(map[string]any, len(detail)+2)
	for k, v := range detail {
		row[k] = v
	}
	row["session_id"], row["turn_id"] = t.SessionID.String(), t.ID.String()
	actor, kind := audit.ActorOf(ctx)
	if actor == string(governance.SystemID) && t.Owner != "" {
		actor, kind = t.Owner, string(governance.KindUser)
	}
	audit.Emit(ctx, rec, m.log, audit.Event{
		Category: chatAuditCategory, Action: action, ActorID: actor, ActorKind: kind,
		ResourceKind: "chat_turn", ResourceID: t.ID.String(), Outcome: outcome, Detail: row,
	})
}

// noteTool records what came of one tool call: allowed, refused or held for
// approval. The reason is left out on purpose, since a tool's error can quote
// what the model sent.
func (m *Module) noteTool(ctx context.Context, t store.Turn, name string, outcome string) {
	m.note(ctx, t, auditActionTool, outcome, map[string]any{"tool": name})
}
