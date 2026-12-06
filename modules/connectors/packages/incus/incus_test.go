package incus_test

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/modules/connectors/internal/pkghost"
	"github.com/archie-platform/archie-core/modules/connectors/internal/script"
	"github.com/archie-platform/archie-core/modules/connectors/packages/incus"
)

const (
	deleteInput  = `{"project":"default","container":"web-1","path":"/var/cache/runner/tmp"}`
	snapshotName = "archie-"
)

type recordedSnapshot struct {
	name    string
	created time.Time
}

// fakeIncus is a fake Incus API: it takes snapshots, runs the commands the
// package sends, and records both, so a test can see what reached the server.
type fakeIncus struct {
	mu        sync.Mutex
	snapshots map[string][]recordedSnapshot
	ops       map[string]map[string]any
	files     map[string]string
	deleted   []string
	nextOp    int
}

func newFakeIncus() *fakeIncus {
	return &fakeIncus{
		snapshots: map[string][]recordedSnapshot{}, ops: map[string]map[string]any{}, files: map[string]string{},
	}
}

// install serves the fake over TLS, and presents the client certificate core
// holds on every request, so the package's credential path is exercised.
func (f *fakeIncus) install(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /1.0/instances/{name}/snapshots", f.listSnapshots)
	mux.HandleFunc("POST /1.0/instances/{name}/snapshots", f.createSnapshot)
	mux.HandleFunc("POST /1.0/instances/{name}/exec", f.exec)
	mux.HandleFunc("GET /1.0/operations/{id}/wait", f.wait)
	mux.HandleFunc("GET /1.0/instances/{name}/logs/exec-output/{file}", f.readOutput)
	mux.HandleFunc("DELETE /1.0/instances/{name}/logs/exec-output/{file}", f.removeOutput)
	srv := httptest.NewUnstartedServer(mux)
	srv.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12} //nolint:gosec // a test server authenticates the client's certificate, not its chain
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return srv
}

// start records one operation and returns its ID. The caller holds f.mu.
func (f *fakeIncus) start(meta map[string]any) string {
	f.nextOp++
	id := fmt.Sprintf("op%d", f.nextOp)
	f.ops[id] = meta
	return id
}

func async(id string) map[string]any {
	return map[string]any{"type": "async", "status": "Operation created", "status_code": 100, "operation": "/1.0/operations/" + id}
}

func finished(id string, meta map[string]any) map[string]any {
	return map[string]any{"type": "sync", "status": "Success", "status_code": 200, "metadata": map[string]any{
		"id": id, "class": "task", "status": "Success", "status_code": 200, "metadata": meta,
	}}
}

