package connectors

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jmoiron/sqlx"

	"github.com/archie-platform/archie-core/internal/platform/seal"
	"github.com/archie-platform/archie-core/modules/audit"
	"github.com/archie-platform/archie-core/modules/connectors/internal/catalogue"
	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	internalSandbox "github.com/archie-platform/archie-core/modules/connectors/internal/sandbox"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
	"github.com/archie-platform/archie-core/modules/governance"
)

// validName is the shape of a connector name: it appears in logs and URLs.
var validName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

// Module runs the installations of the accepted connectors, secret engines,
// guards and MCP servers, keeps the credentials they are configured with, and
// serves their administration. Every running extension is one installation,
// keyed by its ID; a name resolves to an installation for the scope that asks.
type Module struct {
	store  registry
	sealer *seal.Sealer
	audit  audit.Recorder
	// references names what outside the module refers to a credential by id.
	references CredentialReferences
	log        *slog.Logger
	// sources and fetcher read the catalogue and its artifacts, and pkgMu
	// serialises changes to a package's versions.
	sources       sourceStore
	defaultSource store.Source
	fetcher       *catalogue.Fetcher
	// scripts compiles and runs package scripts; packages reads their source
	// and keeps their state.
	scripts  *script.Engine
	packages scriptedStore
	pkgMu    sync.Mutex
	// archieRelease is the archie release catalogue versions are checked
	// against; empty means the release this binary was built as.
	archieRelease string

	mu  sync.RWMutex
	idx index
	// builtin holds the secret engines compiled into core, by the name a
	// reference uses. engines holds the one each running secret engine
	// installation serves, by installation ID.
	builtin map[string]Engine
	engines map[string]Engine
	// running, guards and servers hold what each installation launched,
	// keyed by installation ID. stops ends each MCP server's supervisor.
	running map[string]*Connector
	guards  map[string]*Guard
	servers map[string]*Server
	stops   map[string]context.CancelFunc
	failed  map[string]string
	// failedAt is when an installation last failed to start, and launched is
	// what each launched installation is. Both are read only for health, so an
	// entry that outlives its failure does no harm.
	failedAt map[string]time.Time
	launched map[string]launchedInfo
	// sandboxHost runs sandboxed agents and scripts behind sandbox.Backend.
	sandboxHost *internalSandbox.Host
	// gatewayCreds marks sealed credential names reserved for the sandbox
	// gateway so no package or MCP server can resolve them.
	gatewayCreds map[string]bool
	// recheck, when set, re-checks saved configuration against a connector's
	// new declarations; an error refuses them.
	recheck Recheck
	// remote carries the judged actions of installations that run on a runner.
	remote Remote
	// platformTool and platformDecls hold core's self-inspection and proposal
	// tool registered by the composition root for runs to invoke through judgement.
	platformTool  Tool
	platformDecls []Declaration
}

// launchedInfo is what health says about an installation that was launched.
type launchedInfo struct {
	name, contract, scope string
}

// Recheck re-checks saved configuration against the capabilities a connector
// now declares. An error refuses the new declarations.
type Recheck func(ctx context.Context, connector string, caps Capabilities) error

// Use sets the hook called when a connector's declarations change.
func (m *Module) Use(recheck Recheck) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recheck = recheck
}

// CredentialReferences reports what outside this module stores a credential's
// id. Deleting a credential is refused while it names any referrer.
type CredentialReferences interface {
	CredentialReferrers(ctx context.Context, id uuid.UUID) ([]string, error)
}

// UseCredentialReferences configures the check run before a credential is deleted.
func (m *Module) UseCredentialReferences(r CredentialReferences) { m.references = r }

// UseAudit configures the audit recorder notified on extension and catalogue changes.
func (m *Module) UseAudit(r audit.Recorder) { m.audit = r }

func (m *Module) emitAudit(ctx context.Context, action, resourceKind, resourceID string, detail any) {
	audit.Emit(ctx, m.audit, m.log, audit.Event{
		Category:     "extensions",
		Action:       action,
		ActorID:      governance.CallerID(ctx),
		ResourceKind: resourceKind,
		ResourceID:   resourceID,
		Outcome:      "success",
		Detail:       detail,
	})
}

