package connectors

import (
	"context"
	"encoding/json/jsontext"
	"log/slog"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/internal/store"
)

const scriptedManifest = `{
  "name": "demo", "version": "1.0.0",
  "grants": {"secrets": ["token"]},
  "events": [{"name": "ping", "schema": {"type": "object"}}],
  "operations": [
    {"name": "echo", "class": "lookup", "input": {"type": "object"}, "effect": {"read_only": true}},
    {"name": "restart", "class": "action", "idempotent": true, "input": {"type": "object"},
     "effect": {"reversibility": "recoverable", "summary": "restarts"}}
  ],
  "capabilities": {"intake": true},
  "webhook": {"scheme": "bearer", "header": "Authorization", "prefix": "Bearer ", "secret": "token"}
}`

const scriptedSource = `
function intake(req) { return [{type: "ping", source_event_id: "1", fields: {}}]; }
function resolve(req) { return {target: {kind: "service", id: "web"}, effect: {}}; }
function run(req) { return {output: req.operation + ":" + JSON.stringify(req.input)}; }
`

// TestScriptedInstallationServesAsAConnector guards the seam between a package
// and the rest of core: a scripted installation opens as a Connector, so
// events, lookups and judged actions reach it through the Connector.
func TestScriptedInstallationServesAsAConnector(t *testing.T) {
	m := &Module{scripts: script.New(script.DefaultLimits), log: slog.Default()}
	man, err := pkghost.ParseManifest([]byte(scriptedManifest))
	if err != nil {
		t.Fatal(err)
	}
	spec := Spec{Secrets: map[string]string{"token": "tok"}}
	client, err := m.newScriptedClient(t.Context(), store.Installed{ID: uuid.New(), PackageName: "demo"}, man, []byte(scriptedSource), spec, nil)
	if err != nil {
		t.Fatal(err)
	}
	c, err := open("demo", client)
	if err != nil {
		t.Fatal(err)
	}

	if got := len(c.Declarations()); got != 2 {
		t.Fatalf("declared %d operations, want the lookup and the action", got)
	}
	events, err := c.Parse(t.Context(), []byte(`{}`), nil)
	if err != nil || len(events) != 1 || events[0].Type != "ping" {
		t.Fatalf("events = %+v, err = %v", events, err)
	}
	out, found, err := c.Lookup(t.Context(), "echo", jsontext.Value(`{"a":1}`))
	if err != nil || !found || !strings.HasPrefix(out, "echo:") {
		t.Fatalf("lookup = %q %v %v", out, found, err)
	}
	res, err := c.Resolve(t.Context(), "restart", jsontext.Value(`{}`))
	if err != nil || res.Target.ID != "web" || res.Effect.Reversibility != Recoverable {
		t.Fatalf("resolution = %+v, err = %v", res, err)
	}
	got, err := c.Invoke(t.Context(), Invocation{Action: "restart", Input: jsontext.Value(`{"host":"web"}`), IdempotencyKey: "k"})
	if err != nil || !strings.HasPrefix(got, "restart:") {
		t.Fatalf("invoke = %q, err = %v", got, err)
	}
}

// TestAcceptPackageRejectsDottedNestedSettingKey guards the package-acceptance
// boundary: nested setting keys must match the runtime settings schema.
func TestAcceptPackageRejectsDottedNestedSettingKey(t *testing.T) {
	settings := `"settings":[{"key":"hosts","label":"Hosts","type":"list","items":{"type":"object","fields":[{"key":"network.host","label":"Network host"}]}}],`
	manifest := strings.Replace(scriptedManifest, `"grants":`, settings+`"grants":`, 1)
	m := &Module{scripts: script.New(script.DefaultLimits), store: &fakeRegistry{}}
	_, _, err := m.AcceptPackage(t.Context(), []byte(manifest), []byte(scriptedSource), "tester")
	if err == nil || !strings.Contains(err.Error(), "network.host") {
		t.Fatalf("AcceptPackage() error = %v, want refusal naming dotted setting key", err)
	}
}

// TestAcceptPackageRejectsOrdinarySecretReferenceSuffix guards the trust
// boundary: only secret settings may use keys the host interprets as refs.
func TestAcceptPackageRejectsOrdinarySecretReferenceSuffix(t *testing.T) {
	settings := `"settings":[{"key":"token_ref","label":"Token reference"}],`
	manifest := strings.Replace(scriptedManifest, `"grants":`, settings+`"grants":`, 1)
	m := &Module{scripts: script.New(script.DefaultLimits), store: &fakeRegistry{}}
	_, _, err := m.AcceptPackage(t.Context(), []byte(manifest), []byte(scriptedSource), "tester")
	if err == nil || !strings.Contains(err.Error(), `setting key "token_ref"`) {
		t.Fatalf("AcceptPackage() error = %v, want refusal of ordinary _ref setting", err)
	}
}

