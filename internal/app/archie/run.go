// Package archie is the composition root of the single Archie binary. It loads
// the bootstrap config, migrates and opens the database, and serves until the
// context ends. Modules wire themselves in here as they land.
package archie

import (
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"
	"github.com/samcharles93/ai-sdk/runtime"

	"github.com/archie-platform/archie-core/internal/platform/buildinfo"
	"github.com/archie-platform/archie-core/internal/platform/deletions"
	"github.com/archie-platform/archie-core/internal/platform/health"
	"github.com/archie-platform/archie-core/internal/platform/httpjson"
	"github.com/archie-platform/archie-core/internal/platform/hub"
	"github.com/archie-platform/archie-core/internal/platform/pg"
	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/internal/platform/telemetry"
	"github.com/archie-platform/archie-core/modules/alerts"
	"github.com/archie-platform/archie-core/modules/approvals"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/chat"
	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/deliveries"
	"github.com/archie-platform/archie-core/modules/events"
	"github.com/archie-platform/archie-core/modules/governance"
	"github.com/archie-platform/archie-core/modules/judgement"
	"github.com/archie-platform/archie-core/modules/memory"
	"github.com/archie-platform/archie-core/modules/proposals"
	"github.com/archie-platform/archie-core/modules/proposals/artefacts"
	"github.com/archie-platform/archie-core/modules/runners"
	"github.com/archie-platform/archie-core/modules/runs"
	"github.com/archie-platform/archie-core/modules/system"
)

// deletionRecordRetry is how often an incomplete record of a committed deletion
// is retried.
const deletionRecordRetry = 30 * time.Second

// Migrate applies embedded database migrations and grants runtime DML privileges
// using database.owner_url, then exits.
func Migrate(ctx context.Context, configPath string) error {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil)).With("service", "archie", "version", buildinfo.Version)
	dbCfg, err := LoadMigrateConfig(configPath)
	if err != nil {
		return err
	}
	return pg.Migrate(ctx, log, dbCfg.OwnerURL, dbCfg.URL, schemas)
}

// Run boots the binary from the config at configPath and blocks until ctx ends
// or the server fails.
//
// An instance whose owner setup has not committed serves the setup page and
// nothing else: connectors, module routes, the shipped workflow and the worker
// loops all wait for that transaction. Durable state says whether it has already
// happened, so a restart reads that state and starts serving operations
// immediately.
func Run(ctx context.Context, configPath string) error {
	shutdownTelemetry, err := telemetry.Setup(ctx, "archie", buildinfo.Version)
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTelemetry(context.WithoutCancel(ctx)) }()

	log := slog.New(telemetry.NewLogHandler(slog.NewJSONHandler(os.Stdout, nil))).With("service", "archie", "version", buildinfo.Version)

	cfg, err := LoadConfig(configPath)
	if err != nil {
		return err
	}
	db, err := pg.Open(ctx, cfg.Database.URL)
	if err != nil {
		return err
	}
	// The serve lock is taken before the schema is touched: a restore holds it
	// exclusively for as long as it replaces the database and replays the
	// deletions recorded outside it, and no process may migrate or serve during
	// that window.
	holdServe, err := pg.ClaimServe(ctx, db, pg.ServeLockName)
	if err != nil {
		_ = db.Close()
		return fmt.Errorf("claim the database: %w", err)
	}
	defer holdServe()
	// Nothing is served yet, so there is no readiness to report while this retries.
	if err := prepareDatabase(ctx, log, cfg, db); err != nil {
		_ = db.Close()
		return err
	}
	var draining atomic.Bool
	metrics := telemetry.NewMetrics(log)
	metrics.UseDatabase(db.DB)
	b, err := wire(log, cfg, db, &draining, metrics) //nolint:contextcheck // the API's guard derives its context from each request
	if err != nil {
		_ = db.Close()
		return err
	}
	defer b.close(ctx)
	if err := configureSandbox(ctx, b.conns, cfg); err != nil {
		return err
	}

	work, stop := context.WithCancel(ctx)
	defer stop()

	started := make(chan struct{})
	go func() {
		// Startup failures are retried, so only shutdown ends activation.
		_ = activate(work, log, b.settings.AccountSetupRequired, b.settings.SetupDone(), b.ops, b.gate)
		close(started)
	}()

	metricsErr := startMetricsServer(work, log, cfg.MetricsListen, cfg.ShutdownGrace, metrics)
	serveErr := serve(work, log, cfg.Listen, cfg.ShutdownGrace, &draining, b.served)
	stop()
	<-started
	if err := <-metricsErr; err != nil && serveErr == nil {
		serveErr = err
	}
	// Every loop activation began has returned before the caller closes the
	// connectors and the database.
	b.ops.Wait()
	return serveErr
}

