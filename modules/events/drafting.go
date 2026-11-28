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
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/expr"
	"github.com/archie-platform/archie-core/modules/events/internal/mapping"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

// Group is a set of unmatched events that share a key, with the trigger it
// proposes.
type Group struct {
	ID uuid.UUID
	// SourceID is the source whose events the group collects, and Source its
	// label.
	SourceID          uuid.UUID
	Source            string
	DeclaredEventType string
	Filter            map[string]string
	Count             int64
	FirstSeen         time.Time
	LastSeen          time.Time
}

// Group returns the group id names, whether a trigger now covers it.
func (m *Module) Group(ctx context.Context, id uuid.UUID) (Group, bool, error) {
	g, ok, err := m.store.GroupByID(ctx, m.orgID, id)
	if err != nil || !ok {
		return Group{}, false, err
	}
	var filter map[string]string
	if err := json.Unmarshal(g.Filter, &filter); err != nil {
		return Group{}, false, fmt.Errorf("group %s filter: %w", id, err)
	}
	src, err := m.store.Source(ctx, m.orgID, g.SourceID)
	if err != nil {
		return Group{}, false, fmt.Errorf("group %s source: %w", id, err)
	}
	return Group{
		ID: g.ID, SourceID: g.SourceID, Source: src.Label, DeclaredEventType: g.DeclaredEventType, Filter: filter,
		Count: g.Count, FirstSeen: g.FirstSeen, LastSeen: g.LastSeen,
	}, true, nil
}

// Stored is an event as a run receives it: its id, its indexed fields, and the
// run input a trigger would have started a run with.
type Stored struct {
	ID                uuid.UUID
	SourceID          uuid.UUID
	DeclaredEventType string
	OccurredAt        time.Time
	ReceivedAt        time.Time
	Fields            jsontext.Value
	Body              jsontext.Value
	Input             jsontext.Value
}

// GroupEvents returns up to limit stored events of a group, newest first.
func (m *Module) GroupEvents(ctx context.Context, id uuid.UUID, limit int) ([]Stored, error) {
	rows, err := m.store.GroupEvents(ctx, m.orgID, id, limit)
	if err != nil {
		return nil, err
	}
	out := make([]Stored, 0, len(rows))
	for _, e := range rows {
		out = append(out, Stored{
			ID:                e.ID,
			SourceID:          e.SourceID.UUID,
			DeclaredEventType: e.DeclaredEventType,
			OccurredAt:        e.OccurredAt.Time,
			ReceivedAt:        e.ReceivedAt,
			Fields:            e.Fields,
			Body:              e.Body,
			Input:             runInput(e),
		})
	}
	return out, nil
}

// Replayed records that a run for a proposed trigger replayed an event, so the
// run's trail names that event as its origin. label is the trigger's name.
func (m *Module) Replayed(ctx context.Context, eventID uuid.UUID, label string, runID uuid.UUID) error {
	return m.store.RecordReplay(ctx, eventID, label, runID)
}

// TriggerNamed returns the id of the live trigger with the name, if there is
// one.
func (m *Module) TriggerNamed(ctx context.Context, name string) (uuid.UUID, bool, error) {
	if err := m.requireArtefacts(); err != nil {
		return uuid.Nil, false, err
	}
	a, err := m.artefacts.ByName(ctx, m.orgID, artefacts.KindTrigger, name)
	if errors.Is(err, artefacts.ErrNotFound) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return a.ID, true, nil
}

// TriggerSpec is an event trigger to save. The caller chooses its ID, so
// saving it again replaces it instead of adding a second trigger.
type TriggerSpec struct {
	ID                uuid.UUID
	Name              string
	Owner             string
	Purpose           string
	SourceID          uuid.UUID
	DeclaredEventType string
	Filter            map[string]string
	When              string
	Inputs            map[string]string
	WithinSeconds     *int64
	EventTypeID       *uuid.UUID
	MappingID         *uuid.UUID
	GroupID           *uuid.UUID
	// WorkflowID is the workflow the trigger starts.
	WorkflowID       uuid.UUID
	ActionClasses    []string
	EndCondition     jsontext.Value
	ReviewAt         *time.Time
	AuthorID         string
	ApprovalID       *uuid.UUID
	OriginRunID      *uuid.UUID
	OriginDecisionID *uuid.UUID
}

