package judgement

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement/internal/store"
)

// historyLimit bounds the decisions one action type's history returns.
const historyLimit = 100

// ErrNoActionType means no action type has that id.
var ErrNoActionType = store.ErrNoActionType

// DefaultLevel is the level an action type starts at, and returns to on a reset:
// reading starts at act quietly, everything else at propose and wait.
func DefaultLevel(readOnly bool) Level {
	if readOnly {
		return ActQuietly
	}
	return ProposeAndWait
}

// Outcome is what became of a decision's request for approval.
type Outcome struct {
	State string
	By    string
	ByID  string
	At    time.Time
}

// Outcomes reports the result of each decision that was held for approval. The
// approvals module implements it, so an action type's history can show the
// results.
type Outcomes interface {
	Outcomes(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]Outcome, error)
}

// ActionTypes owns one organisation's action types: the level each stands at and
// the history behind it.
type ActionTypes struct {
	orgID        string
	store        *store.Store
	log          *slog.Logger
	now          func() time.Time
	proposeAfter func(ctx context.Context) (int, error)
}

// NewActionTypes returns the action types of orgID.
func NewActionTypes(db *sqlx.DB, log *slog.Logger, orgID string) *ActionTypes {
	return &ActionTypes{orgID: orgID, store: store.New(db), log: log, now: time.Now}
}

// UseProposeAfter supplies the organisation's approval-streak threshold so the
// API can report how many approvals earn a loosening proposal.
func (c *ActionTypes) UseProposeAfter(fn func(ctx context.Context) (int, error)) {
	c.proposeAfter = fn
}

func (c *ActionTypes) threshold(ctx context.Context) int {
	if c.proposeAfter == nil {
		return 0
	}
	n, err := c.proposeAfter(ctx)
	if err != nil {
		c.log.WarnContext(ctx, "read autonomy proposal threshold", "error", err)
		return 0
	}
	return n
}

// Level returns the level and id of actionType, creating it at its default
// level on its first action. readOnly is the action's own declaration and is
// stored with the action type, so a reset knows its default level.
func (c *ActionTypes) Level(ctx context.Context, actionType ActionType, readOnly bool) (Level, uuid.UUID, error) {
	row, err := c.store.EnsureActionType(ctx, store.ActionType{
		ID: uuid.New(), OrgID: c.orgID, Connector: actionType.Connector, Action: actionType.Action,
		TargetKind: actionType.TargetKind, Environment: actionType.Environment,
		ReadOnly: readOnly, Level: DefaultLevel(readOnly).String(),
	})
	if err != nil {
		return 0, uuid.Nil, err
	}
	level, err := parseLevel(row.Level)
	if err != nil {
		return 0, uuid.Nil, err
	}
	return level, row.ID, nil
}

func parseLevel(s string) (Level, error) {
	var l Level
	if err := l.UnmarshalText([]byte(s)); err != nil {
		return 0, err
	}
	return l, nil
}

// ActionTypeView is an action type as the API lists it.
type ActionTypeView struct {
	ID            uuid.UUID  `json:"id"`
	Connector     string     `json:"connector"`
	Action        string     `json:"action"`
	TargetKind    string     `json:"target_kind"`
	Environment   string     `json:"environment"`
	Level         Level      `json:"level"`
	Default       Level      `json:"default"`
	Decisions     int        `json:"decisions"`
	LastDecidedAt *time.Time `json:"last_decided_at,omitzero"`
	ResetAt       *time.Time `json:"reset_at,omitzero"`
	// Count is the approvals in a row since the action type was last tightened or
	// raised.
	Count int `json:"count"`
	// Threshold is how many approvals in a row earn a proposal to loosen the
	// action type by one level.
	Threshold int `json:"threshold,omitzero"`
	// TightenedAt and TightenedBecause say when and why the action type last lost
	// autonomy.
	TightenedAt      *time.Time `json:"tightened_at,omitzero"`
	TightenedBecause string     `json:"tightened_because,omitzero"`
}

// HistoryEntry is one decision in an action type's history, with what became of its
// request for approval.
type HistoryEntry struct {
	DecisionID uuid.UUID `json:"decision_id"`
	RunID      uuid.UUID `json:"run_id"`
	Target     string    `json:"target"`
	Level      Level     `json:"level"`
	Refused    string    `json:"refused_by,omitzero"`
	// Approval is the state of the request for approval: pending, approved,
	// denied or expired. It is empty when none was asked.
	Approval     string    `json:"approval,omitzero"`
	AnsweredBy   string    `json:"answered_by,omitzero"`
	AnsweredByID string    `json:"answered_by_id,omitzero"`
	At           time.Time `json:"at"`
}