func prepareDatabase(ctx context.Context, log *slog.Logger, cfg Config, db *sqlx.DB) error {
	stage := stageMigrate
	if cfg.Database.OwnerURL == "" {
		stage = stageSchemaVerify
	}
	migrateOrVerify := func(ctx context.Context) error {
		if cfg.Database.OwnerURL != "" {
			return pg.Migrate(ctx, log, cfg.Database.OwnerURL, cfg.Database.URL, schemas)
		}
		return pg.VerifySchema(ctx, db)
	}
	if err := retryStartup(ctx, log, func(string) {}, stage, migrateOrVerify); err != nil {
		return err
	}
	// A deletion whose record did not land is completed before anything serves:
	// the database is the authority on what was deleted, the record outside it on
	// what a restore can apply again.
	if added, err := memory.Reconcile(ctx, db, cfg.StateDir); err != nil {
		return fmt.Errorf("complete the record of deletions: %w", err)
	} else if added > 0 {
		log.WarnContext(ctx, "completed the record of deletions", "entries", added)
	}
	// The record is applied to whatever database is here before anything serves.
	// A restore that replaced the database and then failed to apply the record
	// leaves the notes it recorded behind, and those are the ones nobody may see
	// again.
	if applied, err := memory.ReapplyDeletions(ctx, db, cfg.StateDir); err != nil {
		return fmt.Errorf("apply the record of deletions: %w", err)
	} else if applied > 0 {
		log.WarnContext(ctx, "applied the record of deletions", "notes", applied)
	}
	return nil
}

func startMetricsServer(ctx context.Context, log *slog.Logger, addr string, grace time.Duration, metrics *telemetry.Metrics) <-chan error {
	ch := make(chan error, 1)
	if addr == "" || metrics == nil {
		ch <- nil
		return ch
	}
	mux := http.NewServeMux()
	mux.Handle("GET /metrics", metrics.MetricsHandler())
	go func() {
		ch <- serve(ctx, log.With("component", "metrics"), addr, grace, nil, mux)
	}()
	return ch
}

// binary is a wired instance: the surface it serves, and what waits for owner
// setup before it does any work.
type binary struct {
	db     *sqlx.DB
	conns  *connectors.Module
	gate   *gate
	served http.Handler

	settings *governance.Module
	ops      *operations
}

// linkSettings connects governance and connectors in both directions.
func linkSettings(settings *governance.Module, conns *connectors.Module, stateDir string) {
	// A model's key is a credential id resolved through the sealed store in
	// organisation scope with no person attached.
	settings.UseCredentials(orgCredentials{conns: conns, orgID: string(governance.DefaultOrgID)})
	// A credential a model provider uses can't be deleted.
	conns.UseCredentialReferences(settings)
	// An account links a channel account on the connectors that can link.
	settings.UseChannels(conns)
	// A model's window comes from the published catalogue, cached under the
	// state directory so a restart reads it from disk.
	settings.UseModelCatalogue(filepath.Join(stateDir, "model-catalogue.json"))
}

func newActionTypes(db *sqlx.DB, log *slog.Logger, orgID string, settings *governance.Module) *judgement.ActionTypes {
	at := judgement.NewActionTypes(db, log.With("module", "judgement"), orgID)
	at.UseProposeAfter(settings.ProposeAutonomyAfter)
	return at
}

