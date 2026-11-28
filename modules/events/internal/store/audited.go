package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/modules/audit"
)

// Recorder writes an audit row inside the transaction that makes the change.
// The returned function runs after the transaction commits.
type Recorder interface {
	RecordTx(ctx context.Context, tx sqlx.ExecerContext, e audit.Event) (func(), error)
}

// UseAudit sets the recorder every configuration change writes through.
func (s *Store) UseAudit(r Recorder) { s.audit = r }

const (
	auditCategory  = "events"
	auditSubsystem = "events"

	actionCreate = "create"
	actionUpdate = "update"
	actionDelete = "delete"
)

// Kinds of resource a change records.
const (
	kindSource    = "source"
	kindTrigger   = "trigger"
	kindMapping   = "mapping"
	kindEventType = "event_type"
)

// errUnchanged is returned by a change that found nothing to change. The
// transaction rolls back and no audit row is written.
var errUnchanged = errors.New("nothing changed")

// snapshot is the stored values of one row. A nil value means the row does
// not exist. writeOnly holds the columns that carry a credential: they are
// compared to report which changed and are never recorded.
type snapshot struct {
	value     any
	writeOnly map[string]string
}

// target says what an audited change acts on. An empty action becomes create
// when the row did not exist before and update when it did.
type target struct {
	orgID  string
	kind   string
	id     uuid.UUID
	action string
	read   func(ctx context.Context, tx *sqlx.Tx) (snapshot, error)
}

// audited runs change and writes its audit row in one transaction, so the
// change never commits without the row. The read function runs under a row
// lock before and after the change.
func (s *Store) audited(ctx context.Context, t target, change func(tx *sqlx.Tx) error) error {
	if s.audit == nil {
		return errors.New("audit recorder is not configured")
	}
	tx, err := s.db.BeginTxx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin %s change: %w", t.kind, err)
	}
	defer func() { _ = tx.Rollback() }()
	before, err := t.read(ctx, tx)
	if err != nil {
		return err
	}
	if err := change(tx); err != nil {
		if errors.Is(err, errUnchanged) {
			return nil
		}
		return err
	}
	action := t.action
	var after snapshot
	if action != actionDelete {
		if after, err = t.read(ctx, tx); err != nil {
			return err
		}
	}
	if action == "" {
		action = actionUpdate
		if before.value == nil {
			action = actionCreate
		}
	}
	actor, kind := audit.ActorOf(ctx, auditSubsystem)
	done, err := s.audit.RecordTx(ctx, tx, audit.Event{
		OrgID:        t.orgID,
		Category:     auditCategory,
		Action:       action,
		ActorID:      actor,
		ActorKind:    kind,
		ResourceKind: t.kind,
		ResourceID:   t.id.String(),
		Outcome:      "success",
		Detail:       auditDetail(before, after),
	})
	if err != nil {
		return fmt.Errorf("record %s %s: %w", t.kind, action, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit %s change: %w", t.kind, err)
	}
	done()
	return nil
}

// auditDetail is the before and after values, leaving out the side that does
// not exist, and the write-only columns that changed.
func auditDetail(before, after snapshot) map[string]any {
	detail := map[string]any{}
	if before.value != nil {
		detail["before"] = before.value
	}
	if after.value != nil {
		detail["after"] = after.value
	}
	var changed []string
	if after.value != nil {
		for name, v := range after.writeOnly {
			if before.writeOnly[name] != v {
				changed = append(changed, name)
			}
		}
	}
	if len(changed) > 0 {
		slices.Sort(changed)
		detail["changed_write_only"] = changed
	}
	return detail
}

func nullableUUID(n uuid.NullUUID) *uuid.UUID {
	if !n.Valid {
		return nil
	}
	return &n.UUID
}

type sourceView struct {
	ID               uuid.UUID      `json:"id"`
	Scope            string         `json:"scope"`
	PersonID         *string        `json:"person_id,omitzero"`
	Label            string         `json:"label"`
	Connector        string         `json:"connector"`
	Verification     string         `json:"verification"`
	HMACHeader       string         `json:"hmac_header,omitzero"`
	HMACPrefix       string         `json:"hmac_prefix,omitzero"`
	KeyFields        jsontext.Value `json:"key_fields,omitzero"`
	DeliveryHeader   string         `json:"delivery_header,omitzero"`
	UnsignedApproved bool           `json:"unsigned_approved"`
	Capture          bool           `json:"capture"`
	// EventTypeIDs are the event types deleted with the source.
	EventTypeIDs []uuid.UUID `json:"event_type_ids,omitzero"`
}