// ResetView is one return of an action type to its default.
type ResetView struct {
	From Level     `json:"from"`
	To   Level     `json:"to"`
	By   string    `json:"by"`
	At   time.Time `json:"at"`
}

// AutonomyProposalView is one proposal to loosen an action type by one level.
type AutonomyProposalView struct {
	ID         uuid.UUID `json:"id"`
	From       Level     `json:"from"`
	To         Level     `json:"to"`
	State      string    `json:"state"`
	Deadline   time.Time `json:"deadline"`
	ProposedAt time.Time `json:"proposed_at"`
	AnsweredBy string    `json:"answered_by,omitzero"`
	// AnsweredByID is the identity ID of the account that answered.
	AnsweredByID string     `json:"answered_by_id,omitzero"`
	AnsweredAt   *time.Time `json:"answered_at,omitzero"`
	// Evidence is the approvals that earned the proposal.
	Evidence []ProposalEvidence `json:"evidence"`
}

// ActionTypeDetail is an action type with its history, newest first.
type ActionTypeDetail struct {
	ActionTypeView
	History []HistoryEntry `json:"history"`
	Resets  []ResetView    `json:"resets"`
	// AutonomyProposals lists the proposals to loosen the action type, newest
	// first. A proposal in the pending state is waiting for an answer.
	AutonomyProposals []AutonomyProposalView `json:"autonomy_proposals"`
}

// List returns every action type, most recently decided first.
func (c *ActionTypes) List(ctx context.Context) ([]ActionTypeView, error) {
	rows, err := c.store.ActionTypes(ctx, c.orgID)
	if err != nil {
		return nil, err
	}
	out := make([]ActionTypeView, 0, len(rows))
	threshold := c.threshold(ctx)
	for _, r := range rows {
		v, err := viewOf(r.ActionType)
		if err != nil {
			return nil, err
		}
		v.Decisions, v.Count, v.Threshold = r.Decisions, r.Streak, threshold
		if r.LastAt.Valid {
			v.LastDecidedAt = &r.LastAt.Time
		}
		out = append(out, v)
	}
	return out, nil
}

func viewOf(r store.ActionType) (ActionTypeView, error) {
	level, err := parseLevel(r.Level)
	if err != nil {
		return ActionTypeView{}, fmt.Errorf("action type %s: %w", r.ID, err)
	}
	v := ActionTypeView{
		ID: r.ID, Connector: r.Connector, Action: r.Action, TargetKind: r.TargetKind,
		Environment: r.Environment, Level: level, Default: DefaultLevel(r.ReadOnly),
	}
	if r.ResetAt.Valid {
		v.ResetAt = &r.ResetAt.Time
	}
	if r.TightenedAt.Valid {
		v.TightenedAt, v.TightenedBecause = &r.TightenedAt.Time, r.TightenedBecause.String
	}
	return v, nil
}

// Detail returns one action type with its newest decisions and resets. The approval
// outcomes come from outcomes.
func (c *ActionTypes) Detail(ctx context.Context, id uuid.UUID, outcomes Outcomes) (ActionTypeDetail, error) {
	row, err := c.store.ActionTypeByID(ctx, c.orgID, id)
	if err != nil {
		return ActionTypeDetail{}, err
	}
	view, err := viewOf(row)
	if err != nil {
		return ActionTypeDetail{}, err
	}
	decisions, err := c.store.ActionTypeDecisions(ctx, c.orgID, id, historyLimit)
	if err != nil {
		return ActionTypeDetail{}, err
	}
	resets, err := c.store.ActionTypeResets(ctx, id)
	if err != nil {
		return ActionTypeDetail{}, err
	}
	if view.Count, err = c.store.ActionTypeCount(ctx, id); err != nil {
		return ActionTypeDetail{}, err
	}
	view.Threshold = c.threshold(ctx)
	proposals, err := c.store.ActionTypeProposals(ctx, id)
	if err != nil {
		return ActionTypeDetail{}, err
	}
	ids := make([]uuid.UUID, len(decisions))
	for i, d := range decisions {
		ids[i] = d.ID
	}
	got, err := outcomes.Outcomes(ctx, ids)
	if err != nil {
		return ActionTypeDetail{}, err
	}
	detail := ActionTypeDetail{ActionTypeView: view, AutonomyProposals: make([]AutonomyProposalView, 0, len(proposals))}
	if detail.History, err = historyOf(decisions, got); err != nil {
		return ActionTypeDetail{}, err
	}
	if detail.Resets, err = resetViews(resets); err != nil {
		return ActionTypeDetail{}, err
	}
	for _, r := range proposals {
		v, err := c.proposalView(r)
		if err != nil {
			return ActionTypeDetail{}, err
		}
		detail.AutonomyProposals = append(detail.AutonomyProposals, v)
	}
	return detail, nil
}

