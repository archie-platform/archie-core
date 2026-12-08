package events

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/events/internal/cron"
	"github.com/archie-platform/archie-core/modules/events/internal/expr"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runs"
)

func (m *Module) registerSchedules(api huma.API) {
	tags := []string{"Schedules"}
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindSchedule), huma.Operation{
		OperationID: "list-schedules", Method: http.MethodGet, Path: "/api/schedules",
		Summary: "List schedules", Tags: tags,
	}, m.schedules)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindSchedule), huma.Operation{
		OperationID: "get-schedule", Method: http.MethodGet, Path: "/api/schedules/{id}",
		Summary: "Get a schedule with its cron timing, next run and artefact record", Tags: tags,
	}, m.getSchedule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionCreate, governance.KindSchedule), huma.Operation{
		OperationID: "create-schedule", Method: http.MethodPost, Path: "/api/schedules",
		Summary: "Create a cron, interval or one-shot schedule", Tags: tags, DefaultStatus: http.StatusCreated,
	}, m.createSchedule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSchedule), huma.Operation{
		OperationID: "put-schedule", Method: http.MethodPut, Path: "/api/schedules/{id}",
		Summary: "Update a schedule", Tags: tags,
	}, m.putSchedule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionDelete, governance.KindSchedule), huma.Operation{
		OperationID: "delete-schedule", Method: http.MethodDelete, Path: "/api/schedules/{id}",
		Summary: "Retire a schedule", Tags: tags,
	}, m.deleteSchedule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionApprove, governance.KindSchedule), huma.Operation{
		OperationID: "approve-schedule", Method: http.MethodPost, Path: "/api/schedules/{id}/approve",
		Summary: "Approve a pending schedule and publish it", Tags: tags,
	}, m.approveSchedule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSchedule), huma.Operation{
		OperationID: "pause-schedule", Method: http.MethodPost, Path: "/api/schedules/{id}/pause",
		Summary: "Pause a schedule", Tags: tags,
	}, m.pauseSchedule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSchedule), huma.Operation{
		OperationID: "resume-schedule", Method: http.MethodPost, Path: "/api/schedules/{id}/resume",
		Summary: "Resume a paused schedule", Tags: tags,
	}, m.resumeSchedule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSchedule), huma.Operation{
		OperationID: "revert-schedule", Method: http.MethodPost, Path: "/api/schedules/{id}/revert",
		Summary: "Revert a schedule to an earlier published version", Tags: tags,
	}, m.revertSchedule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindSchedule), huma.Operation{
		OperationID: "get-schedule-draft", Method: http.MethodGet, Path: "/api/schedules/{id}/draft",
		Summary: "Get a schedule's unpublished draft", Tags: tags,
	}, m.getScheduleDraft)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSchedule), huma.Operation{
		OperationID: "put-schedule-draft", Method: http.MethodPut, Path: "/api/schedules/{id}/draft",
		Summary: "Save a schedule's unpublished draft", Tags: tags,
	}, m.putScheduleDraft)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSchedule), huma.Operation{
		OperationID: "discard-schedule-draft", Method: http.MethodDelete, Path: "/api/schedules/{id}/draft",
		Summary: "Discard a schedule's unpublished draft", Tags: tags,
	}, m.discardScheduleDraft)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindSchedule), huma.Operation{
		OperationID: "list-schedule-runs", Method: http.MethodGet, Path: "/api/schedules/{id}/runs",
		Summary: "List execution history of a schedule", Tags: tags,
	}, m.listScheduleRuns)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindSchedule), huma.Operation{
		OperationID: "run-schedule-now", Method: http.MethodPost, Path: "/api/schedules/{id}/run",
		Summary: "Run a schedule now without shifting its next scheduled time", Tags: tags,
	}, m.runScheduleNow)
}