// readSource reads a source under a row lock. The token digest and the
// sealed signing secret go to writeOnly.
func readSource(orgID string, id uuid.UUID) func(context.Context, *sqlx.Tx) (snapshot, error) {
	return func(ctx context.Context, tx *sqlx.Tx) (snapshot, error) {
		var src Source
		err := tx.GetContext(ctx, &src, `SELECT `+sourceColumns+` FROM events.sources WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id)
		if errors.Is(err, sql.ErrNoRows) {
			return snapshot{}, nil
		}
		if err != nil {
			return snapshot{}, fmt.Errorf("read source: %w", err)
		}
		v := sourceView{
			ID: src.ID, Scope: src.Scope, Label: src.Label, Connector: src.Connector, Verification: src.Verification,
			HMACHeader: src.HMACHeader, HMACPrefix: src.HMACPrefix, KeyFields: src.KeyFields,
			DeliveryHeader: src.DeliveryHeader, UnsignedApproved: src.UnsignedApproved, Capture: src.Capture,
		}
		if src.PersonID.Valid {
			v.PersonID = &src.PersonID.String
		}
		return snapshot{value: v, writeOnly: map[string]string{
			"token":          src.TokenSHA256,
			"signing_secret": string(src.HMACSecretSealed),
		}}, nil
	}
}

// readSourceWithTypes is readSource that also lists the source's event types,
// for a delete that removes them too.
func readSourceWithTypes(orgID string, id uuid.UUID) func(context.Context, *sqlx.Tx) (snapshot, error) {
	read := readSource(orgID, id)
	return func(ctx context.Context, tx *sqlx.Tx) (snapshot, error) {
		snap, err := read(ctx, tx)
		if err != nil || snap.value == nil {
			return snap, err
		}
		v, ok := snap.value.(sourceView)
		if !ok {
			return snap, nil
		}
		if err := tx.SelectContext(ctx, &v.EventTypeIDs, `SELECT id FROM events.event_types WHERE org_id = $1 AND source_id = $2 ORDER BY id`, orgID, id); err != nil {
			return snapshot{}, fmt.Errorf("read event types of source: %w", err)
		}
		snap.value = v
		return snap, nil
	}
}

type triggerView struct {
	ID                   uuid.UUID      `json:"id"`
	Name                 string         `json:"name"`
	SourceID             *uuid.UUID     `json:"source_id,omitzero"`
	DeclaredEventType    string         `json:"declared_event_type,omitzero"`
	Filter               jsontext.Value `json:"filter,omitzero"`
	WorkflowID           uuid.UUID      `json:"workflow_id"`
	Enabled              bool           `json:"enabled"`
	Approved             bool           `json:"approved"`
	EventTypeID          *uuid.UUID     `json:"event_type_id,omitzero"`
	MappingID            *uuid.UUID     `json:"mapping_id,omitzero"`
	ScheduleEverySeconds *int64         `json:"schedule_every_seconds,omitzero"`
	ScheduleSince        *time.Time     `json:"schedule_since,omitzero"`
}

func readTrigger(orgID string, id uuid.UUID) func(context.Context, *sqlx.Tx) (snapshot, error) {
	return func(ctx context.Context, tx *sqlx.Tx) (snapshot, error) {
		var t Trigger
		err := tx.GetContext(ctx, &t, `
			SELECT `+triggerColumns+` FROM events.triggers
			WHERE org_id = $1 AND id = $2 AND deleted_at IS NULL FOR UPDATE`, orgID, id)
		if errors.Is(err, sql.ErrNoRows) {
			return snapshot{}, nil
		}
		if err != nil {
			return snapshot{}, fmt.Errorf("read trigger: %w", err)
		}
		v := triggerView{
			ID: t.ID, Name: t.Name, SourceID: nullableUUID(t.SourceID), DeclaredEventType: t.DeclaredEventType,
			Filter: t.Filter, WorkflowID: t.WorkflowID, Enabled: t.Enabled, Approved: t.Approved,
			EventTypeID: nullableUUID(t.EventTypeID), MappingID: nullableUUID(t.MappingID),
		}
		if t.ScheduleEverySeconds.Valid {
			v.ScheduleEverySeconds = &t.ScheduleEverySeconds.Int64
		}
		if t.ScheduleSince.Valid {
			v.ScheduleSince = &t.ScheduleSince.Time
		}
		return snapshot{value: v}, nil
	}
}

type mappingView struct {
	ID          uuid.UUID      `json:"id"`
	Name        string         `json:"name"`
	SourceID    *uuid.UUID     `json:"source_id,omitzero"`
	EventTypeID uuid.UUID      `json:"event_type_id"`
	Fields      jsontext.Value `json:"fields,omitzero"`
}

func readMapping(orgID string, id uuid.UUID) func(context.Context, *sqlx.Tx) (snapshot, error) {
	return func(ctx context.Context, tx *sqlx.Tx) (snapshot, error) {
		var m Mapping
		err := tx.GetContext(ctx, &m, `SELECT `+mappingColumns+` FROM events.mappings WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id)
		if errors.Is(err, sql.ErrNoRows) {
			return snapshot{}, nil
		}
		if err != nil {
			return snapshot{}, fmt.Errorf("read mapping: %w", err)
		}
		return snapshot{value: mappingView{
			ID: m.ID, Name: m.Name, SourceID: nullableUUID(m.SourceID), EventTypeID: m.EventTypeID, Fields: m.Fields,
		}}, nil
	}
}

type eventTypeView struct {
	ID       uuid.UUID      `json:"id"`
	SourceID uuid.UUID      `json:"source_id"`
	Name     string         `json:"name"`
	Rule     jsontext.Value `json:"rule,omitzero"`
	Schema   jsontext.Value `json:"schema,omitzero"`
}

func readEventType(orgID string, id uuid.UUID) func(context.Context, *sqlx.Tx) (snapshot, error) {
	return func(ctx context.Context, tx *sqlx.Tx) (snapshot, error) {
		var t EventType
		err := tx.GetContext(ctx, &t, `
			SELECT id, org_id, source_id, name, rule, schema, created_at, updated_at
			FROM events.event_types WHERE org_id = $1 AND id = $2 FOR UPDATE`, orgID, id)
		if errors.Is(err, sql.ErrNoRows) {
			return snapshot{}, nil
		}
		if err != nil {
			return snapshot{}, fmt.Errorf("read event type: %w", err)
		}
		return snapshot{value: eventTypeView{ID: t.ID, SourceID: t.SourceID, Name: t.Name, Rule: t.Rule, Schema: t.Schema}}, nil
	}
}
