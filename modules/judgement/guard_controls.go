package judgement

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"strconv"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/governance"
)

// guardScanLimit bounds the decisions the control page reads to find a
// guard's last recorded standing.
const guardScanLimit = 200

// GuardControl is one guard as the Controls page shows it: built-in guards and
// every guard extension installation (running, disabled, or failed), with its
// configuration and the last model judgement recorded for it.
type GuardControl struct {
	ID             uuid.UUID            `json:"id"`
	Name           string               `json:"name"`
	Description    string               `json:"description,omitempty"`
	InstallationID string               `json:"installation_id,omitempty"`
	Package        string               `json:"package,omitempty"`
	Scope          string               `json:"scope,omitempty"`
	BuiltIn        bool                 `json:"built_in,omitempty"`
	Version        string               `json:"version,omitempty"`
	Digest         string               `json:"digest,omitempty"`
	Advisory       bool                 `json:"advisory"`
	Enabled        bool                 `json:"enabled"`
	State          string               `json:"state,omitempty"`
	Status         string               `json:"status"`
	Error          string               `json:"error,omitempty"`
	Settings       map[string]string    `json:"settings"`
	SettingsSchema []connectors.Setting `json:"settings_schema"`
	Latest         *JudgeStanding       `json:"latest,omitempty"`
}

type guardInstallationLister interface {
	GuardInstallations(ctx context.Context) ([]connectors.ExtensionView, error)
}

// JudgeStanding is the last model judgement a guard recorded: what the judge
// answered, whether its eval counts it, and the date that eval is from.
type JudgeStanding struct {
	Model          string    `json:"model,omitempty"`
	Trusted        bool      `json:"trusted"`
	AdvisoryReason string    `json:"advisory_reason,omitempty"`
	EvalDate       string    `json:"eval_date,omitempty"`
	Answer         string    `json:"answer,omitempty"`
	At             time.Time `json:"at"`
}

func guardID(g Guard) uuid.UUID {
	if s, ok := g.(stableID); ok && s.ID() != uuid.Nil {
		return s.ID()
	}
	return builtInGuardID(g.Name())
}

// Guards returns each built-in guard and every guard extension installation with
// its configuration and the last model judgement recorded for it.
func (m *Module) Guards(ctx context.Context) ([]GuardControl, error) {
	out := make([]GuardControl, 0, len(m.guards))
	for _, g := range m.guards {
		latest, err := m.latestJudge(ctx, g.Name())
		if err != nil {
			return nil, err
		}
		var version, digest, description string
		if id, ok := g.(identified); ok {
			version, digest = id.Version(), id.Digest()
		}
		if d, ok := g.(described); ok {
			description = d.Description()
		}
		out = append(out, GuardControl{
			ID:          guardID(g),
			Name:        g.Name(),
			Description: description,
			BuiltIn:     true,
			Version:     version,
			Digest:      digest,
			Advisory:    g.Advisory(),
			Enabled:     true,
			State:       "running",
			Settings:    map[string]string{},
			Latest:      latest,
		})
	}
	if m.extensions != nil {
		ext, err := m.extensionGuards(ctx)
		if err != nil {
			return nil, err
		}
		out = append(out, ext...)
	}
	for i := range out {
		out[i].Status = guardStatus(out[i].BuiltIn, out[i].Enabled, out[i].State, out[i].Error)
	}
	return out, nil
}

func (m *Module) extensionGuards(ctx context.Context) ([]GuardControl, error) {
	runningByID := map[uuid.UUID]*connectors.Guard{}
	runningByName := map[string]*connectors.Guard{}
	running := m.extensions.Guards(ctx)
	for _, g := range running {
		if id := g.ID(); id != uuid.Nil {
			runningByID[id] = g
		}
		runningByName[g.Name()] = g
	}
	if lister, ok := m.extensions.(guardInstallationLister); ok {
		views, err := lister.GuardInstallations(ctx)
		if err == nil && views != nil {
			return m.viewsToGuards(ctx, views, runningByID, runningByName)
		}
	}
	out := make([]GuardControl, 0, len(running))
	for _, g := range running {
		latest, err := m.latestJudge(ctx, g.Name())
		if err != nil {
			return nil, err
		}
		id := g.ID()
		var instID string
		if id != uuid.Nil {
			instID = id.String()
		} else {
			id = builtInGuardID(g.Name())
		}
		out = append(out, GuardControl{
			ID:             id,
			Name:           g.Name(),
			InstallationID: instID,
			Version:        g.Version(),
			Digest:         g.Digest(),
			Advisory:       g.Advisory(),
			Enabled:        true,
			State:          "running",
			Settings:       g.Settings(),
			SettingsSchema: g.SettingsSchema(),
			Latest:         latest,
		})
	}
	return out, nil
}

func (m *Module) viewsToGuards(ctx context.Context, views []connectors.ExtensionView, runningByID map[uuid.UUID]*connectors.Guard, runningByName map[string]*connectors.Guard) ([]GuardControl, error) {
	out := make([]GuardControl, 0, len(views))
	for _, v := range views {
		advisory := false
		if g := runningByID[v.ID]; g != nil {
			advisory = g.Advisory()
		} else if g := runningByName[v.Name]; g != nil {
			advisory = g.Advisory()
		}
		latest, err := m.latestJudge(ctx, v.Name)
		if err != nil {
			return nil, err
		}
		out = append(out, GuardControl{
			ID:             v.ID,
			Name:           v.Name,
			Description:    v.Description,
			InstallationID: v.ID.String(),
			Package:        v.Package,
			Scope:          v.Scope,
			Version:        v.Version,
			Digest:         v.Digest,
			Advisory:       advisory,
			Enabled:        v.Enabled,
			State:          v.State,
			Error:          v.Error,
			Settings:       v.Settings,
			SettingsSchema: v.SettingsSchema,
			Latest:         latest,
		})
	}
	return out, nil
}