type scheduleWriteBody struct {
	Name            string            `json:"name" doc:"Lowercase letters, digits and hyphens, unique among schedules"`
	Owner           string            `json:"owner,omitzero"`
	Purpose         string            `json:"purpose,omitzero"`
	Kind            string            `json:"kind,omitzero" enum:",cron,interval,once"`
	Cron            string            `json:"cron,omitzero" doc:"5-field cron expression or @hourly/@daily/@weekly/@monthly/@yearly macro"`
	Every           string            `json:"every,omitzero" doc:"Fixed interval such as 1h (at least 1m)"`
	At              *time.Time        `json:"at,omitzero" doc:"One-shot run timestamp"`
	TimeZone        string            `json:"time_zone,omitzero" doc:"IANA time zone for cron evaluation; defaults to UTC"`
	WorkflowID      string            `json:"workflow_id" format:"uuid"`
	Inputs          map[string]string `json:"inputs,omitzero"`
	EndCondition    jsontext.Value    `json:"end_condition,omitzero"`
	ReviewAt        *time.Time        `json:"review_at,omitzero"`
	Disabled        bool              `json:"disabled,omitzero"`
	Pending         bool              `json:"pending,omitzero"`
	ExpectedVersion *int              `json:"expected_version,omitzero" minimum:"0"`
	// Publishing discards the schedule's draft, so a save names the revision it
	// means to discard, or refuses.
	DraftRevision *int `json:"draft_revision,omitzero" minimum:"1" doc:"Publish over the schedule's draft only while it is still at this revision"`
	DiscardDraft  bool `json:"discard_draft,omitzero" doc:"Publish and discard whatever draft the schedule has"`
}

type createScheduleInput struct {
	Body scheduleWriteBody
}

type putScheduleInput struct {
	ID   string `path:"id" format:"uuid"`
	Body scheduleWriteBody
}

type scheduleIDInput struct {
	ID string `path:"id" format:"uuid"`
}

type scheduleRunsInput struct {
	ID    string `path:"id" format:"uuid"`
	Limit int    `query:"limit" minimum:"1" maximum:"200" default:"50"`
}

type revertScheduleInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Version         int  `json:"version" minimum:"1"`
		ExpectedVersion *int `json:"expected_version,omitzero" minimum:"0"`
	}
}

type putScheduleDraftInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Revision     int               `json:"revision" minimum:"0"`
		Owner        string            `json:"owner,omitzero"`
		Purpose      string            `json:"purpose,omitzero"`
		Kind         string            `json:"kind,omitzero"`
		Cron         string            `json:"cron,omitzero"`
		Every        string            `json:"every,omitzero"`
		At           *time.Time        `json:"at,omitzero"`
		TimeZone     string            `json:"time_zone,omitzero"`
		WorkflowID   string            `json:"workflow_id" format:"uuid"`
		Inputs       map[string]string `json:"inputs,omitzero"`
		EndCondition jsontext.Value    `json:"end_condition,omitzero"`
		ReviewAt     *time.Time        `json:"review_at,omitzero"`
	}
}

type scheduleView struct {
	ID           uuid.UUID         `json:"id"`
	Name         string            `json:"name"`
	Owner        string            `json:"owner,omitzero"`
	Purpose      string            `json:"purpose,omitzero"`
	Version      int               `json:"version,omitzero"`
	Kind         string            `json:"kind"`
	Cron         string            `json:"cron,omitzero"`
	Every        string            `json:"every,omitzero"`
	At           *time.Time        `json:"at,omitzero"`
	TimeZone     string            `json:"time_zone"`
	WorkflowID   uuid.UUID         `json:"workflow_id"`
	Workflow     string            `json:"workflow"`
	Inputs       map[string]string `json:"inputs,omitzero"`
	Enabled      bool              `json:"enabled"`
	Status       string            `json:"status" enum:"pending_approval,armed,paused"`
	NextRunAt    *time.Time        `json:"next_run_at,omitzero"`
	LastRunAt    *time.Time        `json:"last_run_at,omitzero"`
	EndCondition jsontext.Value    `json:"end_condition,omitzero"`
	ReviewAt     *time.Time        `json:"review_at,omitzero"`
}

