package events

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/expr"
	"github.com/archie-platform/archie-core/modules/events/internal/mapping"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

// TriggerBody is the versioned JSON payload stored in proposals.artefact_versions
// and proposals.artefact_drafts for a trigger artefact.
type TriggerBody struct {
	SourceID             *uuid.UUID        `json:"source_id,omitzero"`
	DeclaredEventType    string            `json:"declared_event_type,omitzero"`
	Filter               map[string]string `json:"filter,omitzero"`
	When                 string            `json:"when,omitzero"`
	Inputs               map[string]string `json:"inputs,omitzero"`
	WorkflowID           uuid.UUID         `json:"workflow_id"`
	EventTypeID          *uuid.UUID        `json:"event_type_id,omitzero"`
	MappingID            *uuid.UUID        `json:"mapping_id,omitzero"`
	GroupID              *uuid.UUID        `json:"group_id,omitzero"`
	ScheduleEverySeconds *int64            `json:"schedule_every_seconds,omitzero"`
}

// triggerRecord pairs a trigger's artefact base row with its kind row and
// whether an unpublished draft is pending.
type triggerRecord struct {
	artefact artefacts.Artefact
	row      store.Trigger
	hasDraft bool
}

// status reports the trigger's API status derived from the artefact base:
//   - pending_approval: never published, or paused with an unpublished draft
//   - armed: published and active
//   - paused: published, inactive, and no pending draft
func (r triggerRecord) status() string {
	switch {
	case r.artefact.CurrentVersion == 0 || (!r.artefact.Active && r.hasDraft):
		return "pending_approval"
	case !r.artefact.Active:
		return "paused"
	}
	return "armed"
}

// UseArtefacts attaches the proposals module's shared artefacts store that
// holds trigger identities, versions and drafts.
func (m *Module) UseArtefacts(a *artefacts.Store) { m.artefacts = a }

func (m *Module) requireArtefacts() error {
	if m.artefacts == nil {
		return errors.New("artefacts store is not configured")
	}
	return nil
}

func encodeTriggerBody(t store.Trigger) (jsontext.Value, error) {
	return encodeTriggerBodyWithGroup(t, nil)
}

func encodeTriggerBodyWithGroup(t store.Trigger, groupID *uuid.UUID) (jsontext.Value, error) {
	b := TriggerBody{
		DeclaredEventType: t.DeclaredEventType,
		When:              t.When,
		WorkflowID:        t.WorkflowID,
		GroupID:           groupID,
	}
	if t.SourceID.Valid {
		id := t.SourceID.UUID
		b.SourceID = &id
	}
	if len(t.Filter) > 0 && string(t.Filter) != "null" {
		if err := json.Unmarshal(t.Filter, &b.Filter); err != nil {
			return nil, fmt.Errorf("decode trigger filter: %w", err)
		}
	}
	if len(t.Inputs) > 0 && string(t.Inputs) != "null" {
		if err := json.Unmarshal(t.Inputs, &b.Inputs); err != nil {
			return nil, fmt.Errorf("decode trigger inputs: %w", err)
		}
	}
	if t.EventTypeID.Valid {
		id := t.EventTypeID.UUID
		b.EventTypeID = &id
	}
	if t.MappingID.Valid {
		id := t.MappingID.UUID
		b.MappingID = &id
	}
	if t.ScheduleEverySeconds.Valid {
		v := t.ScheduleEverySeconds.Int64
		b.ScheduleEverySeconds = &v
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, fmt.Errorf("encode trigger body: %w", err)
	}
	return raw, nil
}

