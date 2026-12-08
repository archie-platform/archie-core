package pkghost_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"filippo.io/age"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
)

const hostManifest = `{
  "name": "hostdemo", "version": "1.0.0",
  "grants": {"hosts": ["api.example.com", "*.cdn.example.com"], "dial": [{"host": "relay.example.com", "port": 587}, {"host": "*", "port": 22, "protocol": "ssh"}],
             "secrets": ["token", "mac_key", "sign_key", "age_key", "ssh_key"]},
  "events": [{"name": "alert.opened", "schema": {"type": "object"}}],
  "capabilities": {"tick": true}
}`

const hostScript = `
function t(c) {
  try {
    switch (c.fn) {
      case "fetch": return {v: fetch(c.arg)};
      case "dial": return {v: dial(c.arg[0], c.arg[1], c.arg[2])};
      case "conn.exec": return {v: conn.exec(c.arg[0], c.arg[1])};
      case "conn.write": return {v: conn.write(c.arg[0], c.arg[1])};
      case "secret": return {v: secret(c.arg)};
      case "state.put": return {v: state.put(c.arg[0], c.arg[1])};
      case "state.get": return {v: state.get(c.arg)};
      case "schedule": return {v: schedule(c.arg)};
      case "emit": return {v: emit(c.arg)};
      case "model": return {v: model(c.arg)};
      case "asset": return {v: asset(c.arg)};
      case "crypto.hmac": return {v: crypto.hmac(c.arg[0], c.arg[1])};
      case "crypto.sign": return {v: crypto.sign(c.arg[0], c.arg[1])};
      case "crypto.decrypt": return {v: crypto.decrypt(c.arg[0], c.arg[1])};
      case "log": return {v: log("info", c.arg)};
      case "now": return {v: now()};
    }
  } catch (e) { return {err: String(e.message || e)}; }
}
`

type fakes struct {
	mu      sync.Mutex
	records []pkghost.Record
	state   map[string][]byte
	secrets map[string]string
	emitted []pkghost.Event
	fetched []pkghost.FetchRequest
	respLen int
	// sshHostKey is the host key core pinned for the last ssh dial.
	sshHostKey string
	commands   []string
	sshOut     string
	respBody   string
}

func (f *fakes) Record(_ context.Context, r pkghost.Record) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.records = append(f.records, r)
}

func (f *fakes) last() pkghost.Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.records[len(f.records)-1]
}

func (f *fakes) Do(_ context.Context, r pkghost.FetchRequest) (pkghost.FetchResponse, error) {
	f.fetched = append(f.fetched, r)
	if f.respBody != "" {
		return pkghost.FetchResponse{Status: 200, Body: []byte(f.respBody)}, nil
	}
	return pkghost.FetchResponse{Status: 200, Body: bytes.Repeat([]byte("x"), f.respLen)}, nil
}

func (f *fakes) Dial(context.Context, string, int, bool) (io.ReadWriteCloser, error) {
	a, b := net.Pipe()
	go func() { _, _ = io.Copy(io.Discard, b) }()
	return a, nil
}

type fakeSession struct{ f *fakes }

func (s fakeSession) Exec(_ context.Context, cmd string, _ int) (pkghost.SSHResult, error) {
	s.f.commands = append(s.f.commands, cmd)
	if s.f.sshOut != "" {
		return pkghost.SSHResult{Stdout: s.f.sshOut}, nil
	}
	return pkghost.SSHResult{Stdout: "ran " + cmd + " with " + s.f.secrets["ssh_key"], Exit: 0}, nil
}

func (fakeSession) Close() error { return nil }

func (f *fakes) DialSSH(_ context.Context, host string, port int, user, hostKey string, key []byte) (pkghost.SSHSession, error) {
	f.sshHostKey = hostKey
	return fakeSession{f}, nil
}

func (f *fakes) Secret(_ context.Context, ref string) ([]byte, error) {
	return []byte(f.secrets[ref]), nil
}

func (f *fakes) Get(_ context.Context, k string) ([]byte, bool, error) {
	v, ok := f.state[k]
	return v, ok, nil
}

func (f *fakes) Put(_ context.Context, k string, v []byte) error { f.state[k] = v; return nil }

func (f *fakes) Every(context.Context, time.Duration) error { return nil }

func (f *fakes) Emit(_ context.Context, e pkghost.Event) error {
	f.emitted = append(f.emitted, e)
	return nil
}

func (f *fakes) Complete(_ context.Context, req jsontext.Value) (jsontext.Value, error) {
	return jsontext.Value(`{"text":"ok"}`), nil
}