type scheduleDraftView struct {
	ArtefactID  uuid.UUID    `json:"artefact_id"`
	Name        string       `json:"name"`
	Body        ScheduleBody `json:"body"`
	BaseVersion int          `json:"base_version,omitzero"`
	Revision    int          `json:"revision"`
	UpdatedBy   string       `json:"updated_by"`
	UpdatedAt   time.Time    `json:"updated_at"`
}

type scheduleRunView struct {
	ID           uuid.UUID  `json:"id"`
	ScheduleID   uuid.UUID  `json:"schedule_id"`
	ScheduledFor time.Time  `json:"scheduled_for"`
	StartedAt    time.Time  `json:"started_at"`
	FinishedAt   *time.Time `json:"finished_at,omitzero"`
	RunID        *uuid.UUID `json:"run_id,omitzero"`
	EventID      *uuid.UUID `json:"event_id,omitzero"`
	Result       string     `json:"result" enum:"running,succeeded,failed,skipped"`
	Error        string     `json:"error,omitzero"`
}

func (m *Module) schedules(ctx context.Context, _ *struct{}) (*httpapi.Reply[[]scheduleView], error) {
	if err := m.requireArtefacts(); err != nil {
		return nil, huma.Error500InternalServerError("couldn't list schedules", err)
	}
	arts, err := m.artefacts.List(ctx, artefacts.ListFilter{OrgID: m.orgID, Kind: artefacts.KindSchedule})
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't list schedules", err)
	}
	drafts, err := m.artefacts.Drafts(ctx, m.orgID, artefacts.KindSchedule)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't list schedule drafts", err)
	}
	draftByID := make(map[uuid.UUID]artefacts.Draft, len(drafts))
	for _, d := range drafts {
		draftByID[d.ArtefactID] = d
	}
	rows, err := m.store.AllSchedules(ctx, m.orgID)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't list schedules", err)
	}
	byID := make(map[uuid.UUID]store.Schedule, len(rows))
	for _, r := range rows {
		byID[r.ID] = r
	}
	out := make([]scheduleView, 0, len(arts))
	for _, a := range arts {
		d, hasDraft := draftByID[a.ID]
		sc, ok := byID[a.ID]
		if !ok && hasDraft {
			sc, err = scheduleRowFromBody(m.orgID, a.ID, d.Body)
			if err != nil {
				return nil, huma.Error500InternalServerError("couldn't read schedule draft", err)
			}
			ok = true
		}
		if !ok {
			continue
		}
		out = append(out, m.viewOfSchedule(ctx, scheduleRecord{artefact: a, row: sc, hasDraft: hasDraft}))
	}
	return httpapi.OK(out), nil
}

func (m *Module) getSchedule(ctx context.Context, in *scheduleIDInput) (*httpapi.Reply[scheduleView], error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	return httpapi.OK(m.viewOfSchedule(ctx, rec)), nil
}

func (m *Module) createSchedule(ctx context.Context, in *createScheduleInput) (*httpapi.Reply[scheduleView], error) {
	return m.saveScheduleAPI(ctx, nil, uuid.New(), in.Body)
}

func (m *Module) putSchedule(ctx context.Context, in *putScheduleInput) (*httpapi.Reply[scheduleView], error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	return m.saveScheduleAPI(ctx, &rec, rec.artefact.ID, in.Body)
}

func (m *Module) saveScheduleAPI(ctx context.Context, existing *scheduleRecord, id uuid.UUID, req scheduleWriteBody) (*httpapi.Reply[scheduleView], error) {
	spec, err := scheduleSpecFromAPI(id, req)
	if err != nil {
		return nil, err
	}
	row, body, compiled, err := m.prepareSchedule(ctx, spec, time.Now().UTC())
	if err != nil {
		return nil, scheduleHTTPValidationError(err)
	}
	if err := m.persistScheduleAPI(ctx, existing, row, compiled, body, req); err != nil {
		return nil, scheduleArtefactHTTPError(err, req.Name)
	}
	return m.scheduleReply(ctx, id)
}

