package archie

import (
	"context"
	json "encoding/json/v2"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/archie-platform/archie-core/internal/platform/health"
	"github.com/archie-platform/archie-core/modules/governance"
)

//nolint:gosec // G101: a fake credential, sent to prove it opens nothing before an owner exists.
const testAdminToken = "Bearer a-bootstrap-admin-token"

// testLog discards what the gate and activation log.
func testLog() *slog.Logger { return slog.New(slog.DiscardHandler) }

// setUpRequired is durable state on an instance with no owner.
func setUpRequired(context.Context) (bool, error) { return true, nil }

// setUpDone is durable state on an instance whose owner setup has committed.
func setUpDone(context.Context) (bool, error) { return false, nil }

// reached records the requests that get past the gate, so a test can tell a
// refusal from a handler that ran.
type reached struct {
	mu   sync.Mutex
	seen []string
}

func (r *reached) handle(w http.ResponseWriter, req *http.Request) {
	r.mu.Lock()
	r.seen = append(r.seen, req.Method+" "+req.URL.Path)
	r.mu.Unlock()
	w.WriteHeader(http.StatusOK)
}

func (r *reached) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.seen)
}

func (r *reached) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.seen...)
}

// testServer builds the surface Run serves, with a stand-in for the API. The
// stand-in answers the routes the setup page calls and records every other
// route a request can reach.
func testServer(t *testing.T) (*http.ServeMux, *reached, *gate) {
	t.Helper()
	hit := &reached{}
	ops := http.NewServeMux()
	ops.HandleFunc("GET "+authStatusPath, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"setup_required":true,"user":null}`))
	})
	ops.HandleFunc("POST "+setUpAccountPath, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
	ops.HandleFunc("GET /api/system/bootstrap", hit.handle)
	ops.HandleFunc("POST /hooks/{source}", hit.handle)
	ops.HandleFunc("GET /api/docs", hit.handle)
	ops.HandleFunc("GET /api/openapi", hit.handle)
	ops.HandleFunc("POST /api/auth/login", hit.handle)
	ops.HandleFunc("GET /oauth2/login", hit.handle)
	ops.HandleFunc("GET /api/tasks", hit.handle)

	checks := health.NewRegistry()
	checks.Register("database", func(context.Context) error { return nil })
	g := newGate(ops)
	return serveSurface(checks, g), hit, g
}

func do(t *testing.T, served http.Handler, method, path string, withAdmin bool) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), method, path, nil)
	if withAdmin {
		req.Header.Set("Authorization", testAdminToken)
	}
	rec := httptest.NewRecorder()
	served.ServeHTTP(rec, req)
	return rec
}

// TestClosedGateServesOnlySetup guards the regression this issue was filed for:
// with no owner in the database, the bootstrap admin token still reached
// GET /api/system/bootstrap, and every other operational route with it.
func TestClosedGateServesOnlySetup(t *testing.T) {
	tests := []struct {
		name   string
		method string
		path   string
		admin  bool
		status int
		body   string
	}{
		{name: "auth status", method: http.MethodGet, path: authStatusPath, status: http.StatusOK, body: `"setup_required":true`},
		{name: "auth status by head", method: http.MethodHead, path: authStatusPath, status: http.StatusOK},
		{name: "set up the owner", method: http.MethodPost, path: setUpAccountPath, status: http.StatusCreated},
		{name: "liveness", method: http.MethodGet, path: "/healthz", status: http.StatusOK, body: "ok\n"},

		// From here down nothing reaches a handler, credential or not.
		{name: "operational API", method: http.MethodGet, path: "/api/system/bootstrap", status: http.StatusNotFound},
		{name: "operational API with the admin token", method: http.MethodGet, path: "/api/system/bootstrap", admin: true, status: http.StatusNotFound},
		{name: "another operational read", method: http.MethodGet, path: "/api/tasks", status: http.StatusNotFound},
		{name: "another operational read with the admin token", method: http.MethodGet, path: "/api/tasks", admin: true, status: http.StatusNotFound},
		{name: "webhook intake", method: http.MethodPost, path: "/hooks/github", status: http.StatusNotFound},
		{name: "API document", method: http.MethodGet, path: "/api/docs", status: http.StatusNotFound},
		{name: "OpenAPI document", method: http.MethodGet, path: "/api/openapi", status: http.StatusNotFound},
		{name: "sign in", method: http.MethodPost, path: "/api/auth/login", status: http.StatusNotFound},
		{name: "OIDC sign in", method: http.MethodGet, path: "/oauth2/login", status: http.StatusNotFound},
		{name: "a route inside the SPA", method: http.MethodGet, path: "/tasks", status: http.StatusNotFound},
		{name: "a route inside the SPA with a trailing slash", method: http.MethodGet, path: "/settings/status/", status: http.StatusNotFound},
		{name: "setup by GET", method: http.MethodGet, path: setUpAccountPath, status: http.StatusNotFound},
		{name: "status by POST", method: http.MethodPost, path: authStatusPath, status: http.StatusNotFound},
		{name: "status with a trailing slash", method: http.MethodGet, path: authStatusPath + "/", status: http.StatusNotFound},
		{name: "the root path", method: http.MethodGet, path: "/", status: http.StatusNotFound},
		{name: "a dashboard asset", method: http.MethodGet, path: "/assets/app.js", status: http.StatusNotFound},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			served, hit, _ := testServer(t)
			rec := do(t, served, tc.method, tc.path, tc.admin)
			if rec.Code != tc.status {
				t.Fatalf("%s %s: status = %d, want %d", tc.method, tc.path, rec.Code, tc.status)
			}
			if tc.body != "" && !strings.Contains(rec.Body.String(), tc.body) {
				t.Fatalf("%s %s: body = %q, want it to contain %q", tc.method, tc.path, rec.Body.String(), tc.body)
			}
			if got := hit.count(); got != 0 {
				t.Fatalf("%s %s: %d operational handlers ran, want none (reached %v)", tc.method, tc.path, got, hit.paths())
			}
		})
	}
}

// TestOpenGateServesOperations guards the other half: the routes the gate
// refuses before setup are the ones that answer after it, so a refusal above
// is the gate's decision and not a missing route.
func TestOpenGateServesOperations(t *testing.T) {
	tests := []struct {
		name    string
		method  string
		path    string
		admin   bool
		status  int
		handled int
		body    string
	}{
		{name: "operational API with the admin token", method: http.MethodGet, path: "/api/system/bootstrap", admin: true, status: http.StatusOK, handled: 1},
		{name: "another operational read", method: http.MethodGet, path: "/api/tasks", status: http.StatusOK, handled: 1},
		{name: "webhook intake", method: http.MethodPost, path: "/hooks/github", status: http.StatusOK, handled: 1},
		{name: "API document", method: http.MethodGet, path: "/api/docs", status: http.StatusOK, handled: 1},
		{name: "OpenAPI document", method: http.MethodGet, path: "/api/openapi", status: http.StatusOK, handled: 1},
		{name: "sign in", method: http.MethodPost, path: "/api/auth/login", status: http.StatusOK, handled: 1},
		{name: "OIDC sign in", method: http.MethodGet, path: "/oauth2/login", status: http.StatusOK, handled: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			served, hit, g := testServer(t)
			g.publish()
			rec := do(t, served, tc.method, tc.path, tc.admin)
			if rec.Code != tc.status {
				t.Fatalf("%s %s: status = %d, want %d", tc.method, tc.path, rec.Code, tc.status)
			}
			if tc.body != "" && !strings.Contains(rec.Body.String(), tc.body) {
				t.Fatalf("%s %s: body = %q, want it to contain %q", tc.method, tc.path, rec.Body.String(), tc.body)
			}
			if got := hit.count(); got != tc.handled {
				t.Fatalf("%s %s: %d operational handlers ran, want %d (reached %v)", tc.method, tc.path, got, tc.handled, hit.paths())
			}
		})
	}
}

func TestGateIsNotBypassedByPathTricks(t *testing.T) {
	// A path the mux cleans is redirected before the gate sees it, and the
	// cleaned path is refused in turn, so no spelling reaches a handler.
	for _, path := range []string{"//api/system/bootstrap", "/api/../api/system/bootstrap", "/api/./system/bootstrap", "/api/auth/../system/bootstrap"} {
		t.Run(path, func(t *testing.T) {
			served, hit, _ := testServer(t)
			rec := do(t, served, http.MethodGet, path, true)
			if rec.Code == http.StatusOK {
				t.Fatalf("%s: status 200, want a refusal", path)
			}
			if location := rec.Header().Get("Location"); location != "" {
				if followed := do(t, served, http.MethodGet, location, true); followed.Code != http.StatusNotFound {
					t.Fatalf("%s redirected to %s, which answered %d, want 404", path, location, followed.Code)
				}
			}
			if got := hit.count(); got != 0 {
				t.Fatalf("%s: %d operational handlers ran, want none (reached %v)", path, got, hit.paths())
			}
		})
	}
}

func TestReadinessReportsSetupUntilOperationsStart(t *testing.T) {
	// A missing owner is not a crash: liveness answers, readiness says why the
	// instance serves nothing operational, and the dependency checks take over
	// once operations are up.
	served, _, g := testServer(t)
	if rec := do(t, served, http.MethodGet, "/healthz", false); rec.Code != http.StatusOK {
		t.Fatalf("liveness while gated: status = %d, want %d", rec.Code, http.StatusOK)
	}

	rec := do(t, served, http.MethodGet, "/readyz", false)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("readiness while gated: status = %d, want %d", rec.Code, http.StatusServiceUnavailable)
	}
	var body struct {
		Ready    bool              `json:"ready"`
		Failures map[string]string `json:"failures"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("decode readiness: %v (%s)", err, rec.Body.String())
	}
	if body.Ready {
		t.Fatalf("readiness while gated: ready = true, want false")
	}
	if !strings.Contains(body.Failures["setup"], "owner setup") {
		t.Fatalf("readiness while gated: failures = %v, want the setup check", body.Failures)
	}

	g.publish()
	if rec := do(t, served, http.MethodGet, "/readyz", false); rec.Code != http.StatusOK {
		t.Fatalf("readiness once operations serve: status = %d, want %d (%s)", rec.Code, http.StatusOK, rec.Body.String())
	}
}