// SaveTrigger creates or replaces an event trigger and publishes it as an
// artefact version.
func (m *Module) SaveTrigger(ctx context.Context, t TriggerSpec) error {
	row, compiled, err := m.prepareSaveTrigger(ctx, t)
	if err != nil {
		return err
	}
	body, err := encodeTriggerBodyWithGroup(row, t.GroupID)
	if err != nil {
		return err
	}
	if _, err := m.artefacts.Ensure(ctx, artefacts.CreateRequest{
		ID: t.ID, OrgID: m.orgID, Kind: artefacts.KindTrigger, Name: t.Name,
		Owner: t.Owner, Purpose: t.Purpose, Active: true,
		EndCondition: t.EndCondition, ReviewAt: t.ReviewAt,
		OriginRunID: t.OriginRunID, OriginApprovalID: t.ApprovalID, OriginDecisionID: t.OriginDecisionID,
	}); err != nil {
		return err
	}
	if err := m.syncTriggerEdges(ctx, row, compiled, t.GroupID, t.ActionClasses); err != nil {
		return err
	}
	active := true
	author := t.AuthorID
	if author == "" {
		author = t.Owner
	}
	if _, err := m.artefacts.Publish(ctx, artefacts.PublishRequest{
		OrgID: m.orgID, ID: t.ID, Body: body, AuthorID: author,
		ApprovalID: t.ApprovalID, Owner: t.Owner, Purpose: t.Purpose, Active: &active,
	}); err != nil {
		return err
	}
	if m.store != nil {
		return m.store.UpsertTrigger(ctx, row)
	}
	return nil
}

func (m *Module) prepareSaveTrigger(ctx context.Context, t TriggerSpec) (store.Trigger, []*expr.Program, error) {
	if t.ID == uuid.Nil || !validName.MatchString(t.Name) || t.SourceID == uuid.Nil || t.DeclaredEventType == "" || t.WorkflowID == uuid.Nil {
		return store.Trigger{}, nil, fmt.Errorf("a trigger needs an id, a lowercase name, a source, a declared event type and a workflow")
	}
	if err := m.requireArtefacts(); err != nil {
		return store.Trigger{}, nil, err
	}
	if m.runs != nil {
		if err := m.runs.CheckTriggerWithInputs(ctx, m.orgID, t.WorkflowID, slices.Collect(maps.Keys(t.Inputs))...); err != nil {
			return store.Trigger{}, nil, err
		}
	}
	row, err := triggerRowFromSpec(m.orgID, t)
	if err != nil {
		return store.Trigger{}, nil, err
	}
	mappingRow, specs, err := m.loadMappingAndSpecs(ctx, row.MappingID, row.WorkflowID)
	if err != nil {
		return store.Trigger{}, nil, err
	}
	var mappingFields []mapping.Field
	if mappingRow != nil && len(mappingRow.Fields) > 0 {
		if err := json.Unmarshal(mappingRow.Fields, &mappingFields); err != nil {
			return store.Trigger{}, nil, fmt.Errorf("mapping %q fields: %w", mappingRow.Name, err)
		}
	}
	compiled, err := validateTriggerExpressions(row.When, t.Inputs, mappingFields, specs)
	if err != nil {
		return store.Trigger{}, nil, err
	}
	return row, compiled, nil
}

func (m *Module) syncTriggerEdges(ctx context.Context, row store.Trigger, compiled []*expr.Program, groupID *uuid.UUID, explicitClasses []string) error {
	if len(explicitClasses) == 0 {
		return m.syncTriggerArtefactEdges(ctx, row, compiled, groupID)
	}
	if err := m.artefacts.SetDependencies(ctx, m.orgID, row.ID, triggerDependencies(row, compiled, groupID)); err != nil {
		return err
	}
	if row.WorkflowID != uuid.Nil {
		return m.artefacts.SetConsumers(ctx, m.orgID, row.ID, []artefacts.Consumer{{
			ConsumerID:    row.WorkflowID,
			ActionClasses: explicitClasses,
		}})
	}
	return nil
}