func scheduleSpecFromAPI(id uuid.UUID, req scheduleWriteBody) (ScheduleSpec, error) {
	workflowID, err := uuid.Parse(req.WorkflowID)
	if err != nil {
		return ScheduleSpec{}, huma.Error400BadRequest("a workflow id is a UUID")
	}
	var everySeconds int64
	if strings.TrimSpace(req.Every) != "" {
		d, err := time.ParseDuration(strings.TrimSpace(req.Every))
		if err != nil || d < cron.MinInterval || d%time.Second != 0 {
			return ScheduleSpec{}, huma.Error400BadRequest("every must be a duration of at least 1m in whole seconds")
		}
		everySeconds = int64(d / time.Second)
	}
	return ScheduleSpec{
		ID: id, Name: req.Name, Owner: req.Owner, Purpose: req.Purpose,
		Kind: req.Kind, Cron: req.Cron, EverySeconds: everySeconds, At: req.At, TimeZone: req.TimeZone,
		WorkflowID: workflowID, Inputs: req.Inputs, EndCondition: req.EndCondition, ReviewAt: req.ReviewAt,
	}, nil
}

func scheduleHTTPValidationError(err error) error {
	var invalid *runs.InvalidError
	var statusErr huma.StatusError
	switch {
	case errors.As(err, &statusErr):
		return statusErr
	case errors.As(err, &invalid):
		return huma.Error400BadRequest(invalid.Error())
	case errors.Is(err, cron.ErrInvalidSpec):
		return huma.Error400BadRequest(err.Error())
	default:
		return huma.Error400BadRequest(err.Error())
	}
}

func (m *Module) persistScheduleAPI(ctx context.Context, existing *scheduleRecord, row store.Schedule, compiled []*expr.Program, body jsontext.Value, req scheduleWriteBody) error {
	var cur *artefacts.Artefact
	if existing != nil {
		cur = &existing.artefact
	}
	meta := makeWriteMeta(req.Name, req.Owner, req.Purpose, req.EndCondition, req.ReviewAt, req.Disabled, req.Pending, req.ExpectedVersion, req.DraftRevision, req.DiscardDraft)
	return m.persistArtefactKind(ctx, cur, row.ID, artefacts.KindSchedule, meta, body,
		func() error { return m.syncScheduleEdges(ctx, row, compiled, nil) },
		func() error {
			if meta.Pending {
				row.NextRunAt = sql.NullTime{}
			}
			return m.writeSchedule(ctx, row)
		},
	)
}

func (m *Module) updateScheduleMeta(ctx context.Context, cur artefacts.Artefact, req scheduleWriteBody) error {
	if err := m.updateArtefactKindMeta(ctx, cur, artefactWriteMeta{
		Name: req.Name, Owner: req.Owner, Purpose: req.Purpose,
		EndCondition: req.EndCondition, ReviewAt: req.ReviewAt,
	}); err != nil {
		return err
	}
	m.wakeSchedules()
	return nil
}

func (m *Module) deleteSchedule(ctx context.Context, in *scheduleIDInput) (*struct{}, error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if err := m.artefacts.Retire(ctx, m.orgID, rec.artefact.ID); err != nil {
		return nil, scheduleArtefactHTTPError(err, rec.artefact.Name)
	}
	if err := m.disarmSchedule(ctx, rec.artefact.ID); err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, huma.Error500InternalServerError("couldn't retire the schedule", err)
	}
	return &struct{}{}, nil
}