func triggerRowFromBody(orgID string, id uuid.UUID, raw jsontext.Value) (store.Trigger, error) {
	var b TriggerBody
	if err := json.Unmarshal(raw, &b); err != nil {
		return store.Trigger{}, fmt.Errorf("decode trigger body: %w", err)
	}
	filter, err := json.Marshal(b.Filter)
	if err != nil {
		return store.Trigger{}, fmt.Errorf("encode trigger filter: %w", err)
	}
	if len(filter) == 0 || string(filter) == "null" {
		filter = jsontext.Value(`{}`)
	}
	inputs, err := json.Marshal(b.Inputs)
	if err != nil {
		return store.Trigger{}, fmt.Errorf("encode trigger inputs: %w", err)
	}
	if len(inputs) == 0 || string(inputs) == "null" {
		inputs = jsontext.Value(`{}`)
	}
	t := store.Trigger{
		ID:                id,
		OrgID:             orgID,
		DeclaredEventType: b.DeclaredEventType,
		Filter:            filter,
		When:              b.When,
		Inputs:            inputs,
		WorkflowID:        b.WorkflowID,
	}
	if b.SourceID != nil && *b.SourceID != uuid.Nil {
		t.SourceID = uuid.NullUUID{UUID: *b.SourceID, Valid: true}
	}
	if b.EventTypeID != nil && *b.EventTypeID != uuid.Nil {
		t.EventTypeID = uuid.NullUUID{UUID: *b.EventTypeID, Valid: true}
	}
	if b.MappingID != nil && *b.MappingID != uuid.Nil {
		t.MappingID = uuid.NullUUID{UUID: *b.MappingID, Valid: true}
	}
	if b.ScheduleEverySeconds != nil {
		t.ScheduleEverySeconds = sql.NullInt64{Int64: *b.ScheduleEverySeconds, Valid: true}
	}
	return t, nil
}

func (m *Module) triggerNames(ctx context.Context) map[uuid.UUID]string {
	if m.artefacts == nil {
		return map[uuid.UUID]string{}
	}
	list, err := m.artefacts.List(ctx, artefacts.ListFilter{
		OrgID: m.orgID, Kind: artefacts.KindTrigger, IncludeRetired: true,
	})
	if err != nil {
		return map[uuid.UUID]string{}
	}
	out := make(map[uuid.UUID]string, len(list))
	for _, a := range list {
		out[a.ID] = a.Name
	}
	return out
}

func (m *Module) triggerName(ctx context.Context, id uuid.UUID) string {
	if m.artefacts == nil || id == uuid.Nil {
		return ""
	}
	a, err := m.artefacts.Get(ctx, m.orgID, id)
	if err != nil {
		return ""
	}
	return a.Name
}

// armedTriggers filters candidate kind rows to triggers whose base artefact is
// live, published and active, ordered by artefact name.
func (m *Module) armedTriggers(ctx context.Context, orgID string, candidates []store.Trigger) ([]store.Trigger, error) {
	if len(candidates) == 0 {
		return nil, nil
	}
	if err := m.requireArtefacts(); err != nil {
		return nil, err
	}
	active := true
	list, err := m.artefacts.List(ctx, artefacts.ListFilter{
		OrgID: orgID, Kind: artefacts.KindTrigger, Active: &active,
	})
	if err != nil {
		return nil, fmt.Errorf("list trigger artefacts: %w", err)
	}
	byID := make(map[uuid.UUID]artefacts.Artefact, len(list))
	for _, a := range list {
		if a.CurrentVersion > 0 {
			byID[a.ID] = a
		}
	}
	type named struct {
		name string
		row  store.Trigger
	}
	matched := make([]named, 0, len(candidates))
	for _, c := range candidates {
		if a, ok := byID[c.ID]; ok {
			matched = append(matched, named{name: a.Name, row: c})
		}
	}
	slices.SortFunc(matched, func(a, b named) int { return cmp.Compare(a.name, b.name) })
	out := make([]store.Trigger, 0, len(matched))
	for _, item := range matched {
		out = append(out, item.row)
	}
	return out, nil
}

func (m *Module) loadTriggerRecord(ctx context.Context, id uuid.UUID) (triggerRecord, error) {
	if err := m.requireArtefacts(); err != nil {
		return triggerRecord{}, err
	}
	a, err := m.artefacts.Get(ctx, m.orgID, id)
	if err != nil {
		return triggerRecord{}, err
	}
	if a.Kind != artefacts.KindTrigger || a.RetiredAt != nil {
		return triggerRecord{}, artefacts.ErrNotFound
	}
	draft, derr := m.artefacts.Draft(ctx, m.orgID, id)
	hasDraft := derr == nil
	if derr != nil && !errors.Is(derr, artefacts.ErrNoDraft) {
		return triggerRecord{}, derr
	}
	row, err := m.store.Trigger(ctx, m.orgID, id)
	if errors.Is(err, store.ErrNotFound) && hasDraft {
		row, err = triggerRowFromBody(m.orgID, id, draft.Body)
	}
	if err != nil {
		return triggerRecord{}, err
	}
	return triggerRecord{artefact: a, row: row, hasDraft: hasDraft}, nil
}

