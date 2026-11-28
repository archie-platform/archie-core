package pkghost_test

import (
	"context"
	"encoding/json/jsontext"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
)

// loadFirstParty accepts a first-party package the way AcceptPackage does: its
// manifest is validated, its script compiled and checked for the handlers the
// manifest needs, and its host functions bound. The packages live in the
// archipelago repository beside this one; a checkout without it skips.
func loadFirstParty(t *testing.T, name string, f *fakes, settings map[string]string) (*pkghost.Package, *pkghost.HostFunctions) {
	t.Helper()
	dir := filepath.Join("..", "..", "..", "..", "..", "archipelago", "packages", name)
	manifest, err := os.ReadFile(filepath.Join(dir, "manifest.json"))
	if os.IsNotExist(err) {
		t.Skip("the archipelago checkout isn't beside this repository")
	}
	if err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(dir, "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	m, err := pkghost.ParseManifest(manifest)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(context.Background(), name, string(source))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := pkghost.New(m, rt)
	if err != nil {
		t.Fatal(err)
	}
	hf := pkghost.NewHostFunctions(m, pkghost.Backends{Fetch: f, SSH: f, Secrets: f, Record: f}, pkghost.DefaultHostLimits)
	hf.UseSettings(settings)
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hf.CloseConns)
	return pkg, hf
}

func call(t *testing.T, p *pkghost.Package, op, input string) (pkghost.Output, error) {
	t.Helper()
	in := jsontext.Value(input)
	return p.Run(t.Context(), pkghost.Call{Operation: op, Input: in, Digest: pkghost.Digest(op, in)})
}

const notification = `{"version":"4","receiver":"archie","groupKey":"g","alerts":[
  {"status":"%s","fingerprint":"abc","startsAt":"2026-11-28T01:02:03.123456789Z","endsAt":"%s","labels":{"alertname":"DiskPressure","instance":"web-1"},"annotations":{"summary":"disk"},"generatorURL":"http://prom/graph"}]}`

// TestAlertmanagerPackage guards the intake contract the old connector kept: a
// re-sent firing alert has the same source event id, a resolve carries the link
// key of the firing it ends, a new firing after a resolve is a new event, and a
// request without the shared token never reaches the script.
func TestAlertmanagerPackage(t *testing.T) {
	f := &fakes{secrets: map[string]string{"webhook_token.token": "tok"}}
	p, _ := loadFirstParty(t, "alertmanager", f, nil)
	auth := map[string]string{"Authorization": "Bearer tok"}
	deliver := func(status, ends, start string) pkghost.Event {
		body := strings.Replace(strings.Replace(notification, "%s", status, 1), "%s", ends, 1)
		body = strings.Replace(body, "2026-11-28T01:02:03.123456789Z", start, 1)
		ev, err := p.Intake(t.Context(), []byte(body), auth, []byte("tok"))
		if err != nil || len(ev) != 1 {
			t.Fatalf("events = %+v, err = %v", ev, err)
		}
		return ev[0]
	}
	first := deliver("firing", "0001-01-01T00:00:00Z", "2026-11-28T01:02:03.123456789Z")
	again := deliver("firing", "0001-01-01T00:00:00Z", "2026-11-28T01:02:03.123456789Z")
	resolved := deliver("resolved", "2026-11-28T02:00:00Z", "2026-11-28T01:02:03.123456789Z")
	refire := deliver("firing", "0001-01-01T00:00:00Z", "2026-11-28T03:00:00Z")
	if first.SourceEventID != again.SourceEventID {
		t.Errorf("a re-sent firing alert has id %q then %q, want the same", first.SourceEventID, again.SourceEventID)
	}
	if resolved.LinkKey != first.LinkKey || resolved.SourceEventID == first.SourceEventID {
		t.Errorf("resolve link %q id %q, firing link %q id %q: a resolve ends its firing and is its own event", resolved.LinkKey, resolved.SourceEventID, first.LinkKey, first.SourceEventID)
	}
	if refire.LinkKey == first.LinkKey || refire.SourceEventID == first.SourceEventID {
		t.Errorf("a new firing after a resolve must be a new event, got link %q id %q", refire.LinkKey, refire.SourceEventID)
	}
	if _, err := p.Intake(t.Context(), []byte(notification), map[string]string{"Authorization": "Bearer nope"}, []byte("tok")); err == nil {
		t.Fatal("a request with the wrong token was accepted")
	}
}