// wire builds every module and registers its routes. Nothing operational
// starts here: the routes are wired on a mux the gate holds back, and Start
// brings them up once owner setup has committed.
func wire(log *slog.Logger, cfg Config, db *sqlx.DB, draining *atomic.Bool, metrics *telemetry.Metrics) (*binary, error) {
	checks := newHealthChecks(db, draining)

	runtime.RegisterBuiltinClasses()
	settings := governance.NewModule(db, log.With("module", "governance"), orgID)
	mux := http.NewServeMux()
	auditLog := audit.NewModule(db, log.With("module", "audit"), orgID)
	api, requests := newAuditedAPI(mux, log, auditLog, settings, cfg.AdminTokenSHA256)

	conns, err := connectors.NewModule(db, log.With("module", "connectors"), connectors.Sealing{
		Identity: cfg.AgeIdentity, Backups: cfg.AgeBackupRecipients,
	}, filepath.Join(cfg.StateDir, "extensions"))
	if err != nil {
		return nil, err
	}
	if err := configureConnectors(conns, cfg); err != nil {
		return nil, err
	}
	linkSettings(settings, conns, cfg.StateDir)

	sys := system.New(system.Bootstrap{
		Sealing: cfg.AgeIdentity != "",
	}, cfg.AdminTokenSHA256, log.With("module", "system"))
	// A rotated admin token is stored in the control plane and wins over the
	// hash in the config file.
	sys.UseAdminTokens(settings)

	live := hub.New()
	// Messages go to the composer and to the addressee's linked channels, or
	// broadcast to every active message channel when there is no addressee.
	tell := deliveries.NewModule(db, log.With("module", "deliveries"), orgID, live, conns)

	runnerHub := newRunners(db, log, conns)
	engine := runs.New(db, log.With("module", "runs"), runs.Options{Owner: owner(), Metrics: metrics})
	tell.UseRuns(engine)
	// A run that starts, moves or ends tells every open dashboard to re-read.
	engine.UseLive(live)
	// The organisation sets how many runs execute at once; the engine applies a
	// change within one poll interval.
	engine.UseConcurrency(settings)
	// A model alias a saved workflow names can't be deleted out from under it.
	settings.UseWorkflowAliases(engine)
	talk := chat.NewModule(db, log.With("module", "chat"), orgID, live)
	// A workflow takes its context from the run handle, as a handler takes it
	// from the request.
	actionTypes := newActionTypes(db, log, orgID, settings)
	// An approval request is carried by deliveries, and its answer wakes the run
	// that is waiting on it.
	allow := approvals.NewModule(db, log.With("module", "approvals"), orgID, tell, answers{chat: talk, runs: engine}, actionTypes, settings, settings)
	// Approving an action that can't be undone needs a fresh passkey assertion.
	allow.UseConfirmer(settings)
	// A request that is raised, escalated or answered moves the same way a run
	// does: the dashboard re-reads it.
	allow.UseLive(live)
	policies := judgement.NewPolicies(db, log.With("module", "judgement"), orgID)
	// An answer a channel delivers is an event, and settles its request.
	sealer, err := seal.New(cfg.AgeIdentity, cfg.AgeBackupRecipients)
	if err != nil {
		return nil, err
	}
	settings.UseSealer(sealer)
	hear := events.NewModule(db, log.With("module", "events"), orgID, sealer, eventConnectors{conns}, engine, allow, settings, tell)
	requests.mountWebhooks(mux, hear)
	engine.UseReferrers(hear)
	judge := newJudgement(db, log, conns, actionTypes, policies, settings, hear)
	judge.UseAudit(auditLog)
	wireAuditAndChanges(log, auditLog, settings, allow, policies, conns, tell, hear)
	wireQueueMetrics(metrics, hear, tell, talk)
	remember, err := wireMemory(db, log, cfg.StateDir, checks)
	if err != nil {
		return nil, err
	}
	proposed := newProposals(db, log, orgID, hear, engine, policies, judge, auditLog, talk, remember, actionTypes, conns, settings)
	sys.UseHealth(healthSources(checks, conns, engine, allow, settings, hear))
	apiModules{
		settings: settings, conns: conns, system: sys, tell: tell, allow: allow, actionTypes: actionTypes, policies: policies,
		hear: hear, judge: judge, engine: engine, runners: runnerHub, chat: talk, proposals: proposed, alerts: newAlerts(db, log, auditLog, hear),
		notes: remember, auditLog: auditLog, db: db, bundleLog: log.With("module", "bundles"), live: live,
	}.register(api)
	endpoints := mountToolEndpoints(mux, log, auditLog)
	mux.HandleFunc("/", unclaimed)

	g := newGate(mux)
	return &binary{
		db: db, conns: conns, gate: g, served: instrumented(serveSurface(checks, g), metrics), settings: settings,
		ops: &operations{
			endpoints: endpoints, endpointURL: toolEndpointURL(cfg.Listen),
			log: log, checks: checks, settings: settings, conns: conns, engine: engine, hear: hear,
			tell: tell, talk: talk, judge: judge, allow: allow, remember: remember, proposed: proposed, auditLog: auditLog,
			disableCatalogueUpdates: cfg.Catalogue.DisableAutoUpdate,
			notifyURL:               cfg.Database.URL,
			completeRecord: func(ctx context.Context) (int, error) {
				return memory.Reconcile(ctx, db, cfg.StateDir)
			},
			starterWake: make(chan struct{}, 1),
		},
	}, nil
}

