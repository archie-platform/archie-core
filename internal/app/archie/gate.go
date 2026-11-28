package archie

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/archie-platform/archie-core/internal/platform/health"
	"github.com/archie-platform/archie-core/internal/platform/httpjson"
)

// The two account operations the setup page calls. Every other /api/ route
// needs an instance that already has an owner.
const (
	authStatusPath   = "/api/auth/status"
	setUpAccountPath = "/api/auth/setup"
)

// What stopped operations from starting. Readiness reports the stage; the error
// text stays in the log, since it can name hosts, roles and tables.
const (
	stageSetupRead    = "cannot read whether owner setup is required"
	stageStartup      = "starting operations failed"
	stageMigrate      = "migrating the database failed"
	stageSchemaVerify = "verifying the database schema failed"
)

// How long a failed boot step waits before it runs again. The delay doubles up
// to a ceiling.
const (
	startupRetryMin = 100 * time.Millisecond
	startupRetryMax = 5 * time.Second
)

// gate is the surface the binary serves. Until the owner setup transaction has
// committed it answers only what the setup page needs, and it refuses every
// operational route before the handler runs, whatever credential the request
// carries. Once the operations are running it passes every request to them.
type gate struct {
	ops   http.Handler
	setup http.Handler

	mu      sync.RWMutex
	open    bool
	problem string
}

// newGate returns a closed gate over the operational handler.
func newGate(ops http.Handler) *gate {
	return &gate{ops: ops, setup: setupSurface(ops)}
}

func (g *gate) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	next := g.setup
	if g.opened() {
		next = g.ops
	}
	next.ServeHTTP(w, r)
}

// publish opens the gate. It is called once, after everything operations need
// has started, so a half-wired API is never served.
func (g *gate) publish() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.open = true
	g.problem = ""
}

func (g *gate) opened() bool {
	g.mu.RLock()
	defer g.mu.RUnlock()
	return g.open
}

// stall records the stage that kept the gate closed, so readiness names it rather
// than only the missing owner. An empty stage clears it.
func (g *gate) stall(stage string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.problem = stage
}

// check is the readiness check for the gate. An instance still waiting for its
// owner is alive but has nothing ready to serve, and that is not a crash.
func (g *gate) check(context.Context) error {
	g.mu.RLock()
	defer g.mu.RUnlock()
	switch {
	case g.open:
		return nil
	case g.problem != "":
		return errors.New(g.problem)
	}
	return errors.New("owner setup is incomplete")
}

// serveSurface returns what the binary serves: the health probes throughout,
// and the gate for everything else.
func serveSurface(checks *health.Registry, g *gate) *http.ServeMux {
	checks.Register("setup", g.check)
	mux := http.NewServeMux()
	checks.Routes(mux)
	mux.Handle("/", g)
	return mux
}

// setupSurface answers the routes the setup page needs and refuses the rest.
func setupSurface(ops http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !setupRequest(r) {
			httpjson.Error(w, http.StatusNotFound, "not found")
			return
		}
		ops.ServeHTTP(w, r)
	})
}

// setupRequest is the whole routing decision while the gate is closed: the two
// account operations the dashboard's setup page calls. Nothing else passes, so
// a setup route called with the wrong method never reaches a handler.
func setupRequest(r *http.Request) bool {
	switch r.URL.Path {
	case setUpAccountPath:
		return r.Method == http.MethodPost
	case authStatusPath:
		return r.Method == http.MethodGet || r.Method == http.MethodHead
	}
	return false
}

// setupLookup reads whether owner setup is still required. Durable state is the
// only source: nothing a request carries can answer it.
type setupLookup func(context.Context) (bool, error)

// starter is what activation brings up: the operations Run wired. Start is safe
// to call again after it returns an error.
type starter interface {
	Start(context.Context) error
}

// activate waits for the owner setup transaction to commit, starts the
// operations, and then opens the gate. It runs on the process context: the setup
// request that triggered it has been answered by then.
func activate(ctx context.Context, log *slog.Logger, lookup setupLookup, done <-chan struct{}, ops starter, g *gate) error {
	required, err := waitForSetup(ctx, log, lookup, done, g)
	if err != nil {
		return err
	}
	if required {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := retryStartup(ctx, log, g.stall, stageStartup, ops.Start); err != nil {
		return err
	}
	g.publish()
	log.InfoContext(ctx, "owner setup is complete; serving operations")
	return nil
}

// waitForSetup answers whether owner setup is still required. A failed read
// cannot rule setup out, so it is retried rather than trusted.
func waitForSetup(ctx context.Context, log *slog.Logger, lookup setupLookup, done <-chan struct{}, g *gate) (bool, error) {
	for delay := startupRetryMin; ; delay = min(delay*2, startupRetryMax) {
		required, err := lookup(ctx)
		if err == nil {
			g.stall("")
			return required, nil
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		g.stall(stageSetupRead)
		log.WarnContext(ctx, "startup step failed; retrying", "stage", stageSetupRead, "err", err, "in", delay)
		select {
		case <-time.After(delay):
		case <-done:
			// A setup has committed in this process while the reads failed, so an
			// owner exists whatever the database can answer.
			g.stall("")
			return false, nil
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// retryStartup runs a boot step until it succeeds, passing the stage that
// failed to mark so readiness can report it. A boot step that reads the database
// must not turn a brief outage into a terminated process.
func retryStartup(ctx context.Context, log *slog.Logger, mark func(stage string), stage string, attempt func(context.Context) error) error {
	for delay := startupRetryMin; ; delay = min(delay*2, startupRetryMax) {
		err := attempt(ctx)
		if err == nil {
			mark("")
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		mark(stage)
		log.WarnContext(ctx, "startup step failed; retrying", "stage", stage, "err", err, "in", delay)
		select {
		case <-time.After(delay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}
