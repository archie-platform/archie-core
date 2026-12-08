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

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/events/internal/cron"
	"github.com/archie-platform/archie-core/modules/events/internal/expr"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

// ScheduleBody is the versioned JSON payload stored in proposals.artefact_versions
// and proposals.artefact_drafts for a schedule artefact.
type ScheduleBody struct {
	Kind         string            `json:"kind"`
	Cron         string            `json:"cron,omitzero"`
	EverySeconds *int64            `json:"every_seconds,omitzero"`
	AtTime       *time.Time        `json:"at_time,omitzero"`
	TimeZone     string            `json:"time_zone,omitzero"`
	WorkflowID   uuid.UUID         `json:"workflow_id"`
	Inputs       map[string]string `json:"inputs,omitzero"`
	NextRunAt    *time.Time        `json:"next_run_at,omitzero"`
}

// ScheduleSpec is a recurring or one-shot schedule to draft or publish as an
// artefacts.KindSchedule artefact backed by events.schedules.
type ScheduleSpec struct {
	ID               uuid.UUID
	Name             string
	Owner            string
	Purpose          string
	Kind             string
	Cron             string
	EverySeconds     int64
	At               *time.Time
	TimeZone         string
	WorkflowID       uuid.UUID
	Inputs           map[string]string
	ActionClasses    []string
	EndCondition     jsontext.Value
	ReviewAt         *time.Time
	AuthorID         string
	ApprovalID       *uuid.UUID
	OriginRunID      *uuid.UUID
	OriginDecisionID *uuid.UUID
}

type scheduleRecord struct {
	artefact artefacts.Artefact
	row      store.Schedule
	hasDraft bool
}

func (r scheduleRecord) status() string {
	switch {
	case r.artefact.CurrentVersion == 0 || (!r.artefact.Active && r.hasDraft):
		return "pending_approval"
	case !r.artefact.Active:
		return "paused"
	}
	return "armed"
}

// ScheduleNamed returns the id of the live schedule with the name, if there is
// one.
func (m *Module) ScheduleNamed(ctx context.Context, name string) (uuid.UUID, bool, error) {
	if err := m.requireArtefacts(); err != nil {
		return uuid.Nil, false, err
	}
	a, err := m.artefacts.ByName(ctx, m.orgID, artefacts.KindSchedule, name)
	if errors.Is(err, artefacts.ErrNotFound) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return a.ID, true, nil
}

// SaveSchedule creates or updates a schedule artefact, validates its timing and
// workflow, syncs its dependency/consumer edges, publishes a version (subject
// to owner, purpose, and R57 judgement), and updates events.schedules.
func (m *Module) SaveSchedule(ctx context.Context, s ScheduleSpec) error {
	row, body, compiled, err := m.prepareSchedule(ctx, s, time.Now().UTC())
	if err != nil {
		return err
	}
	if _, err := m.artefacts.Ensure(ctx, artefacts.CreateRequest{
		ID: s.ID, OrgID: m.orgID, Kind: artefacts.KindSchedule, Name: s.Name,
		Owner: s.Owner, Purpose: s.Purpose, Active: true,
		EndCondition: s.EndCondition, ReviewAt: s.ReviewAt,
		OriginRunID: s.OriginRunID, OriginApprovalID: s.ApprovalID, OriginDecisionID: s.OriginDecisionID,
	}); err != nil {
		return err
	}
	if err := m.syncScheduleEdges(ctx, row, compiled, s.ActionClasses); err != nil {
		return err
	}
	active := true
	author := cmp.Or(s.AuthorID, s.Owner)
	if _, err := m.artefacts.Publish(ctx, artefacts.PublishRequest{
		OrgID: m.orgID, ID: s.ID, Body: body, AuthorID: author,
		ApprovalID: s.ApprovalID, Owner: s.Owner, Purpose: s.Purpose, Active: &active,
	}); err != nil {
		return err
	}
	if m.store != nil {
		return m.writeSchedule(ctx, row)
	}
	return nil
}

// writeSchedule saves a schedule row and wakes the schedule check, so a change
// to the next due time takes effect without waiting for the fallback.
func (m *Module) writeSchedule(ctx context.Context, row store.Schedule) error {
	if err := m.store.UpsertSchedule(ctx, row); err != nil {
		return err
	}
	m.wakeSchedules()
	return nil
}

// disarmSchedule clears a schedule's next run and wakes the schedule check.
func (m *Module) disarmSchedule(ctx context.Context, id uuid.UUID) error {
	if err := m.store.ClearScheduleNextRun(ctx, m.orgID, id); err != nil {
		return err
	}
	m.wakeSchedules()
	return nil
}

