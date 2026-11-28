package alerts

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/alerts/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

const listLimit = 500

// Register adds the alerts API.
func (m *Module) Register(api huma.API) {
	tags := []string{"Alerts"}
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindAlert), huma.Operation{
		OperationID: "list-alerts", Method: http.MethodGet, Path: "/api/alerts",
		Summary: "List alerts, newest first", Tags: tags,
	}, m.list)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindAlert), huma.Operation{
		OperationID: "get-alert", Method: http.MethodGet, Path: "/api/alerts/{id}",
		Summary: "Get an alert", Tags: tags,
	}, m.get)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindAlert), huma.Operation{
		OperationID: "acknowledge-alert", Method: http.MethodPost, Path: "/api/alerts/{id}/acknowledge",
		Summary: "Record that the signed-in person is working an open alert", Tags: tags,
	}, m.acknowledge)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindAlert), huma.Operation{
		OperationID: "suppress-alert", Method: http.MethodPost, Path: "/api/alerts/{id}/suppress",
		Summary: "Silence an unresolved alert until a time", Tags: tags,
	}, m.suppress)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindAlert), huma.Operation{
		OperationID: "reopen-alert", Method: http.MethodPost, Path: "/api/alerts/{id}/reopen",
		Summary: "Return an acknowledged or suppressed alert to open", Tags: tags,
	}, m.reopen)
	httpapi.Register(api, httpapi.Authorized(governance.ActionRead, governance.KindAlert), huma.Operation{
		OperationID: "list-alert-rules", Method: http.MethodGet, Path: "/api/alert-rules",
		Summary: "List how each source's events become alerts", Tags: tags,
	}, m.listRules)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindAlert), huma.Operation{
		OperationID: "put-alert-rule", Method: http.MethodPut, Path: "/api/alert-rules/{source}",
		Summary: "Declare how a source's events open and resolve alerts", Tags: tags,
	}, m.putRule)
	httpapi.Register(api, httpapi.Authorized(governance.ActionUpdate, governance.KindAlert), huma.Operation{
		OperationID: "delete-alert-rule", Method: http.MethodDelete, Path: "/api/alert-rules/{source}",
		Summary: "Stop a source's events opening alerts", Tags: tags,
		DefaultStatus: http.StatusNoContent,
	}, m.deleteRule)
}

type listInput struct {
	State      string `query:"state" enum:"open,acknowledged,resolved,suppressed" doc:"Only alerts in this state"`
	Severity   string `query:"severity" enum:"critical,high,medium,low,info"`
	Source     string `query:"source" format:"uuid" doc:"Only alerts from this source"`
	TargetKind string `query:"target_kind"`
	Target     string `query:"target" doc:"Only alerts about this target ID"`
}

func (m *Module) list(ctx context.Context, in *listInput) (*httpapi.Reply[[]Alert], error) {
	f := store.Filter{State: in.State, Severity: in.Severity, TargetKind: in.TargetKind, TargetID: in.Target, Limit: listLimit}
	if in.Source != "" {
		id, err := uuid.Parse(in.Source)
		if err != nil {
			return nil, huma.Error400BadRequest("source must be a UUID")
		}
		f.SourceID = uuid.NullUUID{UUID: id, Valid: true}
	}
	rows, err := m.store.List(ctx, m.orgID, f)
	if err != nil {
		return nil, m.fail(ctx, "list alerts", err)
	}
	out := make([]Alert, 0, len(rows))
	for _, a := range rows {
		out = append(out, viewOf(a))
	}
	return httpapi.OK(out), nil
}

type idInput struct {
	ID string `path:"id" format:"uuid"`
}

func (m *Module) get(ctx context.Context, in *idInput) (*httpapi.Reply[Alert], error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, huma.Error400BadRequest("ID must be a UUID")
	}
	a, err := m.store.Get(ctx, m.orgID, id)
	return m.reply(ctx, a, err)
}

func (m *Module) acknowledge(ctx context.Context, in *idInput) (*httpapi.Reply[Alert], error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, huma.Error400BadRequest("ID must be a UUID")
	}
	a, err := m.store.Acknowledge(ctx, m.orgID, id, governance.CallerID(ctx))
	return m.reply(ctx, a, err)
}

type suppressInput struct {
	ID   string `path:"id" format:"uuid"`
	Body struct {
		Until time.Time `json:"until" doc:"When the alert is open again if it hasn't resolved"`
	}
}

func (m *Module) suppress(ctx context.Context, in *suppressInput) (*httpapi.Reply[Alert], error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, huma.Error400BadRequest("ID must be a UUID")
	}
	if !in.Body.Until.After(time.Now()) {
		return nil, huma.Error400BadRequest("until must be in the future")
	}
	a, err := m.store.Suppress(ctx, m.orgID, id, in.Body.Until)
	return m.reply(ctx, a, err)
}

func (m *Module) reopen(ctx context.Context, in *idInput) (*httpapi.Reply[Alert], error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, huma.Error400BadRequest("ID must be a UUID")
	}
	a, err := m.store.Reopen(ctx, m.orgID, id)
	return m.reply(ctx, a, err)
}

