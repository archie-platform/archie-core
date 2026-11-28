// Package health serves liveness, startup, and readiness. Each module
// registers the check that says whether it can do its work.
package health

import (
	"context"
	json "encoding/json/v2"
	"net/http"
	"sort"
	"sync"
	"time"
)

// Check reports whether one part of the binary is ready.
type Check func(context.Context) error

// Registry holds the named startup and readiness checks.
type Registry struct {
	mu      sync.RWMutex
	checks  map[string]Check
	startup map[string]Check
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{
		checks:  map[string]Check{},
		startup: map[string]Check{},
	}
}

// Register adds or replaces the readiness check for name.
func (r *Registry) Register(name string, check Check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.checks[name] = check
}

// RegisterStartup adds or replaces the startup check for name. Startup checks
// run on /startupz independently of operational readiness checks such as owner
// setup.
func (r *Registry) RegisterStartup(name string, check Check) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.startup[name] = check
}

// Routes adds /healthz, /startupz, and /readyz to mux.
func (r *Registry) Routes(mux *http.ServeMux) {
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("GET /startupz", func(w http.ResponseWriter, req *http.Request) {
		writeProbe(w, req, r.StartupResults)
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, req *http.Request) {
		writeProbe(w, req, r.Results)
	})
}

// Result is the outcome of one check; Error is empty when it passed.
type Result struct {
	Name  string `json:"name"`
	Error string `json:"error,omitzero"`
}

// Results runs every readiness check and returns the outcomes in name order. A
// failing check does not stop the others.
func (r *Registry) Results(ctx context.Context) []Result {
	return r.run(ctx, false)
}

// StartupResults runs every startup check and returns the outcomes in name order.
func (r *Registry) StartupResults(ctx context.Context) []Result {
	return r.run(ctx, true)
}

func (r *Registry) run(ctx context.Context, startup bool) []Result {
	names := r.names(startup)
	out := make([]Result, 0, len(names))
	for _, name := range names {
		res := Result{Name: name}
		if err := r.check(name, startup)(ctx); err != nil {
			res.Error = err.Error()
		}
		out = append(out, res)
	}
	return out
}

func writeProbe(w http.ResponseWriter, req *http.Request, run func(context.Context) []Result) {
	ctx, cancel := context.WithTimeout(req.Context(), 5*time.Second)
	defer cancel()

	failures := map[string]string{}
	for _, res := range run(ctx) {
		if res.Error != "" {
			failures[res.Name] = res.Error
		}
	}
	w.Header().Set("Content-Type", "application/json")
	if len(failures) > 0 {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.MarshalWrite(w, map[string]any{"ready": len(failures) == 0, "failures": failures})
}

func (r *Registry) names(startup bool) []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	src := r.checks
	if startup {
		src = r.startup
	}
	names := make([]string, 0, len(src))
	for name := range src {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func (r *Registry) check(name string, startup bool) Check {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if startup {
		return r.startup[name]
	}
	return r.checks[name]
}