// newRunners returns the runners module, which carries the judged actions of
// installations marked with a runner label to the runners that carry it.
func newRunners(db *sqlx.DB, log *slog.Logger, conns *connectors.Module) *runners.Module {
	m := runners.New(db, log.With("module", "runners"), orgID, runners.Options{})
	conns.UseRemote(m)
	return m
}

// instrumented wraps served with the request metrics when there are any.
func instrumented(served http.Handler, metrics *telemetry.Metrics) http.Handler {
	if metrics == nil {
		return served
	}
	return metrics.Middleware(served)
}

// sandboxToolsPath is where the per-run tool endpoints for sandboxed agents are
// served.
const sandboxToolsPath = "/sandbox/tools"

// mountToolEndpoints serves the endpoints a sandboxed agent calls back with the
// credential issued for its step. The sandbox backend rewrites the loopback
// host of their URL to one the sandbox can reach.
func mountToolEndpoints(mux *http.ServeMux, log *slog.Logger, auditLog *audit.Module) *runs.ToolEndpoints {
	endpoints := runs.NewToolEndpoints(log.With("module", "runs"), auditLog)
	mux.Handle(sandboxToolsPath, endpoints)
	return endpoints
}

// toolEndpointURL is the address sandboxed agents call the tool endpoint at,
// from the address the binary listens on.
func toolEndpointURL(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return ""
	}
	if ip := net.ParseIP(host); host == "" || (ip != nil && ip.IsUnspecified()) {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, port) + sandboxToolsPath
}

// unclaimed answers a path no module registered. The dashboard is served
// separately, so every such path is a JSON 404.
func unclaimed(w http.ResponseWriter, _ *http.Request) {
	httpjson.Error(w, http.StatusNotFound, "no such route")
}

func wireMemory(db *sqlx.DB, log *slog.Logger, stateDir string, checks *health.Registry) (*memory.Module, error) {
	// The record of deletions outlives this process and its database, so the
	// log exists before anything can be deleted: an instance that has run this
	// release and lost its log is a different case from one that never deleted.
	ledger := deletions.NewLog(deletions.Path(stateDir))
	if err := ledger.Ensure(); err != nil {
		return nil, fmt.Errorf("prepare the deletion record: %w", err)
	}
	remember := memory.NewModule(db, orgID, log.With("module", "memory"), ledger)
	deletionCheck := func(context.Context) error {
		if remember.RecordPending() {
			return errors.New("a deletion is committed and its record is still being written")
		}
		return nil
	}
	checks.RegisterStartup("deletion record", deletionCheck)
	checks.Register("deletion record", deletionCheck)
	return remember, nil
}