// latestJudge finds the newest verdict a guard recorded with a model judge.
func (m *Module) latestJudge(ctx context.Context, guard string) (*JudgeStanding, error) {
	if m.queries == nil {
		return nil, nil
	}
	recent, err := m.queries.RecentBodies(ctx, m.orgID, guardScanLimit)
	if err != nil {
		return nil, err
	}
	for _, row := range recent {
		var body Decision
		if err := json.Unmarshal(row.Body, &body); err != nil {
			continue
		}
		for _, v := range body.Verdicts {
			if v.Guard != guard || len(v.Judges) == 0 {
				continue
			}
			j := v.Judges[len(v.Judges)-1]
			return &JudgeStanding{
				Model: j.Model, Trusted: j.Trusted, AdvisoryReason: j.AdvisoryReason,
				EvalDate: j.EvalDate, Answer: j.Answer, At: row.CreatedAt,
			}, nil
		}
	}
	return nil, nil
}

// Register adds the guards API.
func (m *Module) Register(api huma.API) {
	read := httpapi.Authorized(governance.ActionRead, governance.KindGuard).Sensitive()
	httpapi.Register(api, read, huma.Operation{
		OperationID: "list-guard-controls", Method: http.MethodGet, Path: "/api/controls/guards",
		Summary: "List each guard with its last recorded judgement", Tags: []string{"Controls"},
	}, m.listGuards)
	httpapi.Register(api, read, huma.Operation{
		OperationID: "get-guard-control", Method: http.MethodGet, Path: "/api/controls/guards/{id}",
		Summary: "Get one guard with its last recorded judgement", Tags: []string{"Controls"},
	}, m.getGuard)
}

type listGuardsInput struct {
	SysQuery string `query:"sys_query" doc:"Conditions every row must meet, joined by ^: field=value, field!=value or fieldLIKEtext; applied to the rows the limit returns"`
}

type guardControlInput struct {
	ID string `path:"id" doc:"The guard's stable id, or its name as a deprecated alias"`
}

// guardFilterFields are what a guard list's filter may compare.
var guardFilterFields = httpapi.Fields[GuardControl]{
	"id":       func(v GuardControl) string { return v.ID.String() },
	"name":     func(v GuardControl) string { return v.Name },
	"package":  func(v GuardControl) string { return v.Package },
	"scope":    func(v GuardControl) string { return v.Scope },
	"version":  func(v GuardControl) string { return v.Version },
	"advisory": func(v GuardControl) string { return strconv.FormatBool(v.Advisory) },
	"enabled":  func(v GuardControl) string { return strconv.FormatBool(v.Enabled) },
	"state":    func(v GuardControl) string { return v.State },
}

// guardStatuses are the states a guard control can report. A client renders a
// row's badge from this, so the vocabulary is the server's.
var guardStatuses = []httpapi.Status{
	{Value: "running", Label: "Running", Tone: "ok"},
	{Value: "failed", Label: "Failed", Tone: "danger"},
	{Value: "disabled", Label: "Disabled", Tone: "idle"},
	{Value: "stopped", Label: "Stopped", Tone: "idle"},
}

// guardStatus names the state a guard is in. A built-in guard runs in the
// process, so it reports running whatever the installation it shadows says; a
// failed evaluation outranks a running flag, because the guard is not judging.
func guardStatus(builtIn, enabled bool, state, failure string) string {
	switch {
	case builtIn || state == "running":
		return "running"
	case failure != "" || state == "failed":
		return "failed"
	case !enabled:
		return "disabled"
	default:
		return "stopped"
	}
}

func (m *Module) listGuards(ctx context.Context, in *listGuardsInput) (*httpapi.Reply[httpapi.List[GuardControl]], error) {
	names := httpapi.FieldNames(guardFilterFields)
	conds, err := httpapi.ParseQuery(in.SysQuery, names)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	out, err := m.Guards(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "list guards", "error", err)
		return nil, huma.Error500InternalServerError("couldn't read the guards")
	}
	return httpapi.OKList(httpapi.Match(conds, guardFilterFields, out), names, guardStatuses), nil
}

func (m *Module) getGuard(ctx context.Context, in *guardControlInput) (*httpapi.Reply[GuardControl], error) {
	guards, err := m.Guards(ctx)
	if err != nil {
		m.log.ErrorContext(ctx, "get guard", "error", err)
		return nil, huma.Error500InternalServerError("couldn't read the guards")
	}
	if uid, err := uuid.Parse(in.ID); err == nil {
		for _, g := range guards {
			if g.ID == uid {
				return httpapi.OK(g), nil
			}
		}
		return nil, huma.Error404NotFound("no such guard")
	}
	for _, g := range guards {
		if g.Name == in.ID {
			return httpapi.OK(g), nil
		}
	}
	return nil, huma.Error404NotFound("no such guard")
}