// CatalogueAuth configures private OCI registry authentication for fetching
// the extension catalogue and artifacts.
type CatalogueAuth = catalogue.RegistryAuth

// UseCatalogueAuth configures private OCI registry authentication for the
// catalogue fetcher.
func (m *Module) UseCatalogueAuth(cfg CatalogueAuth) error {
	credFn, err := cfg.CredentialFunc()
	if err != nil {
		return err
	}
	m.pkgMu.Lock()
	m.fetcher.Auth = credFn
	m.pkgMu.Unlock()
	return nil
}

// UseDefaultCatalogue overrides the fallback extension catalogue source used
// when the control plane has not set a custom location.
func (m *Module) UseDefaultCatalogue(location, publicKey string) error {
	if err := catalogue.CheckSource(location); err != nil {
		return err
	}
	if _, err := catalogue.ParseKey(publicKey); err != nil {
		return err
	}
	m.mu.Lock()
	m.defaultSource = store.Source{Location: location, PublicKey: publicKey}
	m.mu.Unlock()
	return nil
}

// installationStore is where installations, their overrides and the
// capabilities of the package they configure are kept.
type installationStore interface {
	List(ctx context.Context) ([]store.Installed, error)
	Overrides(ctx context.Context) ([]store.Override, error)
	SaveInstallation(ctx context.Context, in store.Installed, capabilities jsontext.Value) (store.Installed, error)
	SetCapabilities(ctx context.Context, versionID uuid.UUID, capabilities jsontext.Value) error
	SetOverride(ctx context.Context, o store.Override, off bool, by string) error
	DeleteInstallation(ctx context.Context, id uuid.UUID) (bool, error)
}

// scriptedStore is what a scripted installation reads from the database.
type scriptedStore interface {
	Script(ctx context.Context, versionID uuid.UUID) ([]byte, error)
	StateFor(installationID uuid.UUID, orgID string) *store.PackageState
}

// packageStore is where the packages the instance accepted are kept.
type packageStore interface {
	Packages(ctx context.Context) ([]store.Package, error)
	SaveInstalled(ctx context.Context, in store.Installed, by string, capabilities jsontext.Value) (store.Installed, error)
	DeletePackage(ctx context.Context, name string) (bool, error)
}

// versionStore is where the versions of those packages are kept.
type versionStore interface {
	Versions(ctx context.Context) ([]store.Version, error)
	RegisterPackage(ctx context.Context, p store.Package, v store.Version, by string) (store.Package, store.Version, error)
	RegisterVersion(ctx context.Context, p store.Package, v store.Version, by string, generation int64, issuedAt time.Time) (store.Package, store.Version, error)
	AcceptVersion(ctx context.Context, versionID uuid.UUID, accepted []byte, by string) error
	SetDefaultVersion(ctx context.Context, packageID, versionID uuid.UUID) error
	SetUpdatePolicy(ctx context.Context, packageID uuid.UUID, policy string) error
	DeleteVersion(ctx context.Context, versionID uuid.UUID) error
}

// credentialStore is where sealed credentials are kept.
type credentialStore interface {
	Credentials(ctx context.Context) ([]store.Credential, error)
	PutCredential(ctx context.Context, c store.Credential) (uuid.UUID, error)
	DeleteCredential(ctx context.Context, o store.Owner, name string) (bool, error)
}

// registry is the module's persistence, so removal can be tested with a fake.
type registry interface {
	installationStore
	packageStore
	versionStore
	credentialStore
}

// Sealing is the age identity credentials are sealed with, and the backup
// recipients that can also open them.
type Sealing struct {
	Identity string
	Backups  []string
}

// NewModule returns the connectors module.
//
// Artifacts fetched from the catalogue are kept under artifactDir.
func NewModule(db *sqlx.DB, log *slog.Logger, sealing Sealing, artifactDir string) (*Module, error) {
	sealer, err := seal.New(sealing.Identity, sealing.Backups)
	if err != nil {
		return nil, err
	}
	st := store.New(db)
	return &Module{
		store: st, sealer: sealer, log: log,
		sources: st, fetcher: catalogue.NewFetcher(artifactDir), scripts: script.New(script.DefaultLimits), packages: st,
		running: map[string]*Connector{}, guards: map[string]*Guard{}, failed: map[string]string{},
		servers: map[string]*Server{}, stops: map[string]context.CancelFunc{},
		gatewayCreds: map[string]bool{ReservedGatewayCredential: true},
	}, nil
}

