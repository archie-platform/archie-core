// Package memory records investigated incidents by target, including their
// causes and action outcomes. When a cause reaches the recurrence threshold
// for a target, the module proposes a root-cause fix regardless of action outcomes.
package memory

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/memory/internal/store"
)

// maxHistory bounds the incidents read for one target. The recurrence setting
// is capped below it.
const maxHistory = 200

// MaxRecurrence is the largest recurrence threshold the history can confirm.
const MaxRecurrence = 100

// Target identifies the affected resource by kind and ID, such as host web-1.
type Target struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// Action records an action considered during an incident and its outcome.
type Action struct {
	Action string `json:"action"`
	Target string `json:"target"`
	// State records whether the action ran, was refused or has an approval status.
	State  string `json:"state"`
	Detail string `json:"detail,omitzero"`
}

// Incident is one investigation of a target.
type Incident struct {
	RunID   uuid.UUID `json:"run_id,omitzero"`
	Target  Target    `json:"target,omitzero"`
	At      time.Time `json:"at"`
	Cause   string    `json:"cause"`
	Summary string    `json:"summary"`
	Actions []Action  `json:"actions"`
}

// Line formats the incident as one entry in the history shown to the agent.
func (i Incident) Line() string {
	line := fmt.Sprintf("- %s, cause %q: %s", i.At.Format("2006-01-02"), i.Cause, i.Summary)
	if len(i.Actions) == 0 {
		return line + " Actions: none."
	}
	parts := make([]string, 0, len(i.Actions))
	for _, a := range i.Actions {
		part := a.Action + " on " + a.Target + ": " + a.State
		if a.Detail != "" {
			part += " (" + a.Detail + ")"
		}
		parts = append(parts, part)
	}
	return line + " Actions: " + strings.Join(parts, "; ") + "."
}

// Review reports how often the cause occurred and any proposal for a fix.
type Review struct {
	// Repeats counts matching incidents in the target's recent history,
	// including the current incident if it is in that history.
	Repeats int
	// Proposal is the text of the request for a root-cause fix. It is empty
	// below the recurrence threshold.
	Proposal string
}

type ledger interface {
	Upsert(ctx context.Context, orgID string, in store.Incident) error
	SetActions(ctx context.Context, orgID string, runID uuid.UUID, actions []byte) error
	Incident(ctx context.Context, orgID string, runID uuid.UUID) (store.Incident, bool, error)
	ByTarget(ctx context.Context, orgID, kind, id string, limit int) ([]store.Incident, error)
	Recent(ctx context.Context, orgID string, limit int) ([]store.Incident, error)
}

// FixRequest asks for a root-cause fix to a cause that keeps recurring on a
// target.
type FixRequest struct {
	// RunID is the run whose incident reached the threshold.
	RunID     uuid.UUID
	Target    Target
	Cause     string
	Incidents int
	// Summary says what recurred and what was already tried.
	Summary string
}

// Proposer takes a request for a root-cause fix and keeps at most one open for
// a cause on a target.
type Proposer interface {
	ProposeRootCause(ctx context.Context, req FixRequest) error
}

// Module manages incident history and proposals for one organisation, and the
// notes the platform remembers.
type Module struct {
	orgID   string
	log     *slog.Logger
	ledger  ledger
	fixes   Proposer
	notes   noteStore
	shared  sharedStore
	deleted DeletionLog
	// audited is the store's hook for recording note changes; nil in tests that
	// replace the store.
	audited interface{ UseAudit(audit.TxRecorder) }
	// failures counts committed deletions whose record could not be written, and
	// cleared counts the failures a reconcile has resolved. The instance is
	// unhealthy while failures is ahead, which keeps a reconcile that started
	// before a newer failure from reporting the record complete.
	failures atomic.Uint64
	cleared  atomic.Uint64
}

// NewModule returns the memory module for orgID. Deletions of notes are
// recorded in deleted, outside the database, so a restore cannot bring them
// back.
func NewModule(db *sqlx.DB, orgID string, log *slog.Logger, deleted DeletionLog) *Module {
	s := store.New(db)
	return &Module{orgID: orgID, log: log, ledger: s, notes: s, shared: s, deleted: deleted, audited: s}
}

// Recorder writes an audit event inside the transaction of the change it
// records.
type Recorder interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e audit.Event) (func(), error)
}

// UseAudit records every note created, changed, published or deleted through
// r, in the transaction that makes the change. A deleted note is recorded by
// id alone.
func (m *Module) UseAudit(r Recorder) {
	if m.audited != nil {
		m.audited.UseAudit(r)
	}
}

// UseProposals sends the root-cause fixes the module requests to p.
func (m *Module) UseProposals(p Proposer) { m.fixes = p }

var unsafeCause = regexp.MustCompile(`[^a-z0-9]+`)

// Cause normalises labels for comparison: "Disk pressure" and "disk-pressure"
// both produce "disk-pressure".
func Cause(s string) string {
	return strings.Trim(unsafeCause.ReplaceAllString(strings.ToLower(s), "-"), "-")
}

