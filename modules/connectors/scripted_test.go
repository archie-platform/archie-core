package connectors

import (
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

// TestScriptedInstallationServesAsAConnector guards the seam between the two
// ways to run a package: a scripted installation opens as the same Connector a
// go-plugin one does, so events, lookups and judged actions reach it unchanged,
// .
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
	c, err := open(t.Context(), "demo", client, nil, spec.Secrets)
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

// TestReadyCountsAScriptedInstallationAsAlive guards readiness: a scripted
// installation has no extension process, so it must not be reported as one
// that exited, or a pod with one never becomes ready after a restart.
func TestReadyCountsAScriptedInstallationAsAlive(t *testing.T) {
	id := uuid.New().String()
	m := &Module{host: NewHost(slog.Default()), running: map[string]*Connector{id: {client: &scriptedClient{}}}}
	if err := m.Ready(t.Context()); err != nil {
		t.Fatalf("Ready = %v, want nil", err)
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
// judgement calls a guard package through the same Guard, request and answer
// as an extension guard, and the package's advisory flag reaches the verdict.
func TestScriptedGuardAnswersThroughTheGuardInterface(t *testing.T) {
	m := &Module{scripts: script.New(script.DefaultLimits), log: slog.Default(), host: NewHost(slog.Default()), guards: map[string]*Guard{}}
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
