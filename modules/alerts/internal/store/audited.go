package store

import (
	"context"
	"errors"
	"fmt"

	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
)

// Recorder writes an audit row inside the transaction that makes the change.
// The returned function runs after the transaction commits.
type Recorder interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e audit.Event) (func(), error)
}

// UseAudit sets the recorder every alert change writes through.
func (s *Store) UseAudit(r Recorder) { s.audit = r }

// record audits a change to an alert in the transaction that makes it. before
// is nil for a new alert.
func (s *Store) record(ctx context.Context, tx *sqlx.Tx, action string, before, after *Alert) (func(), error) {
	if s.audit == nil {
		return nil, errors.New("audit recorder is not configured")
	}
	detail := map[string]any{"after": view(after)}
	if before != nil {
		detail["before"] = view(before)
	}
	actor, kind := audit.ActorOf(ctx)
	done, err := s.audit.RecordTx(ctx, tx, audit.Event{
		OrgID:        after.OrgID,
		Category:     "alerts",
		Action:       action,
		ActorID:      actor,
		ActorKind:    kind,
		ResourceKind: "alert",
		ResourceID:   after.ID.String(),
		Outcome:      "success",
		Detail:       detail,
	})
	if err != nil {
		return nil, fmt.Errorf("record alert %s: %w", action, err)
	}
	return done, nil
}

// alertView is an alert's lifecycle values for audit. Labels and the summary
// are left out: they are the source's text and can be large.
type alertView struct {
	ID         string  `json:"id"`
	SourceID   string  `json:"source_id"`
	Key        string  `json:"key"`
	State      string  `json:"state"`
	Severity   string  `json:"severity"`
	Title      string  `json:"title"`
	TargetKind string  `json:"target_kind"`
	TargetID   string  `json:"target_id"`
	Until      *string `json:"suppressed_until,omitzero"`
	AckedBy    string  `json:"acknowledged_by_id,omitzero"`
}

func view(a *Alert) alertView {
	v := alertView{
		ID: a.ID.String(), SourceID: a.SourceID.String(), Key: a.Key, State: a.State, Severity: a.Severity,
		Title: a.Title, TargetKind: a.TargetKind, TargetID: a.TargetID, AckedBy: a.AcknowledgedByID.String,
	}
	if a.SuppressedUntil.Valid {
		t := a.SuppressedUntil.Time.UTC().Format("2006-01-02T15:04:05Z")
		v.Until = &t
	}
	return v
}

// recordRule audits a change to a source's rule. before is nil for a new
// rule and after is nil for a deleted one.
func (s *Store) recordRule(ctx context.Context, tx *sqlx.Tx, action string, before, after *Rule) (func(), error) {
	if s.audit == nil {
		return nil, errors.New("audit recorder is not configured")
	}
	r := after
	if r == nil {
		r = before
	}
	detail := map[string]any{}
	if before != nil {
		detail["before"] = before
	}
	if after != nil {
		detail["after"] = after
	}
	actor, kind := audit.ActorOf(ctx)
	done, err := s.audit.RecordTx(ctx, tx, audit.Event{
		OrgID: r.OrgID, Category: "alerts", Action: action, ActorID: actor, ActorKind: kind,
		ResourceKind: "alert_rule", ResourceID: r.SourceID.String(), Outcome: "success", Detail: detail,
	})
	if err != nil {
		return nil, fmt.Errorf("record alert %s: %w", action, err)
	}
	return done, nil
}
