package archie

import (
	"log/slog"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
	"github.com/archie-platform/archie-core/internal/platform/httpapi"
	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/modules/alerts"
	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/chat"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/dashboard"
	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/memory"
	"github.com/archie-platform/archie-core/modules/proposals"
	"github.com/archie-platform/archie-core/modules/runners"
	"github.com/archie-platform/archie-core/modules/runs"
	"github.com/archie-platform/archie-core/modules/system"
)

// apiModules are the modules that serve the HTTP API.
type apiModules struct {
	settings    *governance.Module
	conns       *connectors.Module
	system      *system.Module
	tell        *deliveries.Module
	allow       *approvals.Module
	actionTypes *judgement.ActionTypes
	policies    *judgement.Policies
	hear        *events.Module
	judge       *judgement.Module
	engine      *runs.Engine
	runners     *runners.Module
	chat        *chat.Module
	proposals   *proposals.Module
	alerts      *alerts.Module
	notes       *memory.Module
	auditLog    *audit.Module
	db          *sqlx.DB
	bundleLog   *slog.Logger
	live        *hub.Hub
}

func (m apiModules) register(api huma.API) {
	m.settings.Register(api)
	m.settings.RegisterAccounts(api)
	m.settings.RegisterOrganisations(api)
	m.settings.RegisterAccess(api)
	m.settings.RegisterSecurityAdmin(api)
	m.conns.Register(api)
	m.system.Register(api)
	m.tell.Register(api)
	m.allow.Register(api)
	m.actionTypes.Register(api, m.allow)
	m.policies.Register(api)
	m.hear.Register(api)
	m.judge.Register(api)
	m.engine.Register(api, orgID, m.hear, m.judge, m.allow)
	m.runners.Register(api)
	m.proposals.Register(api)
	m.alerts.Register(api)
	m.chat.Register(api)
	// The memory routes are served once the root wires the module, which it
	// does after the modules that read it are built.
	if m.notes != nil {
		m.notes.Register(api)
	}
	if m.auditLog != nil {
		m.auditLog.Register(api)
	}
	RegisterBundleAPI(api, m.db, m.conns, m.bundleLog, m.settings.RequireSecurityAdmin)
	dashboard.Register(api, m.live)
}

// Document returns the API's OpenAPI document as YAML. It makes the same
// registrations the server does, on modules with nothing behind them, so it
// needs no database.
func Document() ([]byte, error) {
	settings := &governance.Module{}
	_, api := emptyAPI(settings.Authenticator(""), settings)
	return api.OpenAPI().YAML()
}

// emptyAPI registers every route on modules with nothing behind them.
func emptyAPI(auth httpapi.Authenticator, authz httpapi.Authorizer) (*http.ServeMux, huma.API) {
	mux := http.NewServeMux()
	settings := &governance.Module{}
	api := httpapi.New(mux, buildinfo.Version, auth, authz, nil)
	apiModules{
		settings: settings, conns: &connectors.Module{}, system: &system.Module{},
		tell: &deliveries.Module{}, allow: &approvals.Module{}, actionTypes: &judgement.ActionTypes{},
		policies: &judgement.Policies{}, hear: &events.Module{}, judge: &judgement.Module{},
		engine: &runs.Engine{}, runners: &runners.Module{}, chat: &chat.Module{}, proposals: &proposals.Module{}, alerts: &alerts.Module{},
		notes: &memory.Module{}, auditLog: &audit.Module{}, bundleLog: slog.New(slog.DiscardHandler), live: hub.New(),
	}.register(api)
	return mux, api
}
