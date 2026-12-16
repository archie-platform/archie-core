package audit

import (
	"context"
	"encoding/csv"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/audit/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

const (
	exportFormatJSONL = "jsonl"
	exportFormatCSV   = "csv"
)

type eventsInput struct {
	Category string    `query:"category" doc:"Only events in this category"`
	Action   string    `query:"action" doc:"Only events for this action"`
	Actor    string    `query:"actor" doc:"Only events by this actor ID"`
	Since    time.Time `query:"since" doc:"Only events recorded at or after this time"`
	Until    time.Time `query:"until" doc:"Only events recorded before this time"`
	Limit    int       `query:"limit" default:"100" minimum:"1" maximum:"1000" doc:"How many events to return"`
	Offset   int       `query:"offset" default:"0" minimum:"0" doc:"How many of the newest matching events to skip"`
}

type exportInput struct {
	Category string    `query:"category" doc:"Only events in this category"`
	Action   string    `query:"action" doc:"Only events for this action"`
	Actor    string    `query:"actor" doc:"Only events by this actor ID"`
	Since    time.Time `query:"since" doc:"Only events recorded at or after this time"`
	Until    time.Time `query:"until" doc:"Only events recorded before this time"`
	Limit    int       `query:"limit" default:"1000" minimum:"1" maximum:"1000" doc:"Maximum number of events to export"`
	Offset   int       `query:"offset" default:"0" minimum:"0" doc:"How many of the newest matching events to skip"`
	Format   string    `query:"format" default:"jsonl" enum:"jsonl,csv" doc:"Export format: jsonl or csv"`
}

type eventsBody struct {
	Events []Event `json:"events"`
	More   bool    `json:"more" doc:"Whether older events match beyond this page"`
}

// Register adds the Cedar-gated audit query and export routes.
func (m *Module) Register(api huma.API) {
	tags := []string{"Audit"}
	httpapi.Register(api, httpapi.Authorized(governance.ActionReadAudit, governance.KindAudit).Sensitive(), huma.Operation{
		OperationID: "list-audit-events",
		Method:      http.MethodGet,
		Path:        "/api/audit/events",
		Summary:     "List append-only audit events",
		Tags:        tags,
	}, m.listEvents)
	httpapi.Register(api, httpapi.Authorized(governance.ActionReadAudit, governance.KindAudit).Sensitive(), huma.Operation{
		OperationID: "export-audit-events",
		Method:      http.MethodGet,
		Path:        "/api/audit/events/export",
		Summary:     "Export append-only audit events as JSONL or CSV",
		Tags:        tags,
		Responses: map[string]*huma.Response{"200": {
			Description: "Audit events exported as JSON Lines or CSV",
			Content: map[string]*huma.MediaType{
				"application/x-ndjson": {Schema: &huma.Schema{Type: huma.TypeString}},
				"text/csv":             {Schema: &huma.Schema{Type: huma.TypeString}},
			},
		}},
	}, m.exportEvents)
	httpapi.Register(api, httpapi.Authorized(governance.ActionReadAudit, governance.KindAudit), huma.Operation{
		OperationID: "list-audit-vocabulary",
		Method:      http.MethodGet,
		Path:        "/api/audit/vocabulary",
		Summary:     "List the categories and actions recorded in the audit log, for building filters",
		Tags:        tags,
	}, m.listVocabulary)
}

// categoryActions is one audit category with the actions recorded under it.
type categoryActions struct {
	Category string   `json:"category"`
	Actions  []string `json:"actions"`
}

type vocabularyBody struct {
	Categories []categoryActions `json:"categories"`
}

// listVocabulary lists the categories and actions the organisation's audit log
// actually holds, so a client builds its filter from the server rather than
// from a hardcoded list.
func (m *Module) listVocabulary(ctx context.Context, _ *struct{}) (*httpapi.Reply[vocabularyBody], error) {
	if m.store == nil {
		return nil, huma.Error503ServiceUnavailable("audit store is unavailable")
	}
	rows, err := m.store.Vocabulary(ctx, m.callerOrg(ctx))
	if err != nil {
		if m.log != nil {
			m.log.ErrorContext(ctx, "list audit vocabulary", "error", err)
		}
		return nil, huma.Error500InternalServerError("could not list audit vocabulary")
	}
	out := make([]categoryActions, 0, len(rows))
	for _, row := range rows {
		if len(out) == 0 || out[len(out)-1].Category != row.Category {
			out = append(out, categoryActions{Category: row.Category, Actions: []string{}})
		}
		last := &out[len(out)-1]
		last.Actions = append(last.Actions, row.Action)
	}
	return httpapi.OK(vocabularyBody{Categories: out}), nil
}

func (m *Module) listEvents(ctx context.Context, in *eventsInput) (*httpapi.Reply[eventsBody], error) {
	if m.store == nil {
		return nil, huma.Error503ServiceUnavailable("audit store is unavailable")
	}
	f := Filter{
		OrgID:    m.callerOrg(ctx),
		Category: in.Category,
		Action:   in.Action,
		Actor:    in.Actor,
		Since:    in.Since,
		Until:    in.Until,
		Limit:    in.Limit,
		Offset:   in.Offset,
	}
	if err := f.Validate(); err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	rows, err := m.store.List(ctx, store.Filter{
		OrgID:    f.OrgID,
		Category: f.Category,
		Action:   f.Action,
		ActorID:  f.Actor,
		Since:    f.Since,
		Until:    f.Until,
		Limit:    f.Limit + 1,
		Offset:   f.Offset,
	})
	if err != nil {
		if m.log != nil {
			m.log.ErrorContext(ctx, "list audit events", "error", err)
		}
		return nil, huma.Error500InternalServerError("could not list audit events")
	}
	more := len(rows) > f.Limit
	events := eventsFromRows(rows[:min(len(rows), f.Limit)])
	return httpapi.OK(eventsBody{Events: events, More: more}), nil
}

func (m *Module) exportEvents(ctx context.Context, in *exportInput) (*huma.StreamResponse, error) {
	if m.store == nil {
		return nil, huma.Error503ServiceUnavailable("audit store is unavailable")
	}
	format := in.Format
	if format == "" {
		format = exportFormatJSONL
	}
	if format != exportFormatJSONL && format != exportFormatCSV {
		return nil, huma.Error400BadRequest(fmt.Sprintf("unsupported export format %q", format))
	}
	f := Filter{
		OrgID:    m.callerOrg(ctx),
		Category: in.Category,
		Action:   in.Action,
		Actor:    in.Actor,
		Since:    in.Since,
		Until:    in.Until,
		Limit:    in.Limit,
		Offset:   in.Offset,
	}
	if err := f.Validate(); err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	events, err := m.List(ctx, f)
	if err != nil {
		if errors.Is(err, ErrInvalidFilter) {
			return nil, huma.Error400BadRequest(err.Error())
		}
		if m.log != nil {
			m.log.ErrorContext(ctx, "export audit events", "error", err)
		}
		return nil, huma.Error500InternalServerError("could not export audit events")
	}
	return &huma.StreamResponse{Body: func(hc huma.Context) {
		writeExport(hc, format, events)
	}}, nil
}

// callerOrg is the organisation audit events are recorded under: the
// module's own, which is the one this binary writes and the one every other
// list reads. A principal's org is the access model's key and differs from
// it, so filtering by it matched nothing and left the audit log empty.
func (m *Module) callerOrg(context.Context) string {
	return m.orgID
}

func writeExport(hc huma.Context, format string, events []Event) {
	hc.SetHeader("Cache-Control", "no-store")
	w := hc.BodyWriter()
	if format == exportFormatCSV {
		hc.SetHeader("Content-Type", "text/csv; charset=utf-8")
		hc.SetHeader("Content-Disposition", `attachment; filename="audit-events.csv"`)
		hc.SetStatus(http.StatusOK)
		_ = writeCSV(w, events)
		return
	}
	hc.SetHeader("Content-Type", "application/x-ndjson; charset=utf-8")
	hc.SetHeader("Content-Disposition", `attachment; filename="audit-events.jsonl"`)
	hc.SetStatus(http.StatusOK)
	_ = writeJSONL(w, events)
}

func writeJSONL(w io.Writer, events []Event) error {
	for _, ev := range events {
		raw, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		if _, err := w.Write(raw); err != nil {
			return err
		}
		if _, err := w.Write([]byte("\n")); err != nil {
			return err
		}
	}
	return nil
}

func writeCSV(w io.Writer, events []Event) error {
	cw := csv.NewWriter(w)
	header := []string{
		"id", "org_id", "at", "category", "action",
		"actor_id", "actor_kind", "resource_kind", "resource_id",
		"outcome", "trace_id", "detail",
	}
	if err := cw.Write(header); err != nil {
		return err
	}
	for _, ev := range events {
		detail := formatDetailString(ev.Detail)
		row := []string{
			neutralizeCSVFormula(ev.ID.String()),
			neutralizeCSVFormula(ev.OrgID),
			neutralizeCSVFormula(ev.At.UTC().Format(time.RFC3339Nano)),
			neutralizeCSVFormula(ev.Category),
			neutralizeCSVFormula(ev.Action),
			neutralizeCSVFormula(ev.ActorID),
			neutralizeCSVFormula(ev.ActorKind),
			neutralizeCSVFormula(ev.ResourceKind),
			neutralizeCSVFormula(ev.ResourceID),
			neutralizeCSVFormula(ev.Outcome),
			neutralizeCSVFormula(ev.TraceID),
			neutralizeCSVFormula(detail),
		}
		if err := cw.Write(row); err != nil {
			return err
		}
	}
	cw.Flush()
	return cw.Error()
}

func formatDetailString(detail any) string {
	if detail == nil {
		return "{}"
	}
	if raw, ok := detail.(jsontext.Value); ok {
		if len(raw) == 0 {
			return "{}"
		}
		return string(raw)
	}
	raw, err := json.Marshal(detail)
	if err != nil {
		return "{}"
	}
	return string(raw)
}

// neutralizeCSVFormula prefixes spreadsheet formula triggers (=, +, -, @, tab,
// carriage return) with a single quote so exported CSV cells cannot execute as
// formulas when opened in Excel or LibreOffice Calc.
func neutralizeCSVFormula(s string) string {
	if s == "" {
		return s
	}
	switch s[0] {
	case '=', '+', '-', '@', '\t', '\r':
		return "'" + s
	}
	return s
}
