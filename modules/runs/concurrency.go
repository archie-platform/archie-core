package runs

import (
	"context"
	"sync"
	"time"
)

// MaxRunConcurrency is the most runs one engine executes at once, and the
// highest limit the settings accept. The engine starts this many workers and
// the gate decides how many of them may claim, so an operator raises and lowers
// the limit without the pool changing size.
const MaxRunConcurrency = 64

// RunConcurrencySettings is where the engine reads the operator's limit on
// concurrent runs.
type RunConcurrencySettings interface {
	// RunConcurrency is how many runs execute at once.
	RunConcurrency(ctx context.Context) (int, error)
}

// gate admits runs up to a limit that can change while the engine runs. A run
// holds its slot until it ends, so lowering the limit lets the runs in flight
// finish and holds new claims until enough of them have.
type gate struct {
	mu    sync.Mutex
	limit int
	inUse int
	// changed is closed and replaced whenever a slot frees or the limit moves,
	// which wakes every waiter to recheck the limit.
	changed chan struct{}
}

func newGate(limit int) *gate {
	return &gate{limit: limit, changed: make(chan struct{})}
}

// set changes the limit and wakes the workers waiting on a slot.
func (g *gate) set(limit int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if limit == g.limit {
		return
	}
	g.limit = limit
	g.wakeLocked()
}

// current is the limit a worker may claim under.
func (g *gate) current() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.limit
}

// take waits for a slot and reports false when ctx ends first. The caller
// returns the slot with release once the run ends.
func (g *gate) take(ctx context.Context) bool {
	for {
		g.mu.Lock()
		if g.inUse < g.limit {
			g.inUse++
			g.mu.Unlock()
			return true
		}
		changed := g.changed
		g.mu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		}
	}
}

// release returns a slot and wakes the waiting workers.
func (g *gate) release() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inUse--
	g.wakeLocked()
}

func (g *gate) wakeLocked() {
	close(g.changed)
	g.changed = make(chan struct{})
}

// watchConcurrency re-reads the operator's limit every poll interval, so a
// change applies within one interval without a restart.
func (e *Engine) watchConcurrency(ctx context.Context) {
	if e.conc == nil {
		return
	}
	for {
		n, err := e.conc.RunConcurrency(ctx)
		switch {
		case ctx.Err() != nil:
			return
		case err != nil:
			e.log.ErrorContext(ctx, "read run concurrency", "error", err)
		case n < 1 || n > MaxRunConcurrency:
			// A limit outside the accepted range stays unapplied, as a failed
			// read does: the last good limit keeps running.
			e.log.ErrorContext(ctx, "run concurrency out of range", "run_concurrency", n, "max", MaxRunConcurrency)
		default:
			e.gate.set(n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(e.opts.PollInterval):
		}
	}
}