// Record saves the incident for a run. Recording it again updates the target,
// cause and summary without replacing the original event.
func (m *Module) Record(ctx context.Context, runID uuid.UUID, event jsontext.Value, t Target, cause, summary string) error {
	t = Target{Kind: strings.TrimSpace(t.Kind), ID: strings.TrimSpace(t.ID)}
	cause = Cause(cause)
	summary = strings.TrimSpace(summary)
	if t.Kind == "" || t.ID == "" || cause == "" || summary == "" {
		return errors.New("a target kind, a target id, a cause and a summary are all required")
	}
	if !event.IsValid() {
		event = jsontext.Value(`null`)
	}
	return m.ledger.Upsert(ctx, m.orgID, store.Incident{
		ID: uuid.New(), RunID: runID, TargetKind: t.Kind, TargetID: t.ID, Cause: cause, Summary: summary, Event: event,
	})
}

// Past returns recent incidents for t, newest first, excluding the current run.
func (m *Module) Past(ctx context.Context, runID uuid.UUID, t Target) ([]Incident, error) {
	rows, err := m.ledger.ByTarget(ctx, m.orgID, strings.TrimSpace(t.Kind), strings.TrimSpace(t.ID), maxHistory)
	if err != nil {
		return nil, err
	}
	out := make([]Incident, 0, len(rows))
	for _, r := range rows {
		if r.RunID == runID {
			continue
		}
		in, err := incident(r)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, nil
}

// Recent returns the organisation's recent incidents across all targets,
// newest first. A limit outside 1..maxHistory defaults to 20 (or caps at
// maxHistory).
func (m *Module) Recent(ctx context.Context, limit int) ([]Incident, error) {
	if limit <= 0 {
		limit = 20
	}
	limit = min(limit, maxHistory)
	rows, err := m.ledger.Recent(ctx, m.orgID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]Incident, 0, len(rows))
	for _, r := range rows {
		in, err := incident(r)
		if err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, nil
}

// Finish records action outcomes. It requests a root-cause fix if at least
// threshold incidents in the target's recent history share the current cause,
// regardless of their action outcomes. A run with no recorded incident is ignored.
func (m *Module) Finish(ctx context.Context, runID uuid.UUID, actions []Action, threshold int) (Review, error) {
	current, ok, err := m.ledger.Incident(ctx, m.orgID, runID)
	if err != nil || !ok {
		return Review{}, err
	}
	raw, err := json.Marshal(actions)
	if err != nil {
		return Review{}, fmt.Errorf("encode actions: %w", err)
	}
	if err := m.ledger.SetActions(ctx, m.orgID, runID, raw); err != nil {
		return Review{}, err
	}
	rows, err := m.ledger.ByTarget(ctx, m.orgID, current.TargetKind, current.TargetID, maxHistory)
	if err != nil {
		return Review{}, err
	}
	var same []store.Incident
	for _, r := range rows {
		if r.Cause == current.Cause {
			same = append(same, r)
		}
	}
	review := Review{Repeats: len(same)}
	if review.Repeats < threshold {
		return review, nil
	}
	review.Proposal = proposalBody(current, same)
	if m.fixes == nil {
		return Review{}, errors.New("root-cause fixes are not wired")
	}
	err = m.fixes.ProposeRootCause(ctx, FixRequest{
		RunID: runID, Target: Target{Kind: current.TargetKind, ID: current.TargetID}, Cause: current.Cause,
		Incidents: review.Repeats, Summary: review.Proposal,
	})
	if err != nil {
		return Review{}, fmt.Errorf("propose a root-cause fix: %w", err)
	}
	return review, nil
}

func incident(r store.Incident) (Incident, error) {
	out := Incident{
		RunID:   r.RunID,
		Target:  Target{Kind: r.TargetKind, ID: r.TargetID},
		At:      r.At,
		Cause:   r.Cause,
		Summary: r.Summary,
	}
	if len(r.Actions) > 0 {
		if err := json.Unmarshal(r.Actions, &out.Actions); err != nil {
			return Incident{}, fmt.Errorf("decode actions of incident %s: %w", r.ID, err)
		}
	}
	return out, nil
}

// proposalBody expects matching incidents in newest-first order so it can
// report the date of the oldest match.
func proposalBody(current store.Incident, same []store.Incident) string {
	var tried []string
	for _, r := range same {
		in, err := incident(r)
		if err != nil {
			continue
		}
		for _, a := range in.Actions {
			if line := a.Action + " on " + a.Target; !slices.Contains(tried, line) {
				tried = append(tried, line)
			}
		}
	}
	body := fmt.Sprintf("%q caused %d recorded incidents on %s %s since %s. Identify and fix the underlying problem.",
		current.Cause, len(same), current.TargetKind, current.TargetID, same[len(same)-1].At.Format("2006-01-02"))
	if len(tried) > 0 {
		body += " Recorded actions: " + strings.Join(tried, "; ") + "."
	}
	return body
}