// TestPrometheusPackage guards the lookup: it queries only the server the
// operator accepted, sends the bearer token from the sealed store, and returns
// the data; a failing server is an error, never an empty answer.
func TestPrometheusPackage(t *testing.T) {
	f := &fakes{secrets: map[string]string{"bearer_token.token": "prom-token"}, respBody: `{"status":"success","data":{"resultType":"vector","result":[]}}`}
	p, hf := loadFirstParty(t, "prometheus", f, map[string]string{"url": "http://prometheus.monitoring.svc:9090/"})
	if err := hf.AcceptHosts([]string{"prometheus.monitoring.svc"}); err != nil {
		t.Fatal(err)
	}
	out, err := call(t, p, "query", `{"query":"predict_linear(node_filesystem_avail_bytes[6h], 3600*24)"}`)
	if err != nil || !strings.Contains(out.Value, "vector") {
		t.Fatalf("output = %+v, err = %v", out, err)
	}
	got := f.fetched[len(f.fetched)-1]
	if got.URL.Path != "/api/v1/query" || !strings.Contains(got.URL.RawQuery, "predict_linear") || got.Header["Authorization"] != "Bearer prom-token" {
		t.Fatalf("fetched %s with headers %v", got.URL, got.Header)
	}
	f.respBody = `{"status":"error","error":"bad query"}`
	if _, err := call(t, p, "query", `{"query":"nope("}`); err == nil || !strings.Contains(err.Error(), "bad query") {
		t.Fatalf("a failing server gave %v, want its error", err)
	}
	other, _ := loadFirstParty(t, "prometheus", f, map[string]string{"url": "http://elsewhere.example.org"})
	if _, err := call(t, other, "query", `{"query":"up"}`); err == nil {
		t.Fatal("a server nobody accepted was queried")
	}
}

// TestHostPackage guards the read-only host lookups: a command runs only
// inside the paths configured for the host, over ssh to an accepted target
// with its pinned key, and every call is recorded.
func TestHostPackage(t *testing.T) {
	hosts := `[{"name":"web-1","address":"web-1.example.com:22","user":"archie","paths":["/var/log"]}]`
	f := &fakes{secrets: map[string]string{"ssh_key.private_key": "KEY"}, sshOut: "Filesystem 1B-blocks Used\n"}
	p, hf := loadFirstParty(t, "host", f, map[string]string{"hosts": hosts})
	if err := hf.Accept([]pkghost.DialTarget{{Host: "web-1.example.com", Port: 22, Protocol: pkghost.ProtocolSSH, HostKey: "SHA256:pinned"}}); err != nil {
		t.Fatal(err)
	}
	out, err := call(t, p, "disk_usage", `{"host":"web-1","path":"/var/log/nginx/../app"}`)
	if err != nil || out.Value != f.sshOut {
		t.Fatalf("output = %+v, err = %v", out, err)
	}
	if len(f.commands) != 1 || f.commands[0] != "df -P -B1 -- '/var/log/app'" || f.sshHostKey != "SHA256:pinned" {
		t.Fatalf("ran %v with host key %q", f.commands, f.sshHostKey)
	}
	for _, path := range []string{"/etc", "/var/logs", "/var/log/../../etc", "relative", "/var/log/a'b"} {
		before := len(f.commands)
		if _, err := call(t, p, "dir_sizes", `{"host":"web-1","path":"`+path+`"}`); err == nil || len(f.commands) != before {
			t.Errorf("path %q: err = %v, commands run = %d", path, err, len(f.commands)-before)
		}
	}
	if _, err := call(t, p, "disk_usage", `{"host":"db-9","path":"/var/log"}`); err == nil {
		t.Error("a host that isn't configured was reached")
	}
	var dial, exec int
	for _, r := range f.records {
		switch r.Function {
		case "dial":
			dial++
		case "conn.exec":
			exec++
		}
		if strings.Contains(string(r.Request)+string(r.Response), "KEY") && r.Function != "setting" {
			t.Errorf("the ssh key reached the %s record", r.Function)
		}
	}
	if dial != 1 || exec != 1 {
		t.Errorf("recorded %d dials and %d commands, want 1 of each", dial, exec)
	}
}