func historyOf(decisions []store.Decision, got map[uuid.UUID]Outcome) ([]HistoryEntry, error) {
	out := make([]HistoryEntry, 0, len(decisions))
	for _, d := range decisions {
		var body Decision
		if err := json.Unmarshal(d.Body, &body); err != nil {
			return nil, fmt.Errorf("decision %s: %w", d.ID, err)
		}
		level, err := parseLevel(d.Level)
		if err != nil {
			return nil, fmt.Errorf("decision %s: %w", d.ID, err)
		}
		o := got[d.ID]
		out = append(out, HistoryEntry{
			DecisionID: d.ID, RunID: d.RunID, Target: body.Action.Target.ID, Level: level,
			Refused: body.RefusedBy, Approval: o.State, AnsweredBy: o.By, AnsweredByID: o.ByID, At: d.CreatedAt,
		})
	}
	return out, nil
}

func resetViews(resets []store.Reset) ([]ResetView, error) {
	out := make([]ResetView, 0, len(resets))
	for _, r := range resets {
		from, err := parseLevel(r.FromLevel)
		if err != nil {
			return nil, err
		}
		to, err := parseLevel(r.ToLevel)
		if err != nil {
			return nil, err
		}
		out = append(out, ResetView{From: from, To: to, By: r.By, At: r.At})
	}
	return out, nil
}

func (c *ActionTypes) proposalView(r store.AutonomyProposal) (AutonomyProposalView, error) {
	from, err := parseLevel(r.FromLevel)
	if err != nil {
		return AutonomyProposalView{}, err
	}
	to, err := parseLevel(r.ToLevel)
	if err != nil {
		return AutonomyProposalView{}, err
	}
	v := AutonomyProposalView{
		ID: r.ID, From: from, To: to, State: r.State, Deadline: r.Deadline, ProposedAt: r.ProposedAt,
		AnsweredBy: r.AnsweredBy.String, AnsweredByID: r.AnsweredByID.String, Evidence: []ProposalEvidence{},
	}
	if v.State == "pending" && !c.now().Before(r.Deadline) {
		v.State = "expired"
	}
	if r.AnsweredAt.Valid {
		v.AnsweredAt = &r.AnsweredAt.Time
	}
	if err := json.Unmarshal(r.Evidence, &v.Evidence); err != nil {
		return AutonomyProposalView{}, fmt.Errorf("autonomy proposal %s: %w", r.ID, err)
	}
	return v, nil
}

// Reset returns an action type to its default level. Its decisions and earlier resets
// stay.
func (c *ActionTypes) Reset(ctx context.Context, id uuid.UUID, by string) (ActionTypeView, error) {
	row, err := c.store.ActionTypeByID(ctx, c.orgID, id)
	if err != nil {
		return ActionTypeView{}, err
	}
	row, err = c.store.ResetActionType(ctx, c.orgID, id, DefaultLevel(row.ReadOnly).String(), by, c.now().UTC())
	if err != nil {
		return ActionTypeView{}, err
	}
	v, err := viewOf(row)
	if err != nil {
		return ActionTypeView{}, err
	}
	v.Threshold = c.threshold(ctx)
	return v, nil
}

// SetLevel updates an action type's autonomy level directly and records the
// change in the reset history.
func (c *ActionTypes) SetLevel(ctx context.Context, id uuid.UUID, level Level, by string) (ActionTypeView, error) {
	row, err := c.store.ResetActionType(ctx, c.orgID, id, level.String(), by, c.now().UTC())
	if err != nil {
		return ActionTypeView{}, err
	}
	v, err := viewOf(row)
	if err != nil {
		return ActionTypeView{}, err
	}
	v.Threshold = c.threshold(ctx)
	return v, nil
}