func triggerRowFromSpec(orgID string, t TriggerSpec) (store.Trigger, error) {
	filter, err := json.Marshal(t.Filter)
	if err != nil {
		return store.Trigger{}, fmt.Errorf("encode filter: %w", err)
	}
	if len(filter) == 0 || string(filter) == "null" {
		filter = jsontext.Value(`{}`)
	}
	inputs, err := json.Marshal(t.Inputs)
	if err != nil {
		return store.Trigger{}, fmt.Errorf("encode inputs: %w", err)
	}
	if len(inputs) == 0 || string(inputs) == "null" {
		inputs = jsontext.Value(`{}`)
	}
	row := store.Trigger{
		ID: t.ID, OrgID: orgID, SourceID: uuid.NullUUID{UUID: t.SourceID, Valid: t.SourceID != uuid.Nil},
		DeclaredEventType: t.DeclaredEventType, Filter: filter, When: strings.TrimSpace(t.When),
		Inputs: inputs, WorkflowID: t.WorkflowID,
	}
	if t.EventTypeID != nil && *t.EventTypeID != uuid.Nil {
		row.EventTypeID = uuid.NullUUID{UUID: *t.EventTypeID, Valid: true}
	}
	if t.WithinSeconds != nil && *t.WithinSeconds > 0 {
		row.WithinSeconds = sql.NullInt64{Int64: *t.WithinSeconds, Valid: true}
	}
	if t.MappingID != nil && *t.MappingID != uuid.Nil {
		row.MappingID = uuid.NullUUID{UUID: *t.MappingID, Valid: true}
	}
	return row, nil
}

// DryRunMatch is one stored event matched during a trigger dry-run preview.
type DryRunMatch struct {
	EventID           uuid.UUID      `json:"event_id"`
	SourceID          uuid.UUID      `json:"source_id,omitzero"`
	DeclaredEventType string         `json:"declared_event_type"`
	ReceivedAt        time.Time      `json:"received_at"`
	Inputs            map[string]any `json:"inputs,omitzero"`
	RunInput          jsontext.Value `json:"run_input,omitzero"`
	Failure           string         `json:"failure,omitzero"`
}

// DryRunPreview summarizes what a candidate or drafted trigger would have
// matched across stored events.
type DryRunPreview struct {
	Evaluated int           `json:"evaluated"`
	Matched   int           `json:"matched"`
	Events    []DryRunMatch `json:"events"`
}

// TriggerPreviewRequest describes an unsaved trigger candidate for previewing
// against stored events (by group or by source/event type).
type TriggerPreviewRequest struct {
	SourceID          uuid.UUID
	DeclaredEventType string
	GroupID           *uuid.UUID
	EventTypeID       *uuid.UUID
	MappingID         *uuid.UUID
	WorkflowID        uuid.UUID
	Filter            map[string]string
	When              string
	Inputs            map[string]string
	Limit             int
}

// PreviewTrigger evaluates an unsaved trigger specification against recent
// stored events and returns the dry-run matches.
func (m *Module) PreviewTrigger(ctx context.Context, req TriggerPreviewRequest) (DryRunPreview, error) {
	row, err := triggerRowFromSpec(m.orgID, TriggerSpec{
		SourceID:          req.SourceID,
		DeclaredEventType: req.DeclaredEventType,
		EventTypeID:       req.EventTypeID,
		MappingID:         req.MappingID,
		WorkflowID:        req.WorkflowID,
		Filter:            req.Filter,
		When:              req.When,
		Inputs:            req.Inputs,
	})
	if err != nil {
		return DryRunPreview{}, err
	}
	if req.GroupID != nil && *req.GroupID != uuid.Nil {
		return m.previewGroupRow(ctx, row, *req.GroupID, req.Limit)
	}
	return m.dryRunRow(ctx, row, req.Limit)
}

func (m *Module) previewGroupRow(ctx context.Context, row store.Trigger, groupID uuid.UUID, limit int) (DryRunPreview, error) {
	mappingRow, specs, err := m.loadMappingAndSpecs(ctx, row.MappingID, row.WorkflowID)
	if err != nil {
		return DryRunPreview{}, err
	}
	var events []store.Event
	if m.store != nil {
		events, err = m.store.GroupEvents(ctx, m.orgID, groupID, normalizePreviewLimit(limit))
		if err != nil {
			return DryRunPreview{}, err
		}
	}
	return m.previewOverEvents(ctx, row, events, mappingRow, specs)
}