// TestLaunchRejectsUndeclaredSecretReferenceBeforeResolvingSettings guards
// persisted settings against being resolved as secrets before schema validation.
func TestLaunchRejectsUndeclaredSecretReferenceBeforeResolvingSettings(t *testing.T) {
	if _, err := pkghost.ParseManifest([]byte(scriptedManifest)); err != nil {
		t.Fatalf("fixture manifest is not valid: %v", err)
	}
	engine := &countingSecretEngine{}
	m := &Module{
		scripts: script.New(script.DefaultLimits), packages: scriptedVersion(scriptedSource),
		store: &fakeRegistry{}, log: slog.New(slog.DiscardHandler),
		builtin: map[string]Engine{"vault": engine}, failed: map[string]string{}, running: map[string]*Connector{},
	}
	a := store.Installed{
		ID: uuid.New(), Name: "demo", PackageName: "demo", Contract: store.ContractConnector,
		Enabled: true, Manifest: []byte(scriptedManifest), Settings: []byte(`{"token_ref":"vault:private-key"}`),
	}
	if err := m.launch(t.Context(), a); err == nil || !strings.Contains(err.Error(), "not declared by the extension") {
		t.Fatalf("launch() error = %v, want undeclared stored setting refusal", err)
	}
	if engine.resolves != 0 {
		t.Fatalf("secret engine Resolve called %d times, want no calls for undeclared setting", engine.resolves)
	}
}

// TestLaunchRejectsInvalidStoredManifestBeforeResolvingSettings guards the
// launch boundary: an invalid manifest must not turn an ordinary value into
// a secret-engine request.
func TestLaunchRejectsInvalidStoredManifestBeforeResolvingSettings(t *testing.T) {
	settings := `"settings":[{"key":"token_ref","label":"Token reference"}],`
	manifest := strings.Replace(scriptedManifest, `"grants":`, settings+`"grants":`, 1)
	engine := &countingSecretEngine{}
	m := &Module{
		scripts: script.New(script.DefaultLimits), packages: scriptedVersion(scriptedSource),
		store: &fakeRegistry{}, log: slog.New(slog.DiscardHandler),
		builtin: map[string]Engine{"vault": engine}, failed: map[string]string{},
	}
	a := store.Installed{
		ID: uuid.New(), Name: "demo", PackageName: "demo", Contract: store.ContractConnector,
		Enabled: true, Manifest: []byte(manifest), Settings: []byte(`{"token_ref":"vault:private-key"}`),
	}
	if err := m.launch(t.Context(), a); err == nil {
		t.Fatal("launch() accepted invalid stored manifest")
	}
	if engine.resolves != 0 {
		t.Fatalf("secret engine Resolve called %d times, want no calls for invalid manifest", engine.resolves)
	}
}

// TestLaunchRejectsManifestlessInstallationBeforeResolvingSettings guards
// the package-host boundary: an enabled binary installation cannot resolve
// stored secret references because only manifest-backed packages are hosted.
func TestLaunchRejectsManifestlessInstallationBeforeResolvingSettings(t *testing.T) {
	engine := &countingSecretEngine{}
	m := &Module{
		scripts: script.New(script.DefaultLimits), packages: scriptedVersion(scriptedSource),
		store: &fakeRegistry{}, log: slog.New(slog.DiscardHandler),
		builtin: map[string]Engine{"vault": engine}, failed: map[string]string{},
	}
	a := store.Installed{
		ID: uuid.New(), Name: "demo", PackageName: "demo", Contract: store.ContractConnector,
		Enabled: true, Settings: []byte(`{"token_ref":"vault:private-key"}`),
	}
	if err := m.launch(t.Context(), a); err == nil || !strings.Contains(err.Error(), "only a package runs") {
		t.Fatalf("launch() error = %v, want manifest-less installation refusal", err)
	}
	if engine.resolves != 0 {
		t.Fatalf("secret engine Resolve called %d times, want no calls for manifest-less installation", engine.resolves)
	}
}

type countingSecretEngine struct{ resolves int }

func (*countingSecretEngine) Name() string { return "vault" }

func (e *countingSecretEngine) Resolve(context.Context, string) (string, error) {
	e.resolves++
	return "resolved", nil
}

