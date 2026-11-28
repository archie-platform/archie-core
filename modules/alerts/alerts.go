// Package alerts follows operational alerts from any source as one lifecycle:
// opened, acknowledged, suppressed or resolved. Core knows no vendor's alert
// format. A source declares how its events become alerts with a rule naming
// the event types that open and resolve one and the payload paths that hold
// its key, title, severity and target.
package alerts

import (
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/alerts/internal/store"
	"github.com/archie-platform/archie-core/modules/audit"
)

// The states of an alert.
const (
	StateOpen         = "open"
	StateAcknowledged = "acknowledged"
	StateResolved     = "resolved"
	StateSuppressed   = "suppressed"
)

var (
	// ErrNotFound means no such alert.
	ErrNotFound = store.ErrNotFound
	// ErrTransition means the alert's state doesn't allow the change.
	ErrTransition = store.ErrTransition
)

// Event is the part of a stored event the alerts module reads.
type Event struct {
	ID           uuid.UUID
	OrgID        string
	SourceID     uuid.UUID
	DeclaredType string
	Fields       jsontext.Value
	OccurredAt   time.Time
	// Own marks Archie's own message coming back, which never opens an alert.
	Own bool
}

// Auditor writes an audit row inside the transaction that makes a change.
type Auditor interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e audit.Event) (func(), error)
}

// Module follows one organisation's alerts.
type Module struct {
	orgID string
	store *store.Store
	log   *slog.Logger
}

// NewModule returns the alerts module for orgID.
func NewModule(db *sqlx.DB, log *slog.Logger, orgID string) *Module {
	return &Module{orgID: orgID, store: store.New(db), log: log}
}

// UseAudit sets the recorder every alert change writes through.
func (m *Module) UseAudit(a Auditor) { m.store.UseAudit(a) }

// Observe opens or resolves the alert e describes, in the transaction that
// dispatches e, so an event is never dispatched without its alert change. An
// event from a source with no rule, or of a type the rule doesn't name, is
// ignored. It returns the alert the event opened or resolved, if any.
func (m *Module) Observe(ctx context.Context, tx *sqlx.Tx, e Event) (*Alert, func(), error) {
	if e.Own || e.SourceID == uuid.Nil {
		return nil, nop, nil
	}
	rule, ok, err := store.RuleFor(ctx, tx, e.OrgID, e.SourceID)
	if err != nil || !ok {
		return nil, nop, err
	}
	switch e.DeclaredType {
	case rule.OpenType:
		return m.open(ctx, tx, rule, e)
	case rule.ResolveType:
		return m.resolve(ctx, tx, rule, e)
	}
	return nil, nop, nil
}

func nop() {}

// AttachRun records the run an event's trigger started for alert, in the
// transaction that dispatches the event. An alert keeps the first run
// attached to it.
func (m *Module) AttachRun(ctx context.Context, tx *sqlx.Tx, alert Alert, runID uuid.UUID) error {
	return store.AttachRun(ctx, tx, m.orgID, alert.ID, runID)
}

func (m *Module) open(ctx context.Context, tx *sqlx.Tx, rule store.Rule, e Event) (*Alert, func(), error) {
	doc, key, err := read(e, rule)
	if err != nil {
		return nil, nop, err
	}
	at := e.OccurredAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	labels, err := labelsOf(doc, rule.LabelsPath)
	if err != nil {
		return nil, nop, err
	}
	a, _, done, err := m.store.Open(ctx, tx, store.Alert{
		ID: uuid.New(), OrgID: e.OrgID, SourceID: e.SourceID, Key: key,
		Severity:   severity(doc, rule),
		Title:      text(doc, rule.TitlePath, key),
		Summary:    text(doc, rule.SummaryPath, ""),
		TargetKind: rule.TargetKind,
		TargetID:   text(doc, rule.TargetPath, ""),
		Labels:     labels, OpenedEventID: e.ID, OpenedAt: at,
	})
	if err != nil {
		return nil, nop, err
	}
	v := viewOf(a)
	return &v, done, nil
}

func (m *Module) resolve(ctx context.Context, tx *sqlx.Tx, rule store.Rule, e Event) (*Alert, func(), error) {
	_, key, err := read(e, rule)
	if err != nil {
		return nil, nop, err
	}
	at := e.OccurredAt
	if at.IsZero() {
		at = time.Now().UTC()
	}
	a, found, done, err := m.store.Resolve(ctx, tx, e.OrgID, e.SourceID, key, e.ID, at)
	if err != nil || !found {
		return nil, nop, err
	}
	v := viewOf(a)
	return &v, done, nil
}

// read decodes the event and returns the alert's key. An event without the
// key can't be followed, so it is an error the dispatch records.
func read(e Event, rule store.Rule) (any, string, error) {
	var doc any
	if err := json.Unmarshal(e.Fields, &doc); err != nil {
		return nil, "", fmt.Errorf("decode event fields: %w", err)
	}
	key := text(doc, rule.KeyPath, "")
	if key == "" {
		return nil, "", fmt.Errorf("event has no alert key at %q", rule.KeyPath)
	}
	return doc, key, nil
}

func severity(doc any, rule store.Rule) string {
	switch got := strings.ToLower(text(doc, rule.SeverityPath, "")); got {
	case "critical", "high", "medium", "low", "info":
		return got
	}
	return rule.DefaultSeverity
}

func text(doc any, path, fallback string) string {
	if path == "" {
		return fallback
	}
	node, ok := walk(doc, path)
	if !ok {
		return fallback
	}
	switch v := node.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(v)
	}
	return fallback
}

func walk(doc any, path string) (any, bool) {
	node := doc
	for part := range strings.SplitSeq(path, ".") {
		obj, ok := node.(map[string]any)
		if !ok {
			return nil, false
		}
		if node, ok = obj[part]; !ok {
			return nil, false
		}
	}
	return node, true
}

// labelsOf returns the object at path as JSON, or an empty object when there
// is none.
func labelsOf(doc any, path string) (jsontext.Value, error) {
	empty := jsontext.Value(`{}`)
	if path == "" {
		return empty, nil
	}
	obj, ok := walkObject(doc, path)
	if !ok {
		return empty, nil
	}
	labels, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("encode alert labels: %w", err)
	}
	return labels, nil
}

func walkObject(doc any, path string) (map[string]any, bool) {
	node, ok := walk(doc, path)
	if !ok {
		return nil, false
	}
	obj, isObj := node.(map[string]any)
	return obj, isObj
}