func configureConnectors(conns *connectors.Module, cfg Config) error {
	if cfg.Catalogue.Location != "" {
		if err := conns.UseDefaultCatalogue(cfg.Catalogue.Location, cfg.Catalogue.PublicKey); err != nil {
			return fmt.Errorf("default catalogue: %w", err)
		}
	}
	if authCfg := cfg.Catalogue.Auth(); !authCfg.Empty() {
		if err := conns.UseCatalogueAuth(authCfg); err != nil {
			return fmt.Errorf("catalogue auth: %w", err)
		}
	}
	if age := cfg.SecretEngines.Age; age.Configured() {
		if err := conns.UseAgeEngine(age.File, age.IdentityFile); err != nil {
			return fmt.Errorf("age secret engine: %w", err)
		}
	}
	return nil
}

func configureSandbox(ctx context.Context, conns *connectors.Module, cfg Config) error {
	if cfg.Sandbox.OpenShell.Token != "" {
		credName := cfg.Sandbox.OpenShell.TokenCredential
		if credName == "" {
			credName = connectors.ReservedGatewayCredential
		}
		if err := conns.SealGatewayToken(ctx, credName, cfg.Sandbox.OpenShell.Token); err != nil {
			return fmt.Errorf("seal openshell gateway token: %w", err)
		}
	}
	if cfg.Sandbox.OpenShell.Address != "" {
		if err := conns.ConfigureSandbox(ctx, cfg.Sandbox.toConnectorsConfig()); err != nil {
			return fmt.Errorf("sandbox host: %w", err)
		}
	}
	return nil
}

func newHealthChecks(db *sqlx.DB, draining *atomic.Bool) *health.Registry {
	checks := health.NewRegistry()
	checks.RegisterStartup("database", db.PingContext)
	checks.Register("database", db.PingContext)
	checks.Register("shutdown", func(context.Context) error {
		if draining != nil && draining.Load() {
			return errors.New("shutting down")
		}
		return nil
	})
	return checks
}

// close revokes the tool endpoints, stops the sandbox host, connectors, and then the database.
func (b *binary) close(ctx context.Context) {
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	b.ops.endpoints.Close()
	_ = b.conns.CloseSandbox(shutdownCtx)
	b.conns.Close()
	_ = b.db.Close()
}

// orgCredentials confines every model-provider credential lookup to orgID with
// no person attached, so a caller's personal credentials are never reachable.
type orgCredentials struct {
	conns *connectors.Module
	orgID string
}

func (c orgCredentials) BearerTokenByID(ctx context.Context, id uuid.UUID) (string, error) {
	return c.conns.BearerTokenByID(connectors.WithScope(ctx, connectors.Scope{OrgID: c.orgID}), id)
}

func (c orgCredentials) BearerCredentialName(ctx context.Context, id uuid.UUID) (string, bool, error) {
	return c.conns.BearerCredentialName(connectors.WithScope(ctx, connectors.Scope{OrgID: c.orgID}), id)
}

func (c orgCredentials) BearerCredentialNames(ctx context.Context) (map[uuid.UUID]string, error) {
	return c.conns.BearerCredentialNames(connectors.WithScope(ctx, connectors.Scope{OrgID: c.orgID}))
}

// eventConnectors adapts the connectors module to the events module's narrower
// Connector interface: events only parses deliveries and streams listeners.
type eventConnectors struct{ conns *connectors.Module }

func (e eventConnectors) Get(ctx context.Context, name string) (events.Connector, bool) {
	c, ok := e.conns.Get(ctx, name)
	if !ok {
		return nil, false
	}
	return c, true
}

func (e eventConnectors) Capabilities(ctx context.Context, connector string) (connectors.Capabilities, bool, error) {
	return e.conns.Capabilities(ctx, connector)
}

// answers wakes whatever asked for an approval: a chat turn, or else the run
// waiting on it.
type answers struct {
	chat *chat.Module
	runs *runs.Engine
}

func (a answers) Signal(ctx context.Context, id uuid.UUID, key string, payload jsontext.Value) error {
	if ours, err := a.chat.Signal(ctx, id, key, payload); err != nil || ours {
		return err
	}
	return a.runs.Signal(ctx, id, key, payload)
}