func (m *Module) dryRunRow(ctx context.Context, t store.Trigger, limit int) (DryRunPreview, error) {
	mappingRow, specs, err := m.loadMappingAndSpecs(ctx, t.MappingID, t.WorkflowID)
	if err != nil {
		return DryRunPreview{}, err
	}
	var events []store.Event
	if m.store != nil {
		events, err = m.store.PreviewEvents(ctx, m.orgID, caller(ctx), t.SourceID, t.DeclaredEventType, normalizePreviewLimit(limit))
		if err != nil {
			return DryRunPreview{}, err
		}
	}
	return m.previewOverEvents(ctx, t, events, mappingRow, specs)
}

func (m *Module) loadMappingAndSpecs(ctx context.Context, mappingID uuid.NullUUID, workflowID uuid.UUID) (*store.Mapping, map[string]runs.InputSpec, error) {
	var mappingRow *store.Mapping
	if mappingID.Valid && m.store != nil {
		mr, err := m.store.Mapping(ctx, m.orgID, mappingID.UUID)
		if err != nil {
			return nil, nil, err
		}
		mappingRow = &mr
	}
	var specs map[string]runs.InputSpec
	if m.runs != nil && workflowID != uuid.Nil {
		specs, _ = m.runs.WorkflowInputs(ctx, m.orgID, workflowID)
	}
	return mappingRow, specs, nil
}

func (m *Module) previewOverEvents(ctx context.Context, t store.Trigger, events []store.Event, mappingRow *store.Mapping, specs map[string]runs.InputSpec) (DryRunPreview, error) {
	var mappingFields []mapping.Field
	if mappingRow != nil && len(mappingRow.Fields) > 0 {
		if err := json.Unmarshal(mappingRow.Fields, &mappingFields); err != nil {
			return DryRunPreview{}, fmt.Errorf("decode mapping %s fields: %w", mappingRow.ID, err)
		}
	}
	var inputMap map[string]string
	if len(t.Inputs) > 0 && string(t.Inputs) != "null" {
		if err := json.Unmarshal(t.Inputs, &inputMap); err != nil {
			return DryRunPreview{}, err
		}
	}
	if _, err := validateTriggerExpressions(t.When, inputMap, mappingFields, specs); err != nil {
		return DryRunPreview{}, err
	}
	preview := DryRunPreview{Evaluated: len(events), Events: []DryRunMatch{}}
	for _, e := range events {
		res := m.evaluateTrigger(ctx, e, t, mappingRow, nil, specs)
		if !res.matched {
			continue
		}
		preview.Matched++
		match := DryRunMatch{
			EventID:           e.ID,
			SourceID:          e.SourceID.UUID,
			DeclaredEventType: e.DeclaredEventType,
			ReceivedAt:        e.ReceivedAt,
			Inputs:            res.mappedInputs,
			RunInput:          res.input,
		}
		if res.why != nil {
			match.Failure = res.why.Code
			if res.why.Detail != "" {
				match.Failure += ": " + res.why.Detail
			}
		}
		preview.Events = append(preview.Events, match)
	}
	return preview, nil
}

func normalizePreviewLimit(limit int) int {
	if limit <= 0 {
		return 50
	}
	if limit > 500 {
		return 500
	}
	return limit
}

// RunTriggerForEvents evaluates spec against each stored event and starts the
// trigger's workflow for every event whose filter and CEL condition match,
// recording replay lineage.
func (m *Module) RunTriggerForEvents(ctx context.Context, spec TriggerSpec, evs []Stored) (int, error) {
	if m.runs == nil || len(evs) == 0 {
		return 0, nil
	}
	row, err := triggerRowFromSpec(m.orgID, spec)
	if err != nil {
		return 0, err
	}
	mappingRow, specs, err := m.loadMappingAndSpecs(ctx, row.MappingID, row.WorkflowID)
	if err != nil {
		return 0, err
	}
	var started int
	for _, se := range evs {
		if m.replayEvent(ctx, spec, row, se, mappingRow, specs) {
			started++
		}
	}
	return started, nil
}