// TestScriptedTopLevelSecretUsesReferenceKeyInSchema guards the package/API
// boundary: a manifest secret named token is editable as token_ref.
func TestScriptedTopLevelSecretUsesReferenceKeyInSchema(t *testing.T) {
	manifest := strings.Replace(scriptedManifest, `"grants":`, `"settings": [{"key":"token","label":"Token","secret":true}], "grants":`, 1)
	man, err := pkghost.ParseManifest([]byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	client, err := (&Module{scripts: script.New(script.DefaultLimits), log: slog.Default()}).newScriptedClient(
		t.Context(), store.Installed{ID: uuid.New(), PackageName: "demo"}, man, []byte(scriptedSource), Spec{Secrets: map[string]string{"token": "value"}}, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()
	schema := client.describe().settings
	if len(schema) != 1 || schema[0].Key != "token_ref" || !schema[0].Secret {
		t.Fatalf("settings schema = %+v, want secret reference token_ref", schema)
	}
}

// TestScriptedTypedSettingsExposeRecursiveRuntimeSchema guards both connector
// and guard declarations against losing nested setting descriptors.
func TestScriptedTypedSettingsExposeRecursiveRuntimeSchema(t *testing.T) {
	settings := `"settings":[{"key":"hosts","label":"Hosts","type":"list","items":{"type":"object","fields":[{"key":"address","label":"Address","type":"string","required":true},{"key":"roots","label":"Roots","type":"list","items":{"type":"string"}}]}}],`
	manifest := strings.Replace(scriptedManifest, `"grants":`, settings+`"grants":`, 1)
	man, err := pkghost.ParseManifest([]byte(manifest))
	if err != nil {
		t.Fatal(err)
	}
	client, err := (&Module{scripts: script.New(script.DefaultLimits), log: slog.Default()}).newScriptedClient(
		t.Context(), store.Installed{ID: uuid.New(), PackageName: "demo"}, man, []byte(scriptedSource), Spec{}, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer client.close()
	schema := client.describe().settings
	if err := validateSettingsSchema(schema); err != nil {
		t.Fatalf("runtime schema: %v", err)
	}
	stored := []byte(`{"hosts":"[{\"address\":\"build-1\",\"roots\":[\"/srv\"]}]"}`)
	if err := checkSettingValues(schema, stored); err != nil {
		t.Fatalf("checkSettingValues() error = %v", err)
	}
}

// TestInstallationRunsTheScriptedVersion guards the launch path: a new
// installation takes its version's manifest, or it would launch as a binary
// with no path, which is how the first pod check found the scripted path
// unreachable.
func TestInstallationRunsTheScriptedVersion(t *testing.T) {
	v := store.Version{ID: uuid.New(), Version: "1.0.0", Manifest: []byte(scriptedManifest)}
	if got := withVersion(store.Installed{}, v, false); string(got.Manifest) != scriptedManifest {
		t.Fatalf("installation manifest = %q, want the version's", got.Manifest)
	}
}

const guardManifest = `{
  "name": "demo-guard", "version": "1.0.0",
  "capabilities": {"judge": true, "advisory": true}
}`

const guardSource = `
function judge(a) {
  return {ceiling: a.effect.reversibility === "irreversible" ? 3 : 1,
          findings: [{text: "action " + a.operation + " on " + a.target.id, strength: "moderate"}]};
}
`

// TestScriptedGuardAnswersThroughTheGuardInterface guards the SDK guard path:
// judgement calls a guard package through Guard, and the package's advisory
// flag reaches the verdict.
func TestScriptedGuardAnswersThroughTheGuardInterface(t *testing.T) {
	m := &Module{scripts: script.New(script.DefaultLimits), log: slog.Default(), guards: map[string]*Guard{}}
	a := store.Installed{ID: uuid.New(), PackageName: "demo-guard", Manifest: []byte(guardManifest), SHA256: "digest"}
	g, err := m.startScriptedGuard(t.Context(), a, Spec{}, []byte(guardSource), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !g.Advisory() || g.Name() != "demo-guard" {
		t.Fatalf("guard = %s advisory=%v", g.Name(), g.Advisory())
	}
	ans, err := g.Judge(t.Context(), GuardRequest{
		Name: "restart", Input: []byte(`{}`), Target: Target{Kind: "host", ID: "web-1"},
		Effect: Effect{Reversibility: Irreversible},
	})
	if err != nil || ans.Ceiling != 3 || len(ans.Findings) != 1 || ans.Findings[0].Text != "action restart on web-1" || ans.Findings[0].Strength != "moderate" {
		t.Fatalf("answer = %+v, err = %v", ans, err)
	}
	m.guards[a.ID.String()] = g
	if err := m.Ready(t.Context()); err != nil {
		t.Fatalf("Ready = %v, want a scripted guard counted as alive", err)
	}
}