func (m *Module) approveSchedule(ctx context.Context, in *scheduleIDInput) (*httpapi.Reply[scheduleView], error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	if rec.status() != "pending_approval" {
		return nil, huma.Error409Conflict("the schedule isn't waiting for approval")
	}
	row := rec.row
	var draftRevision *int
	if d, derr := m.artefacts.Draft(ctx, m.orgID, rec.artefact.ID); derr == nil {
		if draftRow, rerr := scheduleRowFromBody(m.orgID, rec.artefact.ID, d.Body); rerr == nil {
			row, draftRevision = draftRow, &d.Revision
		}
	}
	body, err := encodeScheduleBody(row)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't encode the schedule", err)
	}
	if err := m.syncScheduleEdges(ctx, row, nil, nil); err != nil {
		return nil, huma.Error500InternalServerError("couldn't update schedule consumers", err)
	}
	approvalID := uuid.New()
	active := true
	if _, err := m.artefacts.Publish(ctx, artefacts.PublishRequest{
		OrgID: m.orgID, ID: rec.artefact.ID, Body: body, AuthorID: caller(ctx),
		ApprovalID: &approvalID, Active: &active,
		// The approver read this draft; a draft written since then is refused
		// rather than published in its place.
		DraftRevision: draftRevision,
	}); err != nil {
		return nil, scheduleArtefactHTTPError(err, rec.artefact.Name)
	}
	if err := m.writeSchedule(ctx, row); err != nil {
		return nil, huma.Error500InternalServerError("couldn't save the schedule", err)
	}
	return m.scheduleReply(ctx, rec.artefact.ID)
}

func (m *Module) pauseSchedule(ctx context.Context, in *scheduleIDInput) (*httpapi.Reply[scheduleView], error) {
	return m.setScheduleActive(ctx, in.ID, false)
}

func (m *Module) resumeSchedule(ctx context.Context, in *scheduleIDInput) (*httpapi.Reply[scheduleView], error) {
	return m.setScheduleActive(ctx, in.ID, true)
}

func (m *Module) setScheduleActive(ctx context.Context, rawID string, active bool) (*httpapi.Reply[scheduleView], error) {
	rec, err := m.visibleSchedule(ctx, rawID)
	if err != nil {
		return nil, err
	}
	if rec.status() == "pending_approval" {
		msg := "pending schedule can only be approved"
		if !active {
			msg = "the schedule isn't armed"
		}
		return nil, huma.Error409Conflict(msg)
	}
	if err := m.artefacts.SetActive(ctx, m.orgID, rec.artefact.ID, active); err != nil {
		return nil, scheduleArtefactHTTPError(err, rec.artefact.Name)
	}
	if !active {
		_ = m.disarmSchedule(ctx, rec.artefact.ID)
	} else {
		spec := cronSpecOf(rec.row)
		if nextAt, hasNext, serr := spec.Next(time.Now().UTC()); serr == nil && hasNext {
			rec.row.NextRunAt.Time, rec.row.NextRunAt.Valid = nextAt, true
			_ = m.writeSchedule(ctx, rec.row)
		}
	}
	return m.scheduleReply(ctx, rec.artefact.ID)
}

func (m *Module) revertSchedule(ctx context.Context, in *revertScheduleInput) (*httpapi.Reply[scheduleView], error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	approvalID := uuid.New()
	v, err := m.artefacts.Revert(ctx, artefacts.RevertRequest{
		OrgID: m.orgID, ID: rec.artefact.ID, TargetVersion: in.Body.Version,
		AuthorID: caller(ctx), ApprovalID: &approvalID, ExpectedVersion: in.Body.ExpectedVersion,
	})
	if err != nil {
		return nil, scheduleArtefactHTTPError(err, rec.artefact.Name)
	}
	row, err := scheduleRowFromBody(m.orgID, rec.artefact.ID, v.Body)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't decode reverted schedule", err)
	}
	if err := m.syncScheduleEdges(ctx, row, nil, nil); err != nil {
		return nil, huma.Error500InternalServerError("couldn't update schedule edges", err)
	}
	if err := m.writeSchedule(ctx, row); err != nil {
		return nil, huma.Error500InternalServerError("couldn't update reverted schedule", err)
	}
	return m.scheduleReply(ctx, rec.artefact.ID)
}