// TestHostFunctionsAreCheckedAndRecorded guards the only way out of a
// package: every function has an allowed call, a call outside the manifest's
// grants that is refused and recorded as a finding, and a value over its cap
// that is refused; and a secret the package read never appears in a record.
func TestHostFunctionsAreCheckedAndRecorded(t *testing.T) {
	const tokenValue = "s3cr3t-token-value"
	pinnedCert := selfSignedCertificate(t)
	identity, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	var sealed bytes.Buffer
	w, err := age.Encrypt(&sealed, identity.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(w, "decrypted text")
	_ = w.Close()

	f := &fakes{state: map[string][]byte{}, respLen: 4, secrets: map[string]string{
		"token": tokenValue, "mac_key": "hmac-key", "age_key": identity.String(),
		"ssh_key": "PRIVATE-KEY-MATERIAL", "sign_key": base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
	}}
	m, err := pkghost.ParseManifest([]byte(hostManifest))
	if err != nil {
		t.Fatal(err)
	}
	limits := pkghost.DefaultHostLimits
	limits.FetchRequest, limits.FetchResponse, limits.StateValue, limits.EmitPayload = 64, 64, 32, 64
	limits.ModelRequest, limits.Asset, limits.MaxConns = 64, 8, 2
	hf := pkghost.NewHostFunctions(m, pkghost.Backends{
		Fetch: f, Dial: f, SSH: f, Secrets: f, State: f, Schedule: f, Emit: f, Model: f, Record: f,
		Assets: fstest.MapFS{"small.txt": {Data: []byte("tiny")}, "big.txt": {Data: []byte("0123456789abcdef")}},
	}, limits)
	rt, err := script.New(script.DefaultLimits).Load(context.Background(), "hostdemo", hostScript)
	if err != nil {
		t.Fatal(err)
	}
	if err := hf.AcceptHosts([]string{"api.example.com", "a.cdn.example.com"}); err != nil {
		t.Fatal(err)
	}
	if err := hf.Accept([]pkghost.DialTarget{{Host: "web-1.example.com", Port: 22, Protocol: pkghost.ProtocolSSH, HostKey: "SHA256:pinned"}}); err != nil {
		t.Fatal(err)
	}
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(hf.CloseConns)

	// A package reads a secret before it uses it, which is how core learns its
	// value; a header that carries it then must not reach a record either.
	if _, err := rt.Call(context.Background(), "t", jsontext.Value(`{"fn":"secret","arg":"token"}`)); err != nil {
		t.Fatal(err)
	}
	big := strings.Repeat("x", 100)
	tests := []struct {
		name        string
		fn          string
		arg         any
		wantOutcome string
		wantFinding bool
	}{
		{"fetch granted host", "fetch", map[string]any{"url": "https://api.example.com/v1", "headers": map[string]any{"X-Forwarded": tokenValue, "Authorization": "Bearer other"}}, pkghost.OutcomeOK, false},
		{"fetch granted wildcard", "fetch", map[string]any{"url": "https://a.cdn.example.com/x"}, pkghost.OutcomeOK, false},
		{"fetch ungranted host", "fetch", map[string]any{"url": "https://evil.example.org/"}, pkghost.OutcomeRefused, true},
		{"fetch the wildcard's apex", "fetch", map[string]any{"url": "https://cdn.example.com/"}, pkghost.OutcomeRefused, true},
		{"fetch request over cap", "fetch", map[string]any{"url": "https://api.example.com/", "method": "POST", "body": big}, pkghost.OutcomeOverCap, false},
		{"fetch with a pinned server certificate", "fetch", map[string]any{"url": "https://api.example.com/v1", "server_cert": string(pinnedCert)}, pkghost.OutcomeOK, false},
		{"fetch with a server certificate that is not PEM", "fetch", map[string]any{"url": "https://api.example.com/v1", "server_cert": "not a certificate"}, pkghost.OutcomeError, false},
		{"dial granted target", "dial", []any{"relay.example.com", 587, map[string]any{"tls": true}}, pkghost.OutcomeOK, false},
		{"dial ssh to an accepted host", "dial", []any{"web-1.example.com", 22, map[string]any{"protocol": "ssh", "user": "ops", "auth": "ssh_key"}}, pkghost.OutcomeOK, false},
		{"run a command over ssh", "conn.exec", []any{2, "df -h"}, pkghost.OutcomeOK, false},
		{"exec on a raw socket", "conn.exec", []any{1, "id"}, pkghost.OutcomeError, false},
		{"dial ssh to a host nobody accepted", "dial", []any{"db-1.example.com", 22, map[string]any{"protocol": "ssh", "user": "ops", "auth": "ssh_key"}}, pkghost.OutcomeRefused, true},
		{"dial over the connection cap", "dial", []any{"relay.example.com", 587}, pkghost.OutcomeOverCap, false},
		{"dial ungranted port", "dial", []any{"relay.example.com", 22}, pkghost.OutcomeRefused, true},
		{"write to an open connection", "conn.write", []any{1, base64.StdEncoding.EncodeToString([]byte("EHLO"))}, pkghost.OutcomeOK, false},
		{"write to a connection that was never opened", "conn.write", []any{99, ""}, pkghost.OutcomeRefused, true},
		{"secret granted", "secret", "token", pkghost.OutcomeOK, false},
		{"secret not granted", "secret", "root_password", pkghost.OutcomeRefused, true},
		{"state put", "state.put", []any{"cursor", map[string]any{"n": 1}}, pkghost.OutcomeOK, false},
		{"state get", "state.get", "cursor", pkghost.OutcomeOK, false},
		{"state put over cap", "state.put", []any{"cursor", big}, pkghost.OutcomeOverCap, false},
		{"schedule", "schedule", "1m", pkghost.OutcomeOK, false},
		{"schedule too often", "schedule", "1s", pkghost.OutcomeOverCap, false},
		{"emit declared event", "emit", map[string]any{"type": "alert.opened", "fields": map[string]any{}}, pkghost.OutcomeOK, false},
		{"emit undeclared event", "emit", map[string]any{"type": "mystery", "fields": map[string]any{}}, pkghost.OutcomeRefused, true},
		{"emit over cap", "emit", map[string]any{"type": "alert.opened", "fields": map[string]any{"a": big}}, pkghost.OutcomeOverCap, false},
		{"model", "model", map[string]any{"prompt": "hi"}, pkghost.OutcomeOK, false},
		{"model over cap", "model", map[string]any{"prompt": big}, pkghost.OutcomeOverCap, false},
		{"asset shipped", "asset", "small.txt", pkghost.OutcomeOK, false},
		{"asset outside the package", "asset", "../etc/passwd", pkghost.OutcomeRefused, true},
		{"asset over cap", "asset", "big.txt", pkghost.OutcomeOverCap, false},
		{"hmac granted key", "crypto.hmac", []any{"mac_key", "data"}, pkghost.OutcomeOK, false},
		{"hmac ungranted key", "crypto.hmac", []any{"other", "data"}, pkghost.OutcomeRefused, true},
		{"sign", "crypto.sign", []any{"sign_key", "data"}, pkghost.OutcomeOK, false},
		{"decrypt", "crypto.decrypt", []any{"age_key", base64.StdEncoding.EncodeToString(sealed.Bytes())}, pkghost.OutcomeOK, false},
		{"log", "log", "hello", pkghost.OutcomeOK, false},
		{"now", "now", nil, pkghost.OutcomeOK, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in, err := json.Marshal(map[string]any{"fn": tt.fn, "arg": tt.arg})
			if err != nil {
				t.Fatal(err)
			}
			before := len(f.records)
			if _, err := rt.Call(context.Background(), "t", in); err != nil {
				t.Fatal(err)
			}
			if len(f.records) != before+1 {
				t.Fatalf("recorded %d calls, want 1", len(f.records)-before)
			}
			got := f.last()
			if got.Function != tt.fn || got.Outcome != tt.wantOutcome || got.Finding != tt.wantFinding {
				t.Fatalf("record = %s %s finding=%v (%s), want %s %s finding=%v", got.Function, got.Outcome, got.Finding, got.Error, tt.fn, tt.wantOutcome, tt.wantFinding)
			}
		})
	}

	if auth := f.fetched[0].Header["Authorization"]; auth != "Bearer other" {
		t.Fatalf("the fetcher got Authorization %q, want the package's own value", auth)
	}
	var pinned bool
	for _, r := range f.fetched {
		if len(r.ServerCertPEM) > 0 {
			pinned = bytes.Equal(r.ServerCertPEM, pinnedCert)
		}
	}
	if !pinned {
		t.Fatal("the fetcher never got the server certificate the package pinned")
	}
	if f.sshHostKey != "SHA256:pinned" {
		t.Fatalf("core pinned host key %q for ssh, want the accepted one", f.sshHostKey)
	}
	for _, r := range f.records {
		if strings.Contains(string(r.Request), "Bearer other") {
			t.Fatalf("an Authorization header reached the %s record", r.Function)
		}
		all := string(r.Request) + string(r.Response) + r.Error
		if strings.Contains(all, tokenValue) || strings.Contains(all, "PRIVATE-KEY-MATERIAL") || strings.Contains(all, "decrypted text") {
			t.Fatalf("a secret reached the %s record: %s", r.Function, all)
		}
	}
}

// TestFetchRespectsAcceptedHosts guards against a script reaching a declared
// host that the operator omitted from its installation grant.
func TestFetchRespectsAcceptedHosts(t *testing.T) {
	m, err := pkghost.ParseManifest([]byte(hostManifest))
	if err != nil {
		t.Fatal(err)
	}
	f := &fakes{}
	h := pkghost.NewHostFunctions(m, pkghost.Backends{Fetch: f, Record: f}, pkghost.DefaultHostLimits)
	if err := h.AcceptHosts([]string{"api.example.com"}); err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), "hostdemo", hostScript)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Bind(rt); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ host, outcome string }{
		{"api.example.com", pkghost.OutcomeOK},
		{"a.cdn.example.com", pkghost.OutcomeRefused},
	} {
		in, err := json.Marshal(map[string]any{"fn": "fetch", "arg": map[string]any{"url": "https://" + tc.host}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := rt.Call(t.Context(), "t", in); err != nil {
			t.Fatal(err)
		}
		if got := f.last().Outcome; got != tc.outcome {
			t.Errorf("%s: outcome %q, want %q", tc.host, got, tc.outcome)
		}
	}
}
