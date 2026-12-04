package pkghost_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"errors"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
)

const validManifest = `{
  "name": "demo", "version": "1.0.0",
  "settings": [{"key": "token", "label": "Token", "secret": true}],
  "grants": {"hosts": ["api.example.com"], "dial": [{"host": "mail.example.com", "port": 587}], "secrets": ["webhook_key"]},
  "events": [{"name": "alert.opened", "schema": {"type": "object", "required": ["id"], "properties": {"id": {"type": "string"}}}}],
  "operations": [
    {"name": "restart", "class": "action", "idempotent": true,
     "input": {"type": "object", "required": ["host"], "properties": {"host": {"type": "string"}}},
     "effect": {"reversibility": "recoverable", "summary": "restarts a host"}},
    {"name": "status", "class": "lookup", "effect": {"read_only": true}},
    {"name": "read", "class": "secret", "effect": {"read_only": true, "secret_access": true}}
  ],
  "capabilities": {"intake": true, "tick": true},
  "link_url": "https://demo.example.com/link/{code}",
  "webhook": {"header": "X-Signature", "prefix": "sha256=", "secret": "webhook_key"}
}`

// TestManifestIsRefusedWithTheReason guards acceptance: a manifest that
// contradicts itself must be refused when the package is accepted, with the
// reason, rather than surface as a failure while an action runs.
func TestManifestIsRefusedWithTheReason(t *testing.T) {
	tests := []struct {
		name    string
		edit    func(string) string
		wantErr string
	}{
		{"valid", func(s string) string { return s }, ""},
		{"ordinary setting key cannot use secret reference suffix", func(s string) string {
			return strings.Replace(s, `"settings": [{"key": "token", "label": "Token", "secret": true}]`, `"settings": [{"key": "token_ref", "label": "Token reference"}]`, 1)
		}, `setting key "token_ref"`},
		{"valid typed setting tree", func(s string) string {
			return strings.Replace(s, `"settings": [{"key": "token", "label": "Token", "secret": true}]`, `"settings": [{"key": "hosts", "label": "Hosts", "type": "list", "items": {"type": "object", "fields": [{"key": "address", "label": "Address", "required": true}, {"key": "path_roots", "label": "Path roots", "type": "list", "items": {"type": "string"}}]}}]`, 1)
		}, ""},
		{"nested secrets are refused", func(s string) string {
			return strings.Replace(s, `"settings": [{"key": "token", "label": "Token", "secret": true}]`, `"settings": [{"key": "config", "label": "Config", "type": "object", "fields": [{"key": "token", "label": "Token", "secret": true}]}]`, 1)
		}, "only at the root setting level"},
		{"root secret key cannot end in reference suffix", func(s string) string {
			return strings.Replace(s, `"key": "token"`, `"key": "token_ref"`, 1)
		}, `secret setting key "token_ref" must not end in "_ref"`},
		{"secret reference key cannot collide with ordinary setting", func(s string) string {
			return strings.Replace(s, `"settings": [{"key": "token", "label": "Token", "secret": true}]`, `"settings": [{"key": "token", "label": "Token", "secret": true}, {"key": "token_ref", "label": "Token reference"}]`, 1)
		}, `exposed setting key "token_ref" is declared twice`},
		{"scripted lists require item schema", func(s string) string {
			return strings.Replace(s, `"settings": [{"key": "token", "label": "Token", "secret": true}]`, `"settings": [{"key": "hosts", "label": "Hosts", "type": "list"}]`, 1)
		}, "items schema"},
		{"action target is operator-approved disposable", func(s string) string {
			return strings.Replace(s, `"summary": "restarts a host"`, `"summary": "restarts a host", "target_disposable": true`, 1)
		}, ""},
		{"target_disposable on lookup", func(s string) string {
			return strings.Replace(s, `"name": "status", "class": "lookup", "effect": {"read_only": true}`, `"name": "status", "class": "lookup", "effect": {"read_only": true, "target_disposable": true}`, 1)
		}, "target_disposable is for an action"},
		{"unknown field", func(s string) string { return strings.Replace(s, `"version"`, `"surprise": 1, "version"`, 1) }, "surprise"},
		{"bad name", func(s string) string { return strings.Replace(s, `"name": "demo"`, `"name": "Demo"`, 1) }, "name"},
		{"write without idempotency", func(s string) string { return strings.Replace(s, `"idempotent": true,`, ``, 1) }, "idempotent"},
		{"read-only action without idempotency", func(s string) string {
			s = strings.Replace(s, `"idempotent": true,`, ``, 1)
			return strings.Replace(s, `"effect": {"reversibility": "recoverable", "summary": "restarts a host"}`, `"effect": {"read_only": true}`, 1)
		}, "idempotent"},
		{"write without reversibility", func(s string) string { return strings.Replace(s, `"reversibility": "recoverable", `, ``, 1) }, "reversibility"},
		{"lookup that writes", func(s string) string { return strings.Replace(s, `{"read_only": true}}`, `{}}`, 1) }, "lookup is read-only"},
		{"unknown class", func(s string) string { return strings.Replace(s, `"class": "lookup"`, `"class": "tool"`, 1) }, "class"},
		{"secret operation under another name", func(s string) string {
			return strings.Replace(s, `{"name": "read", "class": "secret"`, `{"name": "api_key", "class": "secret"`, 1)
		}, "read"},
		{"broken schema", func(s string) string { return strings.Replace(s, `"required": ["id"]`, `"required": "id"`, 1) }, "schema"},
		{"host with a scheme", func(s string) string { return strings.Replace(s, `"api.example.com"`, `"https://api.example.com"`, 1) }, "grant host"},
		{"dial port out of range", func(s string) string { return strings.Replace(s, `"port": 587`, `"port": 0`, 1) }, "port"},
		{"intake without webhook", func(s string) string {
			return strings.Replace(s, `"webhook": {"header": "X-Signature", "prefix": "sha256=", "secret": "webhook_key"}`, `"webhook": null`, 1)
		}, "webhook"},
		{"webhook secret not granted", func(s string) string { return strings.Replace(s, `"secret": "webhook_key"}`, `"secret": "other"}`, 1) }, "secret grant"},
		{"guard that also declares operations", func(s string) string {
			return strings.Replace(s, `"capabilities": {"intake": true, "tick": true}`, `"capabilities": {"intake": true, "tick": true, "judge": true}`, 1)
		}, "answers judge and nothing else"},
		{"advisory without judge", func(s string) string {
			return strings.Replace(s, `"capabilities": {"intake": true, "tick": true}`, `"capabilities": {"intake": true, "tick": true, "advisory": true}`, 1)
		}, "advisory is for a guard"},
		{"link url without code", func(s string) string { return strings.Replace(s, `/{code}`, ``, 1) }, "{code}"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := pkghost.ParseManifest([]byte(tt.edit(validManifest)))
			switch {
			case tt.wantErr == "" && err != nil:
				t.Fatalf("valid manifest refused: %v", err)
			case tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)):
				t.Fatalf("error = %v, want one naming %q", err, tt.wantErr)
			}
		})
	}
}