// newJudgement returns the judgement module with its hard rules, compiled
// guards and change-request rules. A failed action tightens its action type.
// The model-backed guards ask the organisation's decision model, and record that
// they did not judge while none is chosen.
func newJudgement(db *sqlx.DB, log *slog.Logger, conns *connectors.Module, actionTypes *judgement.ActionTypes, policies *judgement.Policies, settings *governance.Module, heard judgement.Events) *judgement.Module {
	guards := judgement.CompiledGuards(judgement.Lookups{
		Facts: judgement.RecordedFacts{Source: conns, Accounts: settings}, Defaults: settings, ActionTypes: actionTypes,
		Events: heard, Calendar: calendar{schedule: settings, external: conns}, Budgets: settings, Counts: judgement.NewSpend(db, orgID), Freezes: settings,
		Policy: policies, Judge: judgement.NewClassifier(settings),
	})
	judge := judgement.NewModule(db, log.With("module", "judgement"), orgID, conns, []judgement.HardRule{policies}, guards, actionTypes)
	judge.UseExtensions(conns)
	judge.UseChangeRules(policies)
	return judge
}

func wireAuditAndChanges(
	log *slog.Logger,
	auditLog *audit.Module,
	settings *governance.Module,
	allow *approvals.Module,
	policies *judgement.Policies,
	conns *connectors.Module,
	tell *deliveries.Module,
	hear *events.Module,
) {
	hear.UseAudit(auditLog)
	tell.UseAudit(auditLog)
	tell.UseLinks(settings)
	settings.UseAudit(func(ctx context.Context, e governance.AuditRecord) {
		audit.Emit(ctx, auditLog, log, audit.Event{
			Category: e.Category, Action: e.Action, ActorID: e.ActorID, ActorKind: e.ActorKind,
			ResourceKind: e.ResourceKind, ResourceID: e.ResourceID, Outcome: e.Outcome, Detail: e.Detail,
		})
	})
	allow.UseAudit(auditLog)
	policies.UseAudit(auditLog)
	conns.UseAudit(auditLog)
	allow.UseChangeRequests(changeRequests{tell: tell})
}

// wireQueueMetrics gives each module that claims work the collector its queue
// families are reported to.
func wireQueueMetrics(metrics *telemetry.Metrics, hear *events.Module, tell *deliveries.Module, talk *chat.Module) {
	hear.UseQueueMetrics(metrics)
	tell.UseQueueMetrics(metrics)
	talk.UseQueueMetrics(metrics)
}

// wireProposalsAndAudit connects the shared artefact store, sends recurring
// causes to proposals, and makes every change commit with its audit row.
func wireProposalsAndAudit(auditLog *audit.Module, engine *runs.Engine, talk *chat.Module, proposed *proposals.Module, remember *memory.Module, hear *events.Module, policies *judgement.Policies, actionTypes *judgement.ActionTypes) {
	wireArtefacts(proposed, engine, hear, policies, actionTypes)
	remember.UseProposals(proposed)
	engine.UseAudit(auditLog)
	talk.UseAudit(auditLog)
	talk.UseAuditEvents(auditLog)
	proposed.UseAudit(auditLog)
	remember.UseAudit(auditLog)
}

type changeRequests struct {
	tell *deliveries.Module
}

func (c changeRequests) Open(ctx context.Context, r approvals.Request) error {
	return c.tell.OpenChangeRequest(ctx, deliveries.ChangeRequest{
		RunID:            r.RunID,
		RequestID:        r.ID,
		Key:              r.Key,
		ShortDescription: "Archie change: " + r.Connector + " " + r.Action,
		Description:      r.Summary,
	})
}

func (c changeRequests) Withdraw(ctx context.Context, r approvals.Request) error {
	reason := "the approval expired"
	if r.State == approvals.StateDiscarded {
		reason = "the approval was discarded"
	}
	return c.tell.WithdrawChangeRequest(ctx, r.RunID, r.ID, r.Key, reason)
}

// orgID is the one organisation until hosting is multi-tenant.
const orgID = "default"

// schemas are the module schemas the runtime role is granted DML on.
var schemas = []string{"runs", "connectors", "events", "governance", "deliveries", "judgement", "approvals", "memory", "alerts", "proposals", "chat", "audit", "runners"}

// owner names this process in run leases.
func owner() string {
	host, err := os.Hostname()
	if err != nil {
		host = "archie"
	}
	return host + ":" + strconv.Itoa(os.Getpid())
}