// Register adds the action types API.
func (c *ActionTypes) Register(api huma.API, outcomes Outcomes) {
	tags := []string{"Controls"}
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindActionType), huma.Operation{
		OperationID: "list-action-types", Method: http.MethodGet, Path: "/api/action-types",
		Summary: "List action types with their earned levels", Tags: tags,
	}, c.list)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindActionType), huma.Operation{
		OperationID: "get-action-type", Method: http.MethodGet, Path: "/api/action-types/{id}",
		Summary: "Get an action type with its history and outcomes", Tags: tags,
	}, c.detail(outcomes))
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindActionType), huma.Operation{
		OperationID: "reset-action-type", Method: http.MethodPost, Path: "/api/action-types/{id}/reset",
		Summary: "Reset an action type to its default level", Tags: tags,
	}, c.reset)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindActionType), huma.Operation{
		OperationID: "set-action-type-level", Method: http.MethodPut, Path: "/api/action-types/{id}/level",
		Summary: "Set an action type's autonomy level directly", Tags: tags,
	}, c.setLevel)
}

type setLevelInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Level string `json:"level" enum:"act_quietly,act_and_tell,propose_and_wait,escalate,never"`
	}
}

func (c *ActionTypes) setLevel(ctx context.Context, in *setLevelInput) (*httpapi.Reply[ActionTypeView], error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, huma.Error400BadRequest("id must be a UUID")
	}
	level, err := parseLevel(in.Body.Level)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	v, err := c.SetLevel(ctx, id, level, governance.CallerID(ctx))
	if errors.Is(err, ErrNoActionType) {
		return nil, huma.Error404NotFound("no such action type")
	}
	if err != nil {
		c.log.ErrorContext(ctx, "set action type level", "error", err)
		return nil, huma.Error500InternalServerError("couldn't update the action type")
	}
	return httpapi.OK(v), nil
}

type listActionTypesInput struct {
	SysQuery string `query:"sys_query" doc:"Conditions every row must meet, joined by ^: field=value, field!=value or fieldLIKEtext; applied to the rows the limit returns"`
}

// actionTypeFilterFields are what an action type list's filter may compare.
var actionTypeFilterFields = httpapi.Fields[ActionTypeView]{
	"connector":   func(v ActionTypeView) string { return v.Connector },
	"action":      func(v ActionTypeView) string { return v.Action },
	"target_kind": func(v ActionTypeView) string { return v.TargetKind },
	"environment": func(v ActionTypeView) string { return v.Environment },
	"level":       func(v ActionTypeView) string { return v.Level.String() },
	"default":     func(v ActionTypeView) string { return v.Default.String() },
	"decisions":   func(v ActionTypeView) string { return strconv.Itoa(v.Decisions) },
	"count":       func(v ActionTypeView) string { return strconv.Itoa(v.Count) },
}

func (c *ActionTypes) list(ctx context.Context, in *listActionTypesInput) (*httpapi.Reply[[]ActionTypeView], error) {
	out, err := c.List(ctx)
	if err != nil {
		c.log.ErrorContext(ctx, "list action types", "error", err)
		return nil, huma.Error500InternalServerError("couldn't list action types")
	}
	filtered, err := httpapi.Filter(in.SysQuery, actionTypeFilterFields, out)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	return httpapi.OK(filtered), nil
}

func (c *ActionTypes) detail(outcomes Outcomes) func(context.Context, *actionTypeInput) (*httpapi.Reply[ActionTypeDetail], error) {
	return func(ctx context.Context, in *actionTypeInput) (*httpapi.Reply[ActionTypeDetail], error) {
		id, err := actionTypeID(in.ID)
		if err != nil {
			return nil, err
		}
		out, err := c.Detail(ctx, id, outcomes)
		if err != nil {
			return nil, c.notFound(ctx, err)
		}
		return httpapi.OK(out), nil
	}
}

type actionTypeInput struct {
	ID string `path:"id" format:"uuid"`
}

func (c *ActionTypes) reset(ctx context.Context, in *actionTypeInput) (*httpapi.Reply[ActionTypeView], error) {
	id, err := actionTypeID(in.ID)
	if err != nil {
		return nil, err
	}
	out, err := c.Reset(ctx, id, governance.CallerID(ctx))
	if err != nil {
		return nil, c.notFound(ctx, err)
	}
	return httpapi.OK(out), nil
}

func actionTypeID(raw string) (uuid.UUID, error) {
	id, err := uuid.Parse(raw)
	if err != nil {
		return uuid.Nil, huma.Error400BadRequest("id is an action type id")
	}
	return id, nil
}

// found writes the error response for err and reports whether there was none.
func (c *ActionTypes) notFound(ctx context.Context, err error) error {
	if errors.Is(err, ErrNoActionType) {
		return huma.Error404NotFound("no such action type")
	}
	c.log.ErrorContext(ctx, "action type", "error", err)
	return huma.Error500InternalServerError("couldn't read the action type")
}