func reply(w http.ResponseWriter, body any) {
	raw, err := json.Marshal(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(raw)
}

func (f *fakeIncus) listSnapshots(w http.ResponseWriter, r *http.Request) {
	key := r.URL.Query().Get("project") + "/" + r.PathValue("name")
	f.mu.Lock()
	list := make([]map[string]any, 0, len(f.snapshots[key]))
	for _, s := range f.snapshots[key] {
		list = append(list, map[string]any{"name": s.name, "created_at": s.created.UTC().Format(time.RFC3339Nano)})
	}
	f.mu.Unlock()
	reply(w, map[string]any{"type": "sync", "status": "Success", "status_code": 200, "metadata": list})
}

func (f *fakeIncus) createSnapshot(w http.ResponseWriter, r *http.Request) {
	var post struct {
		Name string `json:"name"`
	}
	if err := json.UnmarshalRead(r.Body, &post); err != nil || post.Name == "" {
		http.Error(w, "a snapshot needs a name", http.StatusBadRequest)
		return
	}
	key := r.URL.Query().Get("project") + "/" + r.PathValue("name")
	f.mu.Lock()
	f.snapshots[key] = append(f.snapshots[key], recordedSnapshot{name: post.Name, created: time.Now()})
	id := f.start(map[string]any{})
	f.mu.Unlock()
	reply(w, async(id))
}

// exec runs the command the way Incus does without a websocket: it records the
// output in operation log files and reports the exit code in the operation.
func (f *fakeIncus) exec(w http.ResponseWriter, r *http.Request) {
	var post struct {
		Command      []string `json:"command"`
		WaitForWS    bool     `json:"wait-for-websocket"`
		RecordOutput bool     `json:"record-output"`
	}
	if err := json.UnmarshalRead(r.Body, &post); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	if post.WaitForWS || !post.RecordOutput || len(post.Command) == 0 {
		http.Error(w, "the connector must record the output of a non-interactive command", http.StatusBadRequest)
		return
	}
	name := r.PathValue("name")
	f.mu.Lock()
	id := f.start(map[string]any{})
	exit, stdout, stderr := f.execute(post.Command)
	f.files["exec_"+id+".stdout"], f.files["exec_"+id+".stderr"] = stdout, stderr
	f.ops[id] = map[string]any{"return": exit, "output": map[string]any{
		"1": "/1.0/instances/" + name + "/logs/exec-output/exec_" + id + ".stdout",
		"2": "/1.0/instances/" + name + "/logs/exec-output/exec_" + id + ".stderr",
	}}
	f.mu.Unlock()
	reply(w, async(id))
}

// execute answers the two commands the package runs: realpath resolves a path
// inside the container, and rm removes one. The caller holds f.mu.
func (f *fakeIncus) execute(argv []string) (int, string, string) {
	path := argv[len(argv)-1]
	switch argv[0] {
	case "realpath":
		return 0, path + "\n", ""
	case "rm":
		f.deleted = append(f.deleted, path)
		return 0, "", ""
	}
	return 127, "", argv[0] + ": not found"
}

func (f *fakeIncus) wait(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	f.mu.Lock()
	meta, ok := f.ops[id]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	reply(w, finished(id, meta))
}

func (f *fakeIncus) readOutput(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	body, ok := f.files[r.PathValue("file")]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	_, _ = w.Write([]byte(body))
}

func (f *fakeIncus) removeOutput(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	delete(f.files, r.PathValue("file"))
	f.mu.Unlock()
	reply(w, map[string]any{"type": "sync", "status": "Success", "status_code": 200})
}

func (f *fakeIncus) snapshotCount(key string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.snapshots[key])
}

func (f *fakeIncus) removed() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.deleted)
}

// testFetcher reaches the fake's test certificate and presents the client
// certificate the package asks core for, the way pkghost.HTTPFetcher does in
// the binary. It refuses a request that doesn't pin the server's own
// certificate, so a package that stops passing the setting fails here.
type testFetcher struct {
	roots  *x509.CertPool
	server *x509.Certificate
}

func (f testFetcher) Do(ctx context.Context, r pkghost.FetchRequest) (pkghost.FetchResponse, error) {
	pinned, err := pemCertificate(r.ServerCertPEM)
	if err != nil || !bytes.Equal(pinned.Raw, f.server.Raw) {
		return pkghost.FetchResponse{}, fmt.Errorf("the request pinned %q, not the server's certificate", string(r.ServerCertPEM))
	}
	config := &tls.Config{RootCAs: f.roots, MinVersion: tls.VersionTLS12}
	if len(r.ClientCertPEM) > 0 {
		cert, err := tls.X509KeyPair(r.ClientCertPEM, r.ClientCertPEM)
		if err != nil {
			return pkghost.FetchResponse{}, fmt.Errorf("client certificate: %w", err)
		}
		config.Certificates = []tls.Certificate{cert}
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: config}, Timeout: time.Minute}
	defer client.CloseIdleConnections()
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL.String(), bytes.NewReader(r.Body))
	if err != nil {
		return pkghost.FetchResponse{}, err
	}
	for k, v := range r.Header {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req) //nolint:gosec // the URL is the test server's
	if err != nil {
		return pkghost.FetchResponse{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(r.MaxResponse)))
	if err != nil {
		return pkghost.FetchResponse{}, err
	}
	return pkghost.FetchResponse{Status: resp.StatusCode, Body: body}, nil
}

type secret string

func (s secret) Secret(context.Context, string) ([]byte, error) { return []byte(s), nil }