// refresh reads every installation and override, rebuilds the index that
// resolves names, and returns the installations.
func (m *Module) refresh(ctx context.Context) ([]store.Installed, error) {
	installed, err := m.store.List(ctx)
	if err != nil {
		return nil, err
	}
	overrides, err := m.store.Overrides(ctx)
	if err != nil {
		return nil, err
	}
	ix := newIndex(installed, overrides)
	m.mu.Lock()
	m.idx = ix
	m.mu.Unlock()
	return installed, nil
}

// Start launches every enabled secret engine, then every enabled connector,
// since a connector's credentials may be resolved through an engine. One that
// fails to start is reported by Ready and logged; the others still run.
//
// Its only error is the read of the installations, which happens before
// anything launches, so a caller may call Start again after a failure without
// launching anything twice.
func (m *Module) Start(ctx context.Context) error {
	installed, err := m.refresh(ctx)
	if err != nil {
		return err
	}
	for _, a := range ordered(installed) {
		// A failure is recorded for Ready and logged; the rest still start.
		_ = m.launch(ctx, a)
	}
	return nil
}

// ordered starts secret engines first, then connectors, then MCP servers: a
// credential may be resolved through an engine.
func ordered(installed []store.Installed) []store.Installed {
	out := slices.Clone(installed)
	slices.SortStableFunc(out, func(a, b store.Installed) int {
		return cmp.Compare(rank(a), rank(b))
	})
	return out
}

func rank(a store.Installed) int {
	switch a.Contract {
	case store.ContractSecretEngine:
		return 0
	case store.ContractMCP:
		return 2
	}
	return 1
}