// wakeSchedules tells the Work loop to recompute the next due time. It runs
// only after the store call returned, so the loop never reads uncommitted
// state, and it never blocks: a pending signal already covers this one.
func (m *Module) wakeSchedules() {
	select {
	case m.scheduleWake <- struct{}{}:
	default:
	}
}

func (m *Module) prepareSchedule(ctx context.Context, s ScheduleSpec, now time.Time) (store.Schedule, jsontext.Value, []*expr.Program, error) {
	if s.ID == uuid.Nil || !validName.MatchString(s.Name) || s.WorkflowID == uuid.Nil {
		return store.Schedule{}, nil, nil, fmt.Errorf("a schedule needs an id, a lowercase name and a workflow")
	}
	if err := m.requireArtefacts(); err != nil {
		return store.Schedule{}, nil, nil, err
	}
	if len(s.EndCondition) > 0 && !s.EndCondition.IsValid() {
		return store.Schedule{}, nil, nil, fmt.Errorf("end_condition must be valid JSON")
	}
	spec := normalizedCronSpec(s)
	if err := spec.Validate(); err != nil {
		return store.Schedule{}, nil, nil, err
	}
	var specs map[string]runs.InputSpec
	if m.runs != nil {
		if err := m.runs.CheckTriggerWithInputs(ctx, m.orgID, s.WorkflowID, slices.Collect(maps.Keys(s.Inputs))...); err != nil {
			return store.Schedule{}, nil, nil, err
		}
		specs, _ = m.runs.WorkflowInputs(ctx, m.orgID, s.WorkflowID)
	}
	compiled, err := validateScheduleExpressions(s.Inputs, specs)
	if err != nil {
		return store.Schedule{}, nil, nil, err
	}
	row, err := scheduleRowFromSpec(m.orgID, s, spec, now)
	if err != nil {
		return store.Schedule{}, nil, nil, err
	}
	body, err := encodeScheduleBody(row)
	if err != nil {
		return store.Schedule{}, nil, nil, err
	}
	return row, body, compiled, nil
}

func normalizedCronSpec(s ScheduleSpec) cron.Spec {
	kind := s.Kind
	if kind == "" {
		switch {
		case strings.TrimSpace(s.Cron) != "":
			kind = cron.KindCron
		case s.EverySeconds > 0:
			kind = cron.KindInterval
		case s.At != nil:
			kind = cron.KindOnce
		}
	}
	return cron.Spec{
		Kind:         kind,
		Cron:         strings.TrimSpace(s.Cron),
		EverySeconds: s.EverySeconds,
		At:           s.At,
		TimeZone:     cmp.Or(strings.TrimSpace(s.TimeZone), "UTC"),
	}
}

func scheduleRowFromSpec(orgID string, s ScheduleSpec, spec cron.Spec, now time.Time) (store.Schedule, error) {
	inputs, err := json.Marshal(s.Inputs)
	if err != nil {
		return store.Schedule{}, fmt.Errorf("encode schedule inputs: %w", err)
	}
	if len(inputs) == 0 || string(inputs) == "null" {
		inputs = jsontext.Value(`{}`)
	}
	nextAt, hasNext, err := spec.Next(now)
	if err != nil {
		return store.Schedule{}, err
	}
	row := store.Schedule{
		ID:         s.ID,
		OrgID:      orgID,
		Kind:       spec.Kind,
		Cron:       spec.Cron,
		TimeZone:   spec.TimeZone,
		WorkflowID: s.WorkflowID,
		Inputs:     inputs,
	}
	if spec.EverySeconds > 0 {
		row.EverySeconds = sql.NullInt64{Int64: spec.EverySeconds, Valid: true}
	}
	if spec.At != nil {
		row.AtTime = sql.NullTime{Time: spec.At.UTC(), Valid: true}
	}
	if hasNext {
		row.NextRunAt = sql.NullTime{Time: nextAt, Valid: true}
	}
	return row, nil
}

func encodeScheduleBody(sc store.Schedule) (jsontext.Value, error) {
	b := ScheduleBody{
		Kind:       sc.Kind,
		Cron:       sc.Cron,
		TimeZone:   sc.TimeZone,
		WorkflowID: sc.WorkflowID,
	}
	if sc.EverySeconds.Valid {
		v := sc.EverySeconds.Int64
		b.EverySeconds = &v
	}
	if sc.AtTime.Valid {
		v := sc.AtTime.Time
		b.AtTime = &v
	}
	if sc.NextRunAt.Valid {
		v := sc.NextRunAt.Time
		b.NextRunAt = &v
	}
	if len(sc.Inputs) > 0 && string(sc.Inputs) != "null" && string(sc.Inputs) != "{}" {
		if err := json.Unmarshal(sc.Inputs, &b.Inputs); err != nil {
			return nil, fmt.Errorf("decode schedule inputs: %w", err)
		}
	}
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, fmt.Errorf("encode schedule body: %w", err)
	}
	return raw, nil
}