// fakeOperations stands in for the startup work and counts how often it runs.
type fakeOperations struct {
	starts     atomic.Int32
	startFails atomic.Int32
	startErr   error
}

func (f *fakeOperations) Start(context.Context) error {
	f.starts.Add(1)
	if f.startFails.Load() > 0 {
		f.startFails.Add(-1)
		return f.startErr
	}
	return nil
}

func TestActivateStartsOperationsWhenSetupCommits(t *testing.T) {
	// Nothing starts while the owner is missing, the setup page keeps answering
	// so the operator can finish, and the commit starts everything once.
	signal := governance.NewSetupSignal()
	ops := &fakeOperations{}
	served, hit, g := testServer(t)

	done := make(chan error, 1)
	go func() { done <- activate(context.Background(), testLog(), setUpRequired, signal.Done(), ops, g) }()

	if got := ops.starts.Load(); got != 0 {
		t.Fatalf("starts before the commit = %d, want 0", got)
	}
	if g.opened() {
		t.Fatalf("the gate is open before the commit")
	}
	if rec := do(t, served, http.MethodGet, authStatusPath, false); rec.Code != http.StatusOK {
		t.Fatalf("auth status while waiting: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if rec := do(t, served, http.MethodGet, "/api/system/bootstrap", true); rec.Code != http.StatusNotFound {
		t.Fatalf("operational API while waiting: status = %d, want %d", rec.Code, http.StatusNotFound)
	}

	signal.Complete()
	if err := <-done; err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got := ops.starts.Load(); got != 1 {
		t.Fatalf("starts after the commit = %d, want 1", got)
	}
	if rec := do(t, served, http.MethodGet, "/api/system/bootstrap", true); rec.Code != http.StatusOK {
		t.Fatalf("operational API after the commit: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := hit.count(); got != 1 {
		t.Fatalf("operational handlers after the commit = %d, want 1", got)
	}
}

func TestConcurrentSetupCommitsStartOperationsOnce(t *testing.T) {
	// Two setup transactions can't both commit, but the signal has to hold even
	// if callers race: one set of workers, one open gate.
	signal := governance.NewSetupSignal()
	ops := &fakeOperations{}
	_, _, g := testServer(t)

	done := make(chan error, 1)
	go func() { done <- activate(context.Background(), testLog(), setUpRequired, signal.Done(), ops, g) }()

	var completing sync.WaitGroup
	for range 8 {
		completing.Go(signal.Complete)
	}
	completing.Wait()
	signal.Complete()

	if err := <-done; err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got := ops.starts.Load(); got != 1 {
		t.Fatalf("starts = %d, want 1", got)
	}
}

func TestCancelledBeforeSetupStartsNothing(t *testing.T) {
	signal := governance.NewSetupSignal()
	ops := &fakeOperations{}
	_, _, g := testServer(t)
	ctx, cancel := context.WithCancel(context.Background())

	done := make(chan error, 1)
	go func() { done <- activate(ctx, testLog(), setUpRequired, signal.Done(), ops, g) }()
	cancel()

	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("activate = %v, want context.Canceled", err)
	}
	if got := ops.starts.Load(); got != 0 {
		t.Fatalf("starts after cancellation = %d, want 0", got)
	}
	if g.opened() {
		t.Fatalf("the gate opened on a cancelled activation")
	}
}

func TestCompletedSetupStartsWithoutWaiting(t *testing.T) {
	// The restart after a completed setup: durable state says no owner is
	// missing, so the process must not wait for a signal this run can never
	// send.
	signal := governance.NewSetupSignal() // never completed, as on a restart
	ops := &fakeOperations{}
	served, hit, g := testServer(t)

	if err := activate(context.Background(), testLog(), setUpDone, signal.Done(), ops, g); err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got := ops.starts.Load(); got != 1 {
		t.Fatalf("starts = %d, want 1", got)
	}
	if !g.opened() {
		t.Fatalf("the gate is shut with setup already complete")
	}
	if rec := do(t, served, http.MethodGet, "/api/system/bootstrap", true); rec.Code != http.StatusOK {
		t.Fatalf("operational API after a restart: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := hit.count(); got != 1 {
		t.Fatalf("operational handlers = %d, want 1", got)
	}
}

// flakyLookup fails a set number of reads before answering, as a database that
// is briefly unreachable does.
type flakyLookup struct {
	failures atomic.Int32
	required bool
	reads    atomic.Int32
}

// newFlakyLookup fails failures reads before answering required.
func newFlakyLookup(failures int32, required bool) *flakyLookup {
	l := &flakyLookup{required: required}
	l.failures.Store(failures)
	return l
}

func (f *flakyLookup) lookup(context.Context) (bool, error) {
	f.reads.Add(1)
	if f.failures.Load() > 0 {
		f.failures.Add(-1)
		return false, errors.New("connection refused")
	}
	return f.required, nil
}

func TestUnreadableSetupStateIsRetried(t *testing.T) {
	// A database that is briefly unavailable must not hold an instance shut
	// until someone restarts it: setup state that can't be read is retried, and
	// readiness reports the failure meanwhile.
	lookup := newFlakyLookup(2, false)
	ops := &fakeOperations{}
	served, hit, g := testServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- activate(ctx, testLog(), lookup.lookup, nil, ops, g) }()

	// While the read fails, nothing starts and readiness names the failure.
	if got := ops.starts.Load(); got != 0 {
		t.Fatalf("starts while setup state is unreadable = %d, want 0", got)
	}
	for range 100 {
		if strings.Contains(readyzBody(t, served), stageSetupRead) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	body := readyzBody(t, served)
	if !strings.Contains(body, stageSetupRead) {
		t.Fatalf("readiness while setup state is unreadable = %q, want %q", body, stageSetupRead)
	}
	if strings.Contains(body, "connection refused") {
		t.Fatalf("readiness = %q, leaked the database's own error", body)
	}

	if err := <-done; err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got := ops.starts.Load(); got != 1 {
		t.Fatalf("starts after the read recovered = %d, want 1", got)
	}
	if got := lookup.reads.Load(); got < 3 {
		t.Fatalf("reads = %d, want the failed read retried", got)
	}
	if rec := do(t, served, http.MethodGet, "/api/system/bootstrap", true); rec.Code != http.StatusOK {
		t.Fatalf("operational API after the read recovered: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := hit.count(); got != 1 {
		t.Fatalf("operational handlers after the read recovered = %d, want 1", got)
	}
}

func TestUnreadableSetupStateWaitsForTheCommit(t *testing.T) {
	// When the read keeps failing, a setup that commits in this process is
	// still enough: the owner exists, so operations may start.
	lookup := newFlakyLookup(1000, true)
	ops := &fakeOperations{}
	_, _, g := testServer(t)
	signal := governance.NewSetupSignal()

	done := make(chan error, 1)
	go func() { done <- activate(context.Background(), testLog(), lookup.lookup, signal.Done(), ops, g) }()

	time.Sleep(50 * time.Millisecond)
	if got := ops.starts.Load(); got != 0 {
		t.Fatalf("starts while setup state is unreadable = %d, want 0", got)
	}
	signal.Complete()
	if err := <-done; err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got := ops.starts.Load(); got != 1 {
		t.Fatalf("starts after the commit = %d, want 1", got)
	}
}

func readyzBody(t *testing.T, served http.Handler) string {
	t.Helper()
	return do(t, served, http.MethodGet, "/readyz", false).Body.String()
}

func TestOperationsStartIsRetried(t *testing.T) {
	// connectors.Module.Start returns an error only for the read of accepted
	// connectors, before anything launches, so a failed Start leaves nothing
	// running and the next attempt is safe. Without that retry a transient read
	// error took the process down.
	ops := &fakeOperations{startErr: errors.New("connection refused")}
	ops.startFails.Store(2)
	served, hit, g := testServer(t)
	signal := governance.NewSetupSignal()
	signal.Complete()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- activate(ctx, testLog(), setUpDone, signal.Done(), ops, g) }()

	if err := <-done; err != nil {
		t.Fatalf("activate: %v", err)
	}
	if got := ops.starts.Load(); got != 3 {
		t.Fatalf("start calls = %d, want the two failures retried", got)
	}
	if !g.opened() {
		t.Fatalf("the gate is shut after a retried start")
	}
	if rec := do(t, served, http.MethodGet, "/api/system/bootstrap", true); rec.Code != http.StatusOK {
		t.Fatalf("operational API after a retried start: status = %d, want %d", rec.Code, http.StatusOK)
	}
	if got := hit.count(); got != 1 {
		t.Fatalf("operational handlers = %d, want 1: one surface, not one per attempt", got)
	}
}

func TestReadinessNamesTheStageWithoutTheRawError(t *testing.T) {
	// Readiness answers whoever can reach the port, so it names the stage that
	// failed and keeps the database's own error text in the log.
	ops := &fakeOperations{startErr: errors.New("pq: password authentication failed for user archie")}
	ops.startFails.Store(1000)
	served, _, g := testServer(t)
	signal := governance.NewSetupSignal()
	signal.Complete()
	done := make(chan error, 1)
	go func() { done <- activate(context.Background(), testLog(), setUpDone, signal.Done(), ops, g) }()

	for range 200 {
		if strings.Contains(readyzBody(t, served), "starting operations failed") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	body := readyzBody(t, served)
	if !strings.Contains(body, "starting operations failed") {
		t.Fatalf("readiness = %q, want it to name the stage", body)
	}
	for _, leak := range []string{"pq:", "password", "user archie", "connection refused"} {
		if strings.Contains(body, leak) {
			t.Fatalf("readiness = %q, leaked %q", body, leak)
		}
	}
	if g.opened() {
		t.Fatalf("the gate opened while a startup stage fails")
	}
}