func (m *Module) reply(ctx context.Context, a store.Alert, err error) (*httpapi.Reply[Alert], error) {
	switch {
	case errors.Is(err, ErrNotFound):
		return nil, huma.Error404NotFound("no such alert")
	case errors.Is(err, ErrTransition):
		return nil, huma.Error409Conflict("the alert's state doesn't allow that")
	case err != nil:
		return nil, m.fail(ctx, "change alert", err)
	}
	return httpapi.OK(viewOf(a)), nil
}

func (m *Module) fail(ctx context.Context, what string, err error) error {
	m.log.ErrorContext(ctx, what, "error", err)
	return huma.Error500InternalServerError("couldn't " + what)
}

// Rule is how one source's events become alerts: the event types that open and
// resolve one, and the payload paths (dotted, such as "labels.alertname") that
// hold its key, title, severity and target.
type Rule struct {
	SourceID        uuid.UUID `json:"source_id"`
	OpenType        string    `json:"open_type" doc:"The event type that opens or refreshes an alert"`
	ResolveType     string    `json:"resolve_type" doc:"The event type that resolves it"`
	KeyPath         string    `json:"key_path" doc:"Path of the source's own identifier for the condition; a repeat or a resolve finds the open alert by it"`
	TitlePath       string    `json:"title_path"`
	SummaryPath     string    `json:"summary_path,omitzero"`
	SeverityPath    string    `json:"severity_path,omitzero"`
	DefaultSeverity string    `json:"default_severity" enum:"critical,high,medium,low,info" doc:"Used when the severity path is empty or holds another value"`
	TargetKind      string    `json:"target_kind"`
	TargetPath      string    `json:"target_path" doc:"Path of the ID of what the alert is about"`
	LabelsPath      string    `json:"labels_path,omitzero" doc:"Path of an object kept as the alert's labels"`
}

func (m *Module) listRules(ctx context.Context, _ *struct{}) (*httpapi.Reply[[]Rule], error) {
	rows, err := m.store.Rules(ctx, m.orgID)
	if err != nil {
		return nil, m.fail(ctx, "list alert rules", err)
	}
	out := make([]Rule, 0, len(rows))
	for _, r := range rows {
		out = append(out, ruleOf(r))
	}
	return httpapi.OK(out), nil
}

type ruleInput struct {
	Source string `path:"source" format:"uuid" doc:"The source's ID"`
	Body   struct {
		OpenType        string `json:"open_type" minLength:"1"`
		ResolveType     string `json:"resolve_type" minLength:"1"`
		KeyPath         string `json:"key_path" minLength:"1"`
		TitlePath       string `json:"title_path" minLength:"1"`
		SummaryPath     string `json:"summary_path,omitzero"`
		SeverityPath    string `json:"severity_path,omitzero"`
		DefaultSeverity string `json:"default_severity,omitzero" enum:"critical,high,medium,low,info"`
		TargetKind      string `json:"target_kind" minLength:"1"`
		TargetPath      string `json:"target_path" minLength:"1"`
		LabelsPath      string `json:"labels_path,omitzero"`
	}
}

func (m *Module) putRule(ctx context.Context, in *ruleInput) (*httpapi.Reply[Rule], error) {
	source, err := uuid.Parse(in.Source)
	if err != nil {
		return nil, huma.Error400BadRequest("source must be a UUID")
	}
	b := in.Body
	if b.OpenType == b.ResolveType {
		return nil, huma.Error400BadRequest("open_type and resolve_type must differ")
	}
	if b.DefaultSeverity == "" {
		b.DefaultSeverity = "medium"
	}
	r := store.Rule{
		OrgID: m.orgID, SourceID: source, OpenType: b.OpenType, ResolveType: b.ResolveType, KeyPath: b.KeyPath,
		TitlePath: b.TitlePath, SummaryPath: b.SummaryPath, SeverityPath: b.SeverityPath,
		DefaultSeverity: b.DefaultSeverity, TargetKind: b.TargetKind, TargetPath: b.TargetPath, LabelsPath: b.LabelsPath,
	}
	if err := m.store.PutRule(ctx, r); err != nil {
		return nil, m.fail(ctx, "save alert rule", err)
	}
	return httpapi.OK(ruleOf(r)), nil
}

type sourceInput struct {
	Source string `path:"source" format:"uuid"`
}

func (m *Module) deleteRule(ctx context.Context, in *sourceInput) (*struct{}, error) {
	source, err := uuid.Parse(in.Source)
	if err != nil {
		return nil, huma.Error400BadRequest("source must be a UUID")
	}
	switch err := m.store.DeleteRule(ctx, m.orgID, source); {
	case errors.Is(err, ErrNotFound):
		return nil, huma.Error404NotFound("that source has no alert rule")
	case err != nil:
		return nil, m.fail(ctx, "delete alert rule", err)
	}
	return nil, nil
}

func ruleOf(r store.Rule) Rule {
	return Rule{
		SourceID: r.SourceID, OpenType: r.OpenType, ResolveType: r.ResolveType, KeyPath: r.KeyPath,
		TitlePath: r.TitlePath, SummaryPath: r.SummaryPath, SeverityPath: r.SeverityPath,
		DefaultSeverity: r.DefaultSeverity, TargetKind: r.TargetKind, TargetPath: r.TargetPath, LabelsPath: r.LabelsPath,
	}
}