func load(t *testing.T, srv *httptest.Server, clientCert string) *pkghost.Package {
	t.Helper()
	man, err := pkghost.ParseManifest(incus.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	rt, err := script.New(script.DefaultLimits).Load(t.Context(), man.Name, string(incus.Script()))
	if err != nil {
		t.Fatal(err)
	}
	pkg, err := pkghost.New(man, rt)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	hf := pkghost.NewHostFunctions(man, pkghost.Backends{
		Fetch: testFetcher{roots: roots, server: srv.Certificate()}, Secrets: secret(clientCert),
	}, pkghost.DefaultHostLimits)
	hf.UseSettings(map[string]string{
		"endpoint":           srv.URL,
		"server_certificate": string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})),
		"containers": `[{"project":"default","name":"web-1","environment":"production","cache_paths":["/var/cache/runner"]},` +
			`{"project":"default","name":"db-1","environment":"production","cache_paths":["/var/cache/postgres"]}]`,
		"commands":        `[{"name":"disk_usage","argv":["/usr/bin/df","-P","-B1"]}]`,
		"snapshot_window": "24h",
	})
	if err := hf.AcceptHosts([]string{"127.0.0.1"}); err != nil {
		t.Fatal(err)
	}
	if err := hf.Bind(rt); err != nil {
		t.Fatal(err)
	}
	return pkg
}

// clientCertificate is the client certificate and key core holds as one PEM,
// which is how an operator enters the credential slot.
func clientCertificate(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "archie"},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalECPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})
	return string(certPEM) + string(keyPEM)
}

func resolveAction(t *testing.T, p *pkghost.Package, operation, input string) pkghost.Resolution {
	t.Helper()
	res, err := p.Resolve(t.Context(), operation, jsontext.Value(input))
	if err != nil {
		t.Fatalf("resolve %s: %v", operation, err)
	}
	return res
}

func runAction(t *testing.T, p *pkghost.Package, operation, input, key string) pkghost.Output {
	t.Helper()
	in := jsontext.Value(input)
	out, err := p.Run(t.Context(), pkghost.Call{Operation: operation, Input: in, IdempotencyKey: key, Digest: pkghost.Digest(operation, in)})
	if err != nil {
		t.Fatalf("run %s: %v", operation, err)
	}
	return out
}

// assertTarget checks what judgement records for a container, and that nothing
// inside it is declared disposable (R17).
func assertTarget(t *testing.T, res pkghost.Resolution, id string) {
	t.Helper()
	if res.Target.Kind != "container" || res.Target.ID != id || res.Target.Environment != "production" {
		t.Errorf("target = %+v, want container %s in production", res.Target, id)
	}
	if res.Target.Disposable {
		t.Errorf("%s is declared disposable; nothing inside a container is (R17)", id)
	}
}

// TestIncusDeclaresItsEffects guards R16 and R17 at the declaration a guard and
// a hard rule read: the lookups are read-only, each action says how far it can
// be undone, and an action with effects honours its idempotency key.
func TestIncusDeclaresItsEffects(t *testing.T) {
	man, err := pkghost.ParseManifest(incus.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]struct {
		readOnly      bool
		reversibility string
	}{
		"list_containers":    {readOnly: true},
		"run_command":        {readOnly: true},
		"snapshot_container": {reversibility: pkghost.Recoverable},
		"delete_cache":       {reversibility: pkghost.Irreversible},
	}
	if len(man.Operations) != len(want) {
		t.Fatalf("the package declares %d operations, want %d", len(man.Operations), len(want))
	}
	for _, op := range man.Operations {
		w, ok := want[op.Name]
		if !ok {
			t.Errorf("undeclared operation %q", op.Name)
			continue
		}
		if op.Effect.ReadOnly != w.readOnly || op.Effect.Reversibility != w.reversibility {
			t.Errorf("%s declares read_only %v and reversibility %q, want %v and %q",
				op.Name, op.Effect.ReadOnly, op.Effect.Reversibility, w.readOnly, w.reversibility)
		}
		if !w.readOnly && !op.Idempotent {
			t.Errorf("%s has effects but doesn't declare idempotent, so a retry could run it twice", op.Name)
		}
	}
}