// mappingFieldsFor reads the declared mapping fields for mappingID, returning
// nil when no mapping is configured.
func (m *Module) mappingFieldsFor(ctx context.Context, mappingID uuid.NullUUID) ([]mapping.Field, error) {
	if !mappingID.Valid || m.mappingStore == nil {
		return nil, nil
	}
	row, err := m.mappingStore.Mapping(ctx, m.orgID, mappingID.UUID)
	if err != nil {
		return nil, err
	}
	var fields []mapping.Field
	if len(row.Fields) > 0 {
		if err := json.Unmarshal(row.Fields, &fields); err != nil {
			return nil, fmt.Errorf("mapping %q fields: %w", row.Name, err)
		}
	}
	return fields, nil
}

// validateTriggerExpressions compiles the trigger's CEL `when` condition and
// `inputs` mappings against mappingFields and the target workflow's declared
// inputs.
func validateTriggerExpressions(when string, inputs map[string]string, mappingFields []mapping.Field, specs map[string]runs.InputSpec) ([]*expr.Program, error) {
	env := expr.NewEnv(mappingFields...)
	var compiled []*expr.Program
	if when != "" {
		prg, err := env.CompileCondition(when)
		if err != nil {
			return nil, huma.Error400BadRequest("invalid when expression: "+err.Error(), &huma.ErrorDetail{Location: "body.when", Message: err.Error()})
		}
		compiled = append(compiled, prg)
	}
	for _, name := range slices.Sorted(maps.Keys(inputs)) {
		wantType := ""
		if specs != nil {
			spec, ok := specs[name]
			if !ok {
				msg := fmt.Sprintf("input %q is not declared by the workflow", name)
				return nil, huma.Error400BadRequest(msg, &huma.ErrorDetail{Location: "body.inputs." + name, Message: msg})
			}
			wantType = spec.Type
		}
		prg, err := env.CompileInput(inputs[name], wantType)
		if err != nil {
			msg := fmt.Sprintf("input %q: %v", name, err)
			return nil, huma.Error400BadRequest(msg, &huma.ErrorDetail{Location: "body.inputs." + name, Message: err.Error()})
		}
		compiled = append(compiled, prg)
	}
	return compiled, nil
}

// triggerDependencies builds the dependency edge list for a trigger artefact:
// its source, event type, any unmatched group lineage, and every event field
// read by its CEL expressions.
func triggerDependencies(t store.Trigger, compiled []*expr.Program, groupID *uuid.UUID) []artefacts.Dependency {
	var deps []artefacts.Dependency
	if t.SourceID.Valid {
		deps = append(deps, artefacts.Dependency{Kind: "source", Ref: t.SourceID.UUID.String()})
	}
	if t.DeclaredEventType != "" {
		deps = append(deps, artefacts.Dependency{Kind: "declared_event_type", Ref: t.DeclaredEventType})
	}
	if t.EventTypeID.Valid {
		deps = append(deps, artefacts.Dependency{Kind: "event_type", Ref: t.EventTypeID.UUID.String()})
	}
	if groupID != nil && *groupID != uuid.Nil {
		deps = append(deps, artefacts.Dependency{Kind: "event_group", Ref: groupID.String()})
	}
	for _, field := range expr.CollectFieldReferences(compiled...) {
		deps = append(deps, artefacts.Dependency{Kind: "event_field", Ref: field})
	}
	return deps
}