// resolve finds the running installation ref names for the scope ctx acts for.
func (m *Module) resolve(ctx context.Context, ref string) (member, bool) {
	s := ScopeFromContext(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.idx.resolve(s, ref)
}

// visible lists the installations each name resolves to for the scope ctx acts
// for.
func (m *Module) visible(ctx context.Context) []member {
	s := ScopeFromContext(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.idx.visible(s)
}

// Get returns the running connector ref names for the caller: an installation
// ID, or a name that resolves to the person's installation, then the
// organisation's, then the instance's. An MCP server is reached through Tool,
// since it answers lookups and actions rather than events.
func (m *Module) Get(ctx context.Context, ref string) (*Connector, bool) {
	mem, ok := m.resolve(ctx, ref)
	if !ok {
		return nil, false
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	c, ok := m.running[mem.id]
	return c, ok
}

// Tool returns the connector or MCP server ref names for the caller.
func (m *Module) Tool(ctx context.Context, ref string) (Tool, bool) {
	if ref == SandboxToolName {
		return m.sandboxAsTool()
	}
	if ref == PlatformToolName || ref == PlatformInstallationID.String() {
		return m.platformAsTool()
	}
	mem, ok := m.resolve(ctx, ref)
	if !ok {
		return nil, false
	}
	return m.Installed(mem.id)
}

// Installed returns the connector or MCP server running as installation id,
// whoever asks. A decision records the installation it resolved, and executing
// that decision runs there, whatever scope the approver acts for.
func (m *Module) Installed(id string) (Tool, bool) {
	if id == SandboxInstallationID.String() {
		return m.sandboxAsTool()
	}
	if id == PlatformInstallationID.String() {
		return m.platformAsTool()
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	if c, ok := m.running[id]; ok {
		return c, true
	}
	s, ok := m.servers[id]
	return s, ok
}

// UsePlatformTool registers core's judged platform tool and its run-visible
// declarations. Unlike installed extensions, its declarations are exposed to
// runs via PlatformDeclarations rather than chat's Declarations.
func (m *Module) UsePlatformTool(tool Tool, decls []Declaration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.platformTool = tool
	m.platformDecls = slices.Clone(decls)
}

// PlatformDeclarations returns the judged platform actions exposed to runs.
func (m *Module) PlatformDeclarations() []Declaration {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return slices.Clone(m.platformDecls)
}

func (m *Module) platformAsTool() (Tool, bool) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.platformTool == nil {
		return nil, false
	}
	return m.platformTool, true
}

// TargetFacts asks every connector the caller can use that serves target facts
// what it knows about t, now, and keeps nothing. Connectors are asked in name
// order and the first to supply a fact wins it.
func (m *Module) TargetFacts(ctx context.Context, t Target) (TargetFacts, error) {
	var asked []*Connector
	for _, c := range m.connectorsFor(ctx) {
		if c.facts {
			asked = append(asked, c)
		}
	}
	var out TargetFacts
	for _, c := range asked {
		got, err := c.TargetFacts(ctx, t)
		if err != nil {
			return TargetFacts{}, err
		}
		out.OwnerIdentity = cmp.Or(out.OwnerIdentity, got.OwnerIdentity)
		out.DataClass = cmp.Or(out.DataClass, got.DataClass)
		out.Count = cmp.Or(out.Count, got.Count)
	}
	return out, nil
}

// connectorsFor lists the running connectors the caller can use, in name order.
func (m *Module) connectorsFor(ctx context.Context) []*Connector {
	visible := m.visible(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []*Connector
	for _, mem := range visible {
		if c, ok := m.running[mem.id]; ok {
			out = append(out, c)
		}
	}
	return out
}

// Guards returns the enabled guards that apply to the caller. A same-named
// installation can't replace an inherited guard. An unavailable guard still
// participates so an action can't proceed without review.
func (m *Module) Guards(ctx context.Context) []*Guard {
	scope := ScopeFromContext(ctx)
	owners := scope.owners()
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make([]*Guard, 0, len(m.guards))
	for _, id := range slices.Sorted(maps.Keys(m.idx.members)) {
		mem := m.idx.members[id]
		if mem.contract != store.ContractGuard || !mem.enabled || !slices.Contains(owners, mem.owner) {
			continue
		}
		g := m.guards[id]
		if g == nil {
			uid, _ := uuid.Parse(id)
			g = &Guard{id: uid, name: mem.name, digest: mem.digest}
		}
		if !g.Advisory() || !m.idx.hidden(scope, mem) {
			out = append(out, g)
		}
	}
	slices.SortStableFunc(out, func(a, b *Guard) int { return cmp.Compare(a.Name(), b.Name()) })
	return out
}

func (m *Module) advisoryGuard(id string) bool {
	m.mu.RLock()
	defer m.mu.RUnlock()
	g := m.guards[id]
	return g != nil && g.Advisory()
}

// Delivering lists the running connectors the caller can use that send the
// named delivery, in name order: the channels a message goes out on.
func (m *Module) Delivering(ctx context.Context, delivery string) []*Connector {
	var out []*Connector
	for _, c := range m.connectorsFor(ctx) {
		if c.Delivers(delivery) {
			out = append(out, c)
		}
	}
	return out
}

// LinkableChannels lists the running connectors the caller can use that can
// link a person's channel identity to their account, in name order.
func (m *Module) LinkableChannels(ctx context.Context) ([]string, error) {
	var out []string
	for _, c := range m.connectorsFor(ctx) {
		if c.LinksAccounts() {
			out = append(out, c.Name())
		}
	}
	return out, nil
}

// LinkURL asks the running connector for the URL that delivers a link code.
func (m *Module) LinkURL(ctx context.Context, connector, code string) (string, error) {
	c, ok := m.Get(ctx, connector)
	if !ok {
		return "", fmt.Errorf("connector %q isn't running", connector)
	}
	return c.LinkURL(ctx, code)
}

// Declarations lists every lookup and action of the connectors the caller can
// use and every tool of the MCP servers it can use, ordered by name and then by
// tool name.
func (m *Module) Declarations(ctx context.Context) []Declaration {
	visible := m.visible(ctx)
	m.mu.RLock()
	defer m.mu.RUnlock()
	var out []Declaration
	for _, mem := range visible {
		if c, ok := m.running[mem.id]; ok {
			out = append(out, c.Declarations()...)
		}
		if s, ok := m.servers[mem.id]; ok {
			out = append(out, s.Declarations()...)
		}
	}
	return out
}

// label names an installation in a problem report.
func (m *Module) label(id string) string {
	info, ok := m.launched[id]
	switch {
	case !ok:
		return id
	case info.scope == store.ScopeInstance:
		return info.name
	}
	return info.name + " (" + info.scope + ")"
}

// Ready reports an extension that failed to start, an MCP server that doesn't
// answer, or an unreachable sandbox gateway.
func (m *Module) Ready(ctx context.Context) error {
	m.mu.RLock()
	var problems []string
	for id, reason := range m.failed {
		problems = append(problems, m.label(id)+": "+reason)
	}
	servers := maps.Clone(m.servers)
	labels := make(map[string]string, len(servers))
	for id := range servers {
		labels[id] = m.label(id)
	}
	m.mu.RUnlock()
	for _, id := range slices.Sorted(maps.Keys(servers)) {
		if err := servers[id].Ready(); err != nil {
			problems = append(problems, labels[id]+": "+err.Error())
		}
	}
	if err := m.SandboxReady(ctx); err != nil {
		problems = append(problems, "sandbox: "+err.Error())
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return errors.New(strings.Join(problems, "; "))
}

// Close stops every connector, MCP server and sandbox host.
func (m *Module) Close() {
	m.mu.Lock()
	stops, servers := m.stops, m.servers
	m.stops, m.servers = map[string]context.CancelFunc{}, map[string]*Server{}
	m.mu.Unlock()
	for _, stop := range stops {
		stop()
	}
	for _, s := range servers {
		s.Close()
	}
}

// persistFunc stores a launched installation and the declarations its package
// made.
type persistFunc func(ctx context.Context, in store.Installed, capabilities jsontext.Value) (store.Installed, error)

// persistError marks a failure to store an acceptance, as distinct from a
// refusal.
type persistError struct{ err error }

func (e persistError) Error() string { return e.err.Error() }
func (e persistError) Unwrap() error { return e.err }

// commit starts next and stores it only once it has started and its
// declarations and settings are accepted. The installation and the connector's
// declarations are written in one transaction, after every check, so a
// refusal changes nothing that is stored. The extension that previously ran
// as the installation is restarted from its stored row.
func (m *Module) commit(ctx context.Context, next store.Installed, hadPrevious bool, previous store.Installed, persist persistFunc) error {
	saved := false
	save := func(ctx context.Context, caps jsontext.Value) error {
		if _, err := persist(ctx, next, caps); err != nil {
			return persistError{err}
		}
		saved = true
		return nil
	}
	err := m.launchWith(ctx, next, save)
	// A connector validates its settings against its declared schema before
	// saving. Other contracts are checked after they start.
	if err == nil && !saved && next.Enabled && next.Contract != store.ContractConnector {
		err = m.checkInstalled(next)
	}
	if err == nil && !saved {
		err = save(ctx, nil)
	}
	if err == nil {
		if _, rerr := m.refresh(ctx); rerr != nil {
			return persistError{rerr}
		}
		return nil
	}
	m.release(next.ID.String())
	m.mu.Lock()
	delete(m.failed, next.ID.String())
	m.mu.Unlock()
	if hadPrevious {
		return errors.Join(err, m.launch(ctx, previous))
	}
	return err
}

// launch starts or restarts one installation and records the outcome. An
// installation runs as one extension: whatever ran as it before is stopped
// first.
func (m *Module) launch(ctx context.Context, a store.Installed) error {
	return m.launchWith(ctx, a, nil)
}

// launchWith launches an installation that is not stored yet. When save is
// set, a connector calls it with its declarations once they and its settings
// are accepted, and is registered only if it succeeds; the other contracts
// leave saving to the caller. Without save, the row is already stored and only
// the declarations are recorded.
func (m *Module) launchWith(ctx context.Context, a store.Installed, save func(context.Context, jsontext.Value) error) error {
	id := a.ID.String()
	m.releaseAs(a)
	if !a.Enabled {
		m.markStopped(id)
		return nil
	}
	if a.Contract == store.ContractMCP {
		return m.startServer(ctx, a)
	}
	if len(a.Manifest) == 0 {
		return m.fail(ctx, id, a.Name, errNotAPackage)
	}
	spec, err := m.processSpec(ctx, a)
	if err != nil {
		return m.fail(ctx, id, a.Name, err)
	}
	inst := Installation{ID: a.ID, Scope: a.Scope}
	if a.Contract == store.ContractGuard {
		return m.launchScriptedGuard(ctx, a, spec)
	}
	c, err := m.startScripted(ctx, a, spec)
	if err != nil {
		return m.fail(ctx, id, a.Name, err)
	}
	c.installation = inst
	m.routeToRunner(c, a)
	if err := m.checkDeclarations(ctx, a.Name, c.Capabilities()); err != nil {
		c.close()
		return m.fail(ctx, id, a.Name, err)
	}
	if save != nil {
		if err := checkSettingValues(c.SettingsSchema(), a.Settings); err != nil {
			c.close()
			return m.fail(ctx, id, a.Name, err)
		}
	}
	if err := m.storeCapabilities(ctx, a, c, save); err != nil {
		c.close()
		return m.fail(ctx, id, a.Name, err)
	}
	m.mu.Lock()
	m.running[id] = c
	delete(m.failed, id)
	m.mu.Unlock()
	m.log.InfoContext(ctx, "connector started", "connector", a.Name, "installation", id, "scope", a.Scope)
	return nil
}

// errNotAPackage refuses a connector, guard or secret engine installed as a
// binary. Only packages run, in this process.
var errNotAPackage = errors.New("only a package runs as a connector, guard or secret engine: a binary is not hosted")

// processSpec is what a connector, guard or secret engine runs with: its
// settings with secret references resolved, and the secrets its credential
// slots name.
func (m *Module) processSpec(ctx context.Context, a store.Installed) (Spec, error) {
	var manifest *pkghost.Manifest
	if len(a.Manifest) > 0 {
		var err error
		manifest, err = pkghost.ParseManifest(a.Manifest)
		if err != nil {
			return Spec{}, err
		}
	}
	var settings map[string]string
	if len(a.Settings) > 0 {
		if err := json.Unmarshal(a.Settings, &settings); err != nil {
			return Spec{}, fmt.Errorf("settings: %w", err)
		}
	}
	if manifest != nil {
		schema := make([]Setting, 0, len(manifest.Settings))
		for _, setting := range manifest.Settings {
			schema = append(schema, runtimeSetting(setting, true))
		}
		if err := validateSettingsSchema(schema); err != nil {
			return Spec{}, fmt.Errorf("manifest settings: %w", err)
		}
		checked, err := checkSettings(schema, settings)
		if err != nil {
			return Spec{}, err
		}
		settings = checked
	}
	settings, secretSettings, err := m.splitSecretSettings(ctx, a, settings)
	if err != nil {
		return Spec{}, err
	}
	secrets, err := m.secrets(ctx, a)
	if err != nil {
		return Spec{}, err
	}
	maps.Copy(secrets, secretSettings)
	return Spec{Settings: settings, Secrets: secrets}, nil
}

// launchScriptedGuard runs a guard package in-process and records it as running.
func (m *Module) launchScriptedGuard(ctx context.Context, a store.Installed, spec Spec) error {
	id := a.ID.String()
	source, err := m.packages.Script(ctx, a.VersionID)
	if err != nil {
		return m.fail(ctx, id, a.Name, err)
	}
	g, err := m.startScriptedGuard(ctx, a, spec, source, m.packages.StateFor(a.ID, a.OrgID))
	if err != nil {
		return m.fail(ctx, id, a.Name, err)
	}
	m.mu.Lock()
	m.guards[id] = g
	delete(m.failed, id)
	m.mu.Unlock()
	m.log.InfoContext(ctx, "guard started", "guard", a.Name, "installation", id, "scope", a.Scope)
	return nil
}

// checkDeclarations refuses declarations core can't work with before they are
// stored: a reserved delivery whose schema rejects what core sends, or saved
// configuration that the new declarations break. The connector's previous
// declarations stay in force.
func (m *Module) checkDeclarations(ctx context.Context, name string, caps Capabilities) error {
	if err := checkCoreDeliveries(caps); err != nil {
		return err
	}
	m.mu.RLock()
	recheck := m.recheck
	m.mu.RUnlock()
	if recheck != nil {
		if err := recheck(ctx, name, caps); err != nil {
			return fmt.Errorf("saved configuration doesn't match the new declarations: %w", err)
		}
	}
	return nil
}

// storeCapabilities records what a connector declared, so workflows and
// triggers can be checked against it while the connector is stopped.
func (m *Module) storeCapabilities(ctx context.Context, a store.Installed, c *Connector, save func(context.Context, jsontext.Value) error) error {
	raw, err := json.Marshal(c.Capabilities())
	if err != nil {
		return fmt.Errorf("encode capabilities: %w", err)
	}
	if save != nil {
		return save(ctx, raw)
	}
	return m.store.SetCapabilities(ctx, a.VersionID, raw)
}

// refSuffix marks a setting that names a secret rather than holding one. The
// host resolves it through the named engine, so the extension never reads the
// reference.
const refSuffix = "_ref"

// splitSecretSettings separates an installation's secret settings from the
// rest, resolves each reference, and returns the plain settings and the
// secrets the extension is configured with. A secret engine's own settings
// must hold their values: an engine never waits on another engine.
func (m *Module) splitSecretSettings(ctx context.Context, a store.Installed, settings map[string]string) (map[string]string, map[string]string, error) {
	plain := make(map[string]string, len(settings))
	secrets := map[string]string{}
	for key, value := range settings {
		name, isRef := strings.CutSuffix(key, refSuffix)
		if !isRef {
			plain[key] = value
			continue
		}
		if a.Contract == store.ContractSecretEngine {
			return nil, nil, fmt.Errorf("setting %q: a secret engine's own settings must hold their values", key)
		}
		engineName, ref, ok := strings.Cut(value, ":")
		if !ok || engineName == "" || ref == "" {
			return nil, nil, fmt.Errorf("setting %q wants engine:key", key)
		}
		engine, running := m.engineFor(scopeOf(a.Owner()), engineName)
		if !running {
			return nil, nil, fmt.Errorf("setting %q: no secret engine named %q: this instance serves %s",
				key, engineName, m.engineSchemes(scopeOf(a.Owner())))
		}
		secret, err := engine.Resolve(ctx, ref)
		if err != nil {
			return nil, nil, fmt.Errorf("setting %q: %w", key, err)
		}
		secrets[name] = secret
	}
	return plain, secrets, nil
}

// release stops whatever ran as installation id.
func (m *Module) release(id string) {
	m.mu.Lock()
	s, stop := m.servers[id], m.stops[id]
	if c, ok := m.running[id]; ok {
		defer c.close()
	}
	delete(m.running, id)
	delete(m.guards, id)
	delete(m.servers, id)
	delete(m.stops, id)
	delete(m.engines, id)
	m.mu.Unlock()
	if stop != nil {
		stop()
	}
	if s != nil {
		s.Close()
	}
}

// releaseAs stops whatever ran as a's installation and records what it is
// about to be.
func (m *Module) releaseAs(a store.Installed) {
	id := a.ID.String()
	m.release(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.launched == nil {
		m.launched = map[string]launchedInfo{}
	}
	m.launched[id] = launchedInfo{name: a.Name, contract: a.Contract, scope: a.Scope}
}

// forget drops what the module knows of a removed installation.
func (m *Module) forget(id string) {
	m.release(id)
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failed, id)
	delete(m.failedAt, id)
	delete(m.launched, id)
}

// markStopped forgets an installation's failure now that it is not meant to run.
func (m *Module) markStopped(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.failed, id)
}

func (m *Module) fail(ctx context.Context, id, name string, err error) error {
	m.mu.Lock()
	delete(m.running, id)
	delete(m.guards, id)
	m.failed[id] = err.Error()
	if m.failedAt == nil {
		m.failedAt = map[string]time.Time{}
	}
	m.failedAt[id] = time.Now()
	m.mu.Unlock()
	m.log.ErrorContext(ctx, "extension failed to start", "extension", name, "installation", id, "error", err)
	return err
}