func scheduleRowFromBody(orgID string, id uuid.UUID, raw jsontext.Value) (store.Schedule, error) {
	var b ScheduleBody
	if err := json.Unmarshal(raw, &b); err != nil {
		return store.Schedule{}, fmt.Errorf("decode schedule body: %w", err)
	}
	inputs, err := json.Marshal(b.Inputs)
	if err != nil {
		return store.Schedule{}, fmt.Errorf("encode schedule inputs: %w", err)
	}
	if len(inputs) == 0 || string(inputs) == "null" {
		inputs = jsontext.Value(`{}`)
	}
	row := store.Schedule{
		ID:         id,
		OrgID:      orgID,
		Kind:       cmp.Or(b.Kind, cron.KindCron),
		Cron:       b.Cron,
		TimeZone:   cmp.Or(b.TimeZone, "UTC"),
		WorkflowID: b.WorkflowID,
		Inputs:     inputs,
	}
	if b.EverySeconds != nil {
		row.EverySeconds = sql.NullInt64{Int64: *b.EverySeconds, Valid: true}
	}
	if b.AtTime != nil {
		row.AtTime = sql.NullTime{Time: b.AtTime.UTC(), Valid: true}
	}
	if b.NextRunAt != nil {
		row.NextRunAt = sql.NullTime{Time: b.NextRunAt.UTC(), Valid: true}
	}
	return row, nil
}

func (m *Module) syncScheduleEdges(ctx context.Context, row store.Schedule, compiled []*expr.Program, explicitClasses []string) error {
	if err := m.requireArtefacts(); err != nil {
		return err
	}
	var deps []artefacts.Dependency
	for _, field := range expr.CollectFieldReferences(compiled...) {
		deps = append(deps, artefacts.Dependency{Kind: "event_field", Ref: field})
	}
	if err := m.artefacts.SetDependencies(ctx, m.orgID, row.ID, deps); err != nil {
		return err
	}
	if row.WorkflowID == uuid.Nil {
		return nil
	}
	classes := explicitClasses
	if len(classes) == 0 && m.runs != nil {
		var err error
		if classes, err = m.runs.WorkflowActionClasses(ctx, m.orgID, row.WorkflowID); err != nil {
			return err
		}
	}
	return m.artefacts.SetConsumers(ctx, m.orgID, row.ID, []artefacts.Consumer{{
		ConsumerID:    row.WorkflowID,
		ActionClasses: classes,
	}})
}

func (m *Module) loadScheduleRecord(ctx context.Context, id uuid.UUID) (scheduleRecord, error) {
	a, row, hasDraft, err := loadArtefactKind(ctx, m, artefacts.KindSchedule, id, m.store.Schedule, scheduleRowFromBody)
	if err != nil {
		return scheduleRecord{}, err
	}
	return scheduleRecord{artefact: a, row: row, hasDraft: hasDraft}, nil
}

func scheduleArtefactHTTPError(err error, name string) error {
	switch {
	case errors.Is(err, artefacts.ErrNameTaken):
		return huma.Error409Conflict("a schedule named " + name + " already exists")
	case errors.Is(err, artefacts.ErrNotFound), errors.Is(err, artefacts.ErrRetired), errors.Is(err, store.ErrNotFound):
		return huma.Error404NotFound("no such schedule")
	case errors.Is(err, artefacts.ErrVersionConflict):
		return huma.Error409Conflict("the schedule has another version than expected; reload before publishing")
	case errors.Is(err, artefacts.ErrOwnerRequired), errors.Is(err, artefacts.ErrPurposeRequired):
		return huma.Error422UnprocessableEntity(err.Error())
	case errors.Is(err, artefacts.ErrDraftConflict):
		return huma.Error409Conflict("the schedule draft was changed elsewhere; reload it before saving")
	case errors.Is(err, artefacts.ErrDraftExists):
		return huma.Error409Conflict("the schedule has an unsaved draft (" + err.Error() + "); send draft_revision to publish over it, or discard_draft to throw it away")
	case errors.Is(err, artefacts.ErrNoDraft):
		return huma.Error404NotFound("the schedule has no draft")
	case errors.Is(err, artefacts.ErrPublishRefused):
		return huma.Error403Forbidden(err.Error())
	case errors.Is(err, cron.ErrInvalidSpec):
		return huma.Error400BadRequest(err.Error())
	}
	return huma.Error500InternalServerError("couldn't save the schedule", err)
}