func serve(ctx context.Context, log *slog.Logger, addr string, grace time.Duration, draining *atomic.Bool, handler http.Handler) error {
	var lc net.ListenConfig
	listener, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
	failed := make(chan error, 1)
	go func() { failed <- server.Serve(listener) }()
	log.InfoContext(ctx, "serving", "addr", listener.Addr().String())

	select {
	case err := <-failed:
		return fmt.Errorf("serve: %w", err)
	case <-ctx.Done():
	}
	if draining != nil {
		draining.Store(true)
	}
	shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), grace)
	defer cancel()
	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("shut down: %w", err)
	}
	log.InfoContext(ctx, "stopped")
	return nil
}

// newAlerts returns the alerts module, which follows the alerts the events
// module's sources declare and audits every change.
func newAlerts(db *sqlx.DB, log *slog.Logger, auditLog *audit.Module, hear *events.Module) *alerts.Module {
	m := alerts.NewModule(db, log.With("module", "alerts"), orgID)
	m.UseAudit(auditLog)
	hear.UseAlerts(m)
	return m
}

// wireArtefacts connects the shared artefact store and publish judgement gate
// to the runs and events modules.
func wireArtefacts(proposed *proposals.Module, engine *runs.Engine, hear *events.Module, policies *judgement.Policies, actionTypes *judgement.ActionTypes) {
	proposed.UsePublishJudge(&artefacts.PolicyJudge{
		HardRules: []judgement.HardRule{policies},
		Ceiling:   actionClassCeiling(actionTypes),
	})
	engine.UseArtefacts(proposed.Artefacts())
	hear.UseArtefacts(proposed.Artefacts())
}

// actionClassCeiling parses an action class string ("connector:action[:target_kind[:environment]]")
// and looks up its autonomy ceiling in actionTypes.
func actionClassCeiling(actionTypes *judgement.ActionTypes) artefacts.ClassCeiling {
	if actionTypes == nil {
		return nil
	}
	return func(ctx context.Context, class string) (judgement.Level, bool, error) {
		parts := strings.Split(class, ":")
		if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
			return judgement.ProposeAndWait, true, nil
		}
		at := judgement.ActionType{Connector: parts[0], Action: parts[1]}
		if len(parts) > 2 {
			at.TargetKind = parts[2]
		}
		if len(parts) > 3 {
			at.Environment = parts[3]
		}
		level, _, err := actionTypes.Level(ctx, at, false)
		if err != nil {
			return 0, false, err
		}
		return level, true, nil
	}
}

func newProposals(db *sqlx.DB, log *slog.Logger, orgID string, hear *events.Module, engine *runs.Engine, policies *judgement.Policies, judge *judgement.Module, auditLog *audit.Module, talk *chat.Module, remember *memory.Module, actionTypes *judgement.ActionTypes, conns *connectors.Module, settings *governance.Module) *proposals.Module {
	proposed := proposals.NewModule(db, log.With("module", "proposals"), orgID, hear, engine, policies, judge)
	wireProposalsAndAudit(auditLog, engine, talk, proposed, remember, hear, policies, actionTypes)
	proposed.UseOwnerLookup(targetOwnerLookup{conns: conns, settings: settings})
	proposed.UseConfirmer(settings)
	proposed.UseFirstRun(firstRunModels{settings: settings}, firstRunInventory{conns: conns})
	return proposed
}

type targetOwnerLookup struct {
	conns    *connectors.Module
	settings *governance.Module
}

func (l targetOwnerLookup) LookupTargetOwner(ctx context.Context, kind, id string) (string, bool, error) {
	if l.conns == nil || l.settings == nil || id == "" {
		return "", false, nil
	}
	facts, err := l.conns.TargetFacts(ctx, connectors.Target{Kind: kind, ID: id})
	if err != nil {
		return "", false, err
	}
	if facts.OwnerIdentity == "" {
		return "", false, nil
	}
	account, ok, err := l.settings.AccountOf(ctx, facts.OwnerIdentity)
	if err != nil {
		return "", false, err
	}
	return account, ok && account != "", nil
}