func (m *Module) syncTriggerArtefactEdges(ctx context.Context, t store.Trigger, compiled []*expr.Program, groupID *uuid.UUID) error {
	if err := m.requireArtefacts(); err != nil {
		return err
	}
	if err := m.artefacts.SetDependencies(ctx, m.orgID, t.ID, triggerDependencies(t, compiled, groupID)); err != nil {
		return err
	}
	if m.runs != nil && t.WorkflowID != uuid.Nil {
		classes, err := m.runs.WorkflowActionClasses(ctx, m.orgID, t.WorkflowID)
		if err != nil {
			return err
		}
		if err := m.artefacts.SetConsumers(ctx, m.orgID, t.ID, []artefacts.Consumer{{
			ConsumerID:    t.WorkflowID,
			ActionClasses: classes,
		}}); err != nil {
			return err
		}
	}
	return nil
}

// putDraftOver writes or updates a trigger's draft regardless of whether one
// already exists.
func (m *Module) putDraftOver(ctx context.Context, id uuid.UUID, body jsontext.Value, by string) error {
	rev := 0
	if cur, err := m.artefacts.Draft(ctx, m.orgID, id); err == nil {
		rev = cur.Revision
	} else if !errors.Is(err, artefacts.ErrNoDraft) {
		return err
	}
	_, err := m.artefacts.PutDraft(ctx, m.orgID, id, body, by, rev)
	return err
}

// RevertTrigger publishes a new version of a trigger carrying targetVersion's
// body and updates the events.triggers kind row to match.
func (m *Module) RevertTrigger(ctx context.Context, id uuid.UUID, targetVersion int, by string, approvalID *uuid.UUID, expected *int) (triggerRecord, error) {
	if err := m.requireArtefacts(); err != nil {
		return triggerRecord{}, err
	}
	v, err := m.artefacts.Revert(ctx, artefacts.RevertRequest{
		OrgID:           m.orgID,
		ID:              id,
		TargetVersion:   targetVersion,
		AuthorID:        by,
		ApprovalID:      approvalID,
		ExpectedVersion: expected,
	})
	if err != nil {
		return triggerRecord{}, err
	}
	row, err := triggerRowFromBody(m.orgID, id, v.Body)
	if err != nil {
		return triggerRecord{}, err
	}
	fields, err := m.mappingFieldsFor(ctx, row.MappingID)
	if err != nil {
		return triggerRecord{}, err
	}
	var inputs map[string]string
	if len(row.Inputs) > 0 && string(row.Inputs) != "null" {
		_ = json.Unmarshal(row.Inputs, &inputs)
	}
	compiled, _ := validateTriggerExpressions(row.When, inputs, fields, nil)
	if err := m.syncTriggerArtefactEdges(ctx, row, compiled, nil); err != nil {
		return triggerRecord{}, err
	}
	if m.store != nil {
		if err := m.store.UpsertTrigger(ctx, row); err != nil {
			return triggerRecord{}, err
		}
	}
	a, err := m.artefacts.Get(ctx, m.orgID, id)
	if err != nil {
		return triggerRecord{}, err
	}
	return triggerRecord{artefact: a, row: row}, nil
}

func triggerArtefactHTTPError(err error, name string) error {
	switch {
	case errors.Is(err, artefacts.ErrNameTaken), errors.Is(err, store.ErrExists):
		return huma.Error409Conflict("a trigger named " + name + " already exists")
	case errors.Is(err, artefacts.ErrNotFound), errors.Is(err, artefacts.ErrRetired), errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("no such trigger")
	case errors.Is(err, artefacts.ErrVersionConflict):
		return huma.Error409Conflict("the trigger has another version than expected; reload before publishing")
	case errors.Is(err, artefacts.ErrOwnerRequired), errors.Is(err, artefacts.ErrPurposeRequired):
		return huma.Error422UnprocessableEntity(err.Error())
	case errors.Is(err, artefacts.ErrDraftConflict):
		return huma.Error409Conflict("the trigger draft was changed elsewhere; reload it before saving")
	case errors.Is(err, artefacts.ErrNoDraft):
		return huma.Error404NotFound("the trigger has no draft")
	case errors.Is(err, artefacts.ErrPublishRefused):
		return huma.Error403Forbidden(err.Error())
	}
	return huma.Error500InternalServerError("couldn't save the trigger", err)
}