func (m *Module) getScheduleDraft(ctx context.Context, in *scheduleIDInput) (*httpapi.Reply[scheduleDraftView], error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	d, err := m.artefacts.Draft(ctx, m.orgID, rec.artefact.ID)
	if err != nil {
		return nil, scheduleArtefactHTTPError(err, rec.artefact.Name)
	}
	sb, err := decodeDraftBody[ScheduleBody](d, "schedule")
	if err != nil {
		return nil, err
	}
	return httpapi.OK(scheduleDraftView{
		ArtefactID: d.ArtefactID, Name: d.Name, Body: sb,
		BaseVersion: d.BaseVersion, Revision: d.Revision, UpdatedBy: d.UpdatedBy, UpdatedAt: d.UpdatedAt,
	}), nil
}

func (m *Module) putScheduleDraft(ctx context.Context, in *putScheduleDraftInput) (*httpapi.Reply[scheduleDraftView], error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	req := scheduleWriteBody{
		Name: rec.artefact.Name, Owner: in.Body.Owner, Purpose: in.Body.Purpose,
		Kind: in.Body.Kind, Cron: in.Body.Cron, Every: in.Body.Every, At: in.Body.At, TimeZone: in.Body.TimeZone,
		WorkflowID: in.Body.WorkflowID, Inputs: in.Body.Inputs,
		EndCondition: in.Body.EndCondition, ReviewAt: in.Body.ReviewAt,
	}
	spec, err := scheduleSpecFromAPI(rec.artefact.ID, req)
	if err != nil {
		return nil, err
	}
	row, raw, compiled, err := m.prepareSchedule(ctx, spec, time.Now().UTC())
	if err != nil {
		return nil, scheduleHTTPValidationError(err)
	}
	if err := m.updateScheduleMeta(ctx, rec.artefact, req); err != nil {
		return nil, scheduleArtefactHTTPError(err, rec.artefact.Name)
	}
	if err := m.syncScheduleEdges(ctx, row, compiled, nil); err != nil {
		return nil, huma.Error500InternalServerError("couldn't update schedule edges", err)
	}
	d, err := m.artefacts.PutDraft(ctx, m.orgID, rec.artefact.ID, raw, caller(ctx), in.Body.Revision)
	if err != nil {
		return nil, scheduleArtefactHTTPError(err, rec.artefact.Name)
	}
	sb, err := decodeDraftBody[ScheduleBody](d, "schedule")
	if err != nil {
		return nil, err
	}
	return httpapi.OK(scheduleDraftView{
		ArtefactID: d.ArtefactID, Name: d.Name, Body: sb,
		BaseVersion: d.BaseVersion, Revision: d.Revision, UpdatedBy: d.UpdatedBy, UpdatedAt: d.UpdatedAt,
	}), nil
}

func (m *Module) discardScheduleDraft(ctx context.Context, in *scheduleIDInput) (*struct{}, error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	had, err := m.artefacts.DeleteDraft(ctx, m.orgID, rec.artefact.ID)
	if err != nil {
		return nil, scheduleArtefactHTTPError(err, rec.artefact.Name)
	}
	if !had {
		return nil, huma.Error404NotFound("the schedule has no draft")
	}
	return &struct{}{}, nil
}

func (m *Module) listScheduleRuns(ctx context.Context, in *scheduleRunsInput) (*httpapi.Reply[[]scheduleRunView], error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	rows, err := m.store.ScheduleRuns(ctx, m.orgID, rec.artefact.ID, in.Limit)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't list schedule runs", err)
	}
	out := make([]scheduleRunView, 0, len(rows))
	for _, r := range rows {
		out = append(out, scheduleRunViewOf(r))
	}
	return httpapi.OK(out), nil
}