const demoScript = `
function intake(req) {
  return [{type: "alert.opened", source_event_id: "e1", fields: {id: JSON.parse(req.payload).id}}];
}
function resolve(req) {
  return {target: {kind: "host", id: req.input.host, environment: "prod"}, effect: {read_only: true, summary: "restart " + req.input.host}};
}
function run(req) {
  return {output: req.operation + ":" + req.input.host + ":" + req.idempotency_key};
}
function tick(state) {
  return {events: [{type: "mystery", fields: {}}], state: state};
}
function judge(action) {
  return {ceiling: 2, findings: [{text: "target " + action.target.id, strength: "weak"}]};
}
`

func demo(t *testing.T) *pkghost.Package {
	t.Helper()
	m, err := pkghost.ParseManifest([]byte(validManifest))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(context.Background(), "demo", demoScript)
	if err != nil {
		t.Fatal(err)
	}
	p, err := pkghost.New(m, rt)
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func sign(key, body string) string {
	mac := hmac.New(sha256.New, []byte(key))
	mac.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestReadOnlyActionStillRequiresIdempotencyKey(t *testing.T) {
	manifest := strings.Replace(validManifest, `"effect": {"reversibility": "recoverable", "summary": "restarts a host"}`, `"effect": {"read_only": true}`, 1)
	m, err := pkghost.ParseManifest([]byte(manifest))
	if err != nil {
		t.Fatalf("manifest: %v", err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), "demo", demoScript)
	if err != nil {
		t.Fatalf("script: %v", err)
	}
	p, err := pkghost.New(m, rt)
	if err != nil {
		t.Fatalf("package: %v", err)
	}
	input := jsontext.Value(`{"host":"web-1"}`)
	_, err = p.Run(t.Context(), pkghost.Call{Operation: "restart", Input: input, Digest: pkghost.Digest("restart", input)})
	if !errors.Is(err, pkghost.ErrNoIdempotencyKey) {
		t.Fatalf("Run error = %v, want missing idempotency key", err)
	}
}

// TestEntryPointsRunOnlyWhatWasJudged guards the host boundary: run refuses
// any operation or input whose digest isn't the judged action's, an operation
// outside the manifest is refused, and a payload that doesn't verify never
// reaches intake.
func TestEntryPointsRunOnlyWhatWasJudged(t *testing.T) {
	ctx := context.Background()
	p := demo(t)
	judged := jsontext.Value(`{"host": "web-1"}`)
	digest := pkghost.Digest("restart", judged)

	t.Run("run the judged action", func(t *testing.T) {
		out, err := p.Run(ctx, pkghost.Call{Operation: "restart", Input: jsontext.Value(`{ "host":"web-1" }`), IdempotencyKey: "k1", Digest: digest})
		if err != nil || out.Value != "restart:web-1:k1" {
			t.Fatalf("out = %+v, err = %v", out, err)
		}
	})
	t.Run("run refuses another input", func(t *testing.T) {
		_, err := p.Run(ctx, pkghost.Call{Operation: "restart", Input: jsontext.Value(`{"host":"db-1"}`), IdempotencyKey: "k1", Digest: digest})
		if !errors.Is(err, pkghost.ErrDigestMismatch) {
			t.Fatalf("err = %v, want a digest mismatch", err)
		}
	})
	t.Run("run refuses an undeclared operation", func(t *testing.T) {
		d := pkghost.Digest("format_disk", judged)
		_, err := p.Run(ctx, pkghost.Call{Operation: "format_disk", Input: judged, IdempotencyKey: "k1", Digest: d})
		if !errors.Is(err, pkghost.ErrUndeclared) {
			t.Fatalf("err = %v, want undeclared", err)
		}
	})
	t.Run("run refuses a write without a key", func(t *testing.T) {
		_, err := p.Run(ctx, pkghost.Call{Operation: "restart", Input: judged, Digest: digest})
		if !errors.Is(err, pkghost.ErrNoIdempotencyKey) {
			t.Fatalf("err = %v, want a missing key", err)
		}
	})
	t.Run("run refuses input that breaks the schema", func(t *testing.T) {
		bad := jsontext.Value(`{"host": 7}`)
		_, err := p.Run(ctx, pkghost.Call{Operation: "restart", Input: bad, IdempotencyKey: "k", Digest: pkghost.Digest("restart", bad)})
		if !errors.Is(err, pkghost.ErrBadInput) {
			t.Fatalf("err = %v, want bad input", err)
		}
	})
	t.Run("a declared write can't be resolved as read-only", func(t *testing.T) {
		res, err := p.Resolve(ctx, "restart", judged)
		if err != nil || res.Effect.ReadOnly || res.Target.ID != "web-1" || res.Effect.Reversibility != pkghost.Recoverable {
			t.Fatalf("resolution = %+v, err = %v", res, err)
		}
	})
	t.Run("intake verifies before the script runs", func(t *testing.T) {
		body := `{"id": "a1"}`
		events, err := p.Intake(ctx, []byte(body), map[string]string{"x-signature": sign("key", body)}, []byte("key"))
		if err != nil || len(events) != 1 || events[0].Type != "alert.opened" {
			t.Fatalf("events = %+v, err = %v", events, err)
		}
		_, err = p.Intake(ctx, []byte(body), map[string]string{"X-Signature": sign("other", body)}, []byte("key"))
		if !errors.Is(err, pkghost.ErrWebhookRejected) {
			t.Fatalf("err = %v, want a rejected webhook", err)
		}
	})
	t.Run("tick refuses an undeclared event type", func(t *testing.T) {
		_, _, err := p.Tick(ctx, nil)
		if !errors.Is(err, pkghost.ErrUndeclared) {
			t.Fatalf("err = %v, want undeclared", err)
		}
	})
	t.Run("a guard package returns the verdict", func(t *testing.T) {
		m, err := pkghost.ParseManifest([]byte(`{"name": "g", "version": "1", "capabilities": {"judge": true}}`))
		if err != nil {
			t.Fatal(err)
		}
		rt, err := script.New(script.DefaultLimits).Load(ctx, "g", `function judge(a) { return {ceiling: 2, findings: [{text: "target " + a.target.id, strength: "weak"}]}; }`)
		if err != nil {
			t.Fatal(err)
		}
		g, err := pkghost.New(m, rt)
		if err != nil {
			t.Fatal(err)
		}
		v, err := g.Judge(ctx, pkghost.Action{Operation: "restart", Input: judged, Digest: digest, Target: pkghost.Target{Kind: "host", ID: "web-1"}})
		if err != nil || v.Ceiling != 2 || len(v.Findings) != 1 || v.Findings[0].Text != "target web-1" {
			t.Fatalf("verdict = %+v, err = %v", v, err)
		}
	})
}