func (m *Module) replayEvent(ctx context.Context, spec TriggerSpec, row store.Trigger, se Stored, mappingRow *store.Mapping, specs map[string]runs.InputSpec) bool {
	e := store.Event{
		ID:                se.ID,
		OrgID:             m.orgID,
		SourceID:          uuid.NullUUID{UUID: spec.SourceID, Valid: spec.SourceID != uuid.Nil},
		DeclaredEventType: cmp.Or(se.DeclaredEventType, spec.DeclaredEventType),
		OccurredAt:        sql.NullTime{Time: se.OccurredAt, Valid: !se.OccurredAt.IsZero()},
		ReceivedAt:        se.ReceivedAt,
		Fields:            se.Fields,
		Body:              se.Body,
	}
	res := m.evaluateTrigger(ctx, e, row, mappingRow, nil, specs)
	if !res.matched || res.why != nil {
		return false
	}
	input := res.input
	if len(input) == 0 {
		input = se.Input
	}
	runID, err := m.runs.Start(ctx, runs.StartRequest{
		OrgID:      m.orgID,
		WorkflowID: spec.WorkflowID,
		Key:        fmt.Sprintf("proposal:%s:%s", spec.ID, se.ID),
		Input:      input,
	})
	if err != nil {
		m.log.WarnContext(ctx, "replay matched event for trigger failed", "event", se.ID, "trigger", spec.Name, "error", err)
		return false
	}
	if m.store != nil {
		if err := m.Replayed(ctx, se.ID, spec.Name, runID); err != nil {
			m.log.WarnContext(ctx, "record replay of event", "event", se.ID, "run", runID, "error", err)
		}
	}
	return true
}

// ValidateTriggerExpressions compiles a trigger's CEL `when` and `inputs`
// expressions against an optional mapping and workflow input specs, returning
// the referenced `event.fields` paths on success.
func (m *Module) ValidateTriggerExpressions(ctx context.Context, when string, inputs map[string]string, mappingID *uuid.UUID, specs map[string]runs.InputSpec) ([]string, error) {
	var id uuid.NullUUID
	if mappingID != nil && *mappingID != uuid.Nil {
		id = uuid.NullUUID{UUID: *mappingID, Valid: true}
	}
	fields, err := m.mappingFieldsFor(ctx, id)
	if err != nil {
		return nil, err
	}
	compiled, err := validateTriggerExpressions(when, inputs, fields, specs)
	if err != nil {
		return nil, err
	}
	return expr.CollectFieldReferences(compiled...), nil
}

// BuildCELCondition renders a group filter into a canonical CEL `when`
// condition, using sampleFields to type numbers and booleans where present.
func BuildCELCondition(filter map[string]string, sampleFields jsontext.Value) string {
	return expr.BuildConditionFromFilter(filter, sampleFields)
}

// SuggestWorkflowInputs returns initial CEL expressions mapping event data onto
// declared workflow inputs.
func SuggestWorkflowInputs(declared, filter map[string]string, sampleFields jsontext.Value) map[string]string {
	return expr.SuggestInputs(declared, filter, sampleFields)
}

// TargetCandidate identifies a target entity referenced by an event so callers
// can query connectors for owner metadata.
type TargetCandidate struct {
	Kind string
	ID   string
}

var targetFieldKinds = map[string]string{
	"host":        "host",
	"hostname":    "host",
	"node":        "host",
	"instance":    "host",
	"server":      "host",
	"service":     "service",
	"app":         "service",
	"application": "service",
	"cmdb_ci":     "service",
	"ci":          "service",
	"repo":        "repository",
	"repository":  "repository",
	"cluster":     "cluster",
	"namespace":   "namespace",
	"deployment":  "deployment",
	"target":      "",
	"resource":    "",
	"entity":      "",
}

// ExtractTargetCandidates extracts plausible connector targets from an event's
// filter and sample fields, deduplicated and in deterministic order.
func ExtractTargetCandidates(filter map[string]string, sampleFields jsontext.Value) []TargetCandidate {
	seen := make(map[TargetCandidate]struct{})
	var out []TargetCandidate
	add := func(key, raw string) {
		val := strings.TrimSpace(raw)
		if val == "" {
			return
		}
		norm := strings.ToLower(strings.TrimSpace(key))
		if i := strings.LastIndex(norm, "."); i >= 0 {
			norm = norm[i+1:]
		}
		kind, ok := targetFieldKinds[norm]
		if !ok {
			return
		}
		c := TargetCandidate{Kind: kind, ID: val}
		if _, exists := seen[c]; !exists {
			seen[c] = struct{}{}
			out = append(out, c)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(filter)) {
		add(k, filter[k])
	}
	fields := expr.DecodeJSONMap(sampleFields)
	for _, k := range slices.Sorted(maps.Keys(fields)) {
		if s, ok := fields[k].(string); ok {
			add(k, s)
		}
	}
	return out
}