// TestSnapshotMakesTheDeleteRecoverable guards R17 and the demo's sequence
// (R16): nothing inside a container is disposable, a delete with no recent
// snapshot is irreversible, and the snapshot taken first makes the same delete
// recoverable, once however often the snapshot is retried.
func TestSnapshotMakesTheDeleteRecoverable(t *testing.T) {
	inst := newFakeIncus()
	p := load(t, inst.install(t), clientCertificate(t))

	before := resolveAction(t, p, "delete_cache", deleteInput)
	assertTarget(t, before, "default/web-1")
	if before.Effect.Reversibility != pkghost.Irreversible {
		t.Errorf("a delete with no recent snapshot is %q, want %q", before.Effect.Reversibility, pkghost.Irreversible)
	}

	// A path outside the container's cache paths never reaches judgement.
	outside := `{"project":"default","container":"web-1","path":"/var/lib/postgres"}`
	if _, err := p.Resolve(t.Context(), "delete_cache", jsontext.Value(outside)); err == nil {
		t.Fatal("a path outside the container's cache paths was resolved")
	}

	snapshot := `{"project":"default","container":"web-1"}`
	first := runAction(t, p, "snapshot_container", snapshot, "run1:step2:1")
	runAction(t, p, "snapshot_container", snapshot, "run1:step2:1")
	if n := inst.snapshotCount("default/web-1"); n != 1 {
		t.Fatalf("a retried snapshot took %d snapshots, want the one it already took", n)
	}
	if !strings.Contains(first.Value, snapshotName) {
		t.Errorf("the snapshot action returned %q, want the snapshot's name", first.Value)
	}

	after := resolveAction(t, p, "delete_cache", deleteInput)
	assertTarget(t, after, "default/web-1")
	if after.Effect.Reversibility != pkghost.Recoverable {
		t.Fatalf("the delete resolves %q after a snapshot, want %q", after.Effect.Reversibility, pkghost.Recoverable)
	}
	if after.Effect.Summary == before.Effect.Summary {
		t.Errorf("judgement sees the same summary before and after the snapshot: %q", after.Effect.Summary)
	}

	// A container with no snapshot keeps an irreversible delete.
	other := resolveAction(t, p, "delete_cache", `{"project":"default","container":"db-1","path":"/var/cache/postgres/wal"}`)
	if other.Effect.Reversibility != pkghost.Irreversible {
		t.Errorf("a delete in a container with no snapshot is %q, want %q", other.Effect.Reversibility, pkghost.Irreversible)
	}
}

// TestJudgedDeleteRunsOnlyTheJudgedAction guards R18 for the delete: a call
// whose digest isn't the judged one never reaches the container, and the judged
// one removes the confined path with a command run inside it.
func TestJudgedDeleteRunsOnlyTheJudgedAction(t *testing.T) {
	inst := newFakeIncus()
	p := load(t, inst.install(t), clientCertificate(t))

	elsewhere := jsontext.Value(`{"project":"default","container":"web-1","path":"/var/cache/runner/keep"}`)
	_, err := p.Run(t.Context(), pkghost.Call{
		Operation: "delete_cache", Input: elsewhere, IdempotencyKey: "run1:step3:1",
		Digest: pkghost.Digest("delete_cache", jsontext.Value(deleteInput)),
	})
	if !errors.Is(err, pkghost.ErrDigestMismatch) {
		t.Fatalf("running another input than the judged one gave %v, want %v", err, pkghost.ErrDigestMismatch)
	}
	if removed := inst.removed(); len(removed) != 0 {
		t.Fatalf("something ran inside the container before the judged check: %v", removed)
	}

	out := runAction(t, p, "delete_cache", deleteInput, "run1:step3:1")
	if want := `{"deleted":"/var/cache/runner/tmp"}`; out.Value != want {
		t.Errorf("delete output = %q, want %q", out.Value, want)
	}
	if removed := inst.removed(); !slices.Equal(removed, []string{"/var/cache/runner/tmp"}) {
		t.Errorf("removed %v, want the judged path", removed)
	}
}

// pemCertificate reads the first certificate in a PEM value.
func pemCertificate(pemBytes []byte) (*x509.Certificate, error) {
	block, _ := pem.Decode(pemBytes)
	if block == nil {
		return nil, errors.New("no PEM certificate")
	}
	return x509.ParseCertificate(block.Bytes)
}
