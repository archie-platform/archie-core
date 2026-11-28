package audit

import (
	"context"
	"fmt"

	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/governance"
)

// TxRecorder writes an audit event inside a transaction. *Module implements it.
type TxRecorder interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e Event) (func(), error)
}

// Batch records the audit events of one transaction and replays their log
// lines once it commits. A Batch built on a nil recorder records nothing.
type Batch struct {
	rec  TxRecorder
	logs []func()
}

// NewBatch returns a Batch that records through rec.
func NewBatch(rec TxRecorder) *Batch { return &Batch{rec: rec} }

// Record writes e inside tx. A failure must be returned by the caller so the
// transaction rolls back and the change never commits without its audit row.
func (b *Batch) Record(ctx context.Context, tx sqlx.ExecerContext, e Event) error {
	if b.rec == nil {
		return nil
	}
	done, err := b.rec.RecordTx(ctx, tx, e)
	if err != nil {
		return fmt.Errorf("record audit event: %w", err)
	}
	b.logs = append(b.logs, done)
	return nil
}

// Committed emits the log lines of the recorded events. Call it only after
// the transaction has committed.
func (b *Batch) Committed() {
	for _, done := range b.logs {
		done()
	}
	b.logs = nil
}

// InTx runs fn in a transaction on db and commits it. The events fn records
// through its Batch commit with the change, and their log lines are emitted
// after the commit. fn's error rolls everything back.
func InTx(ctx context.Context, db *sqlx.DB, rec TxRecorder, fn func(tx *sqlx.Tx, b *Batch) error) error {
	tx, err := db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	b := NewBatch(rec)
	if err := fn(tx, b); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	b.Committed()
	return nil
}

type agentContextKey struct{}

// WithAgent marks ctx as acting for an agent running under runID, so every
// change recorded below it names the agent as its actor.
func WithAgent(ctx context.Context, runID string) context.Context {
	return context.WithValue(ctx, agentContextKey{}, runID)
}

// ActorOf returns the actor ID and kind a change made under ctx is recorded
// against. An agent wins over the principal it runs as; with no principal the
// change is the system's.
func ActorOf(ctx context.Context) (id, kind string) {
	if runID, ok := ctx.Value(agentContextKey{}).(string); ok && runID != "" {
		return runID, "agent"
	}
	if p, ok := governance.PrincipalFromContext(ctx); ok && p.IdentityID != "" {
		return string(p.IdentityID), string(p.Kind)
	}
	return string(governance.SystemID), "system"
}

// ChangeEvent builds the event for a change to one resource. before is nil
// for a create and after is nil for a delete; Detail holds whichever are
// given as {"before": ..., "after": ...}. Pass stored values, and for personal
// data pass identifiers and metadata only.
func ChangeEvent(ctx context.Context, category, action, resourceKind, resourceID string, before, after any) Event {
	actor, kind := ActorOf(ctx)
	detail := make(map[string]any, 2)
	if before != nil {
		detail["before"] = before
	}
	if after != nil {
		detail["after"] = after
	}
	return Event{
		Category:     category,
		Action:       action,
		ActorID:      actor,
		ActorKind:    kind,
		ResourceKind: resourceKind,
		ResourceID:   resourceID,
		Outcome:      "success",
		Detail:       detail,
	}
}