func (m *Module) runScheduleNow(ctx context.Context, in *scheduleIDInput) (*httpapi.Reply[scheduleRunView], error) {
	rec, err := m.visibleSchedule(ctx, in.ID)
	if err != nil {
		return nil, err
	}
	sr, err := m.store.RequestScheduleRun(ctx, m.orgID, rec.artefact.ID, time.Now().UTC())
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't start the schedule run", err)
	}
	if err := m.executeClaimedSchedule(ctx, rec.artefact, rec.row, sr); err != nil {
		return nil, huma.Error500InternalServerError("couldn't run the schedule", err)
	}
	rows, err := m.store.ScheduleRuns(ctx, m.orgID, rec.artefact.ID, 1)
	if err != nil {
		return nil, huma.Error500InternalServerError("couldn't read the schedule run", err)
	}
	if len(rows) == 0 {
		return httpapi.OK(scheduleRunViewOf(sr)), nil
	}
	return httpapi.OK(scheduleRunViewOf(rows[0])), nil
}

func (m *Module) visibleSchedule(ctx context.Context, rawID string) (scheduleRecord, error) {
	id, err := uuid.Parse(rawID)
	if err != nil {
		return scheduleRecord{}, huma.Error400BadRequest("a schedule id is a UUID")
	}
	rec, err := m.loadScheduleRecord(ctx, id)
	if err != nil {
		return scheduleRecord{}, scheduleArtefactHTTPError(err, rawID)
	}
	return rec, nil
}

func (m *Module) scheduleReply(ctx context.Context, id uuid.UUID) (*httpapi.Reply[scheduleView], error) {
	rec, err := m.loadScheduleRecord(ctx, id)
	if err != nil {
		return nil, scheduleArtefactHTTPError(err, id.String())
	}
	return httpapi.OK(m.viewOfSchedule(ctx, rec)), nil
}

func (m *Module) viewOfSchedule(ctx context.Context, rec scheduleRecord) scheduleView {
	sc := rec.row
	a := rec.artefact
	v := scheduleView{
		ID: a.ID, Name: a.Name, Owner: a.Owner, Purpose: a.Purpose, Version: a.CurrentVersion,
		Kind: sc.Kind, Cron: sc.Cron, TimeZone: sc.TimeZone, WorkflowID: sc.WorkflowID,
		Enabled: a.Active, Status: rec.status(), EndCondition: a.EndCondition, ReviewAt: a.ReviewAt,
	}
	if m.runs != nil && sc.WorkflowID != uuid.Nil {
		v.Workflow = m.workflowName(ctx, sc.WorkflowID)
	}
	if sc.EverySeconds.Valid {
		v.Every = (time.Duration(sc.EverySeconds.Int64) * time.Second).String()
	}
	if sc.AtTime.Valid {
		t := sc.AtTime.Time
		v.At = &t
	}
	if sc.NextRunAt.Valid {
		t := sc.NextRunAt.Time
		v.NextRunAt = &t
	}
	if sc.LastRunAt.Valid {
		t := sc.LastRunAt.Time
		v.LastRunAt = &t
	}
	if len(sc.Inputs) > 0 && string(sc.Inputs) != "null" && string(sc.Inputs) != "{}" {
		_ = json.Unmarshal(sc.Inputs, &v.Inputs)
	}
	return v
}

func scheduleRunViewOf(r store.ScheduleRun) scheduleRunView {
	v := scheduleRunView{
		ID: r.ID, ScheduleID: r.ScheduleID, ScheduledFor: r.ScheduledFor,
		StartedAt: r.StartedAt, Result: r.Result, Error: r.Error,
	}
	if r.FinishedAt.Valid {
		t := r.FinishedAt.Time
		v.FinishedAt = &t
	}
	if r.RunID.Valid {
		id := r.RunID.UUID
		v.RunID = &id
	}
	if r.EventID.Valid {
		id := r.EventID.UUID
		v.EventID = &id
	}
	return v
}
