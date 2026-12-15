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

// Idle behaviour. A worker that finds nothing parks on the wake the store sends
// after a commit that makes a run claimable, so an idle pool claims nothing. A
// single sweep waits until a parked run's wake_at or a lapsed lease is due, and
// wakes the pool then: an engine with no work runs one due query per fallback.
const (
	// idleFallback is how long the sweep waits when nothing is due. It covers a
	// run that became claimable in a way no in-process poke announced.
	idleFallback = 120 * time.Second
	// dueRetry is how soon the sweep looks again when a run is due but nothing
	// claimed it, which happens while another run holds its repository.
	dueRetry = time.Second
)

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

// wake is the engine's work signal. A poke closes the channel every parked
// worker waits on and replaces it, so one run becoming claimable starts the
// whole pool: a burst is taken by several workers at once, and a run claimed
// while others are parked wakes them again when the next one arrives.
type wake struct {
	mu      sync.Mutex
	changed chan struct{}
	// redue is told a run parked with a wake_at, so the sweep recomputes its
	// deadline instead of waiting out the fallback.
	redue chan struct{}
}

func newWake() *wake {
	return &wake{changed: make(chan struct{}), redue: make(chan struct{}, 1)}
}

// Wake starts the pool now, for a process that learned of new work from
// outside this one. A wake says "look now": the claim query decides what there
// is to run.
func (e *Engine) Wake() { e.wake.poke() }

// poke wakes every parked worker.
func (w *wake) poke() {
	w.mu.Lock()
	defer w.mu.Unlock()
	close(w.changed)
	w.changed = make(chan struct{})
}

// wait blocks until the pool is poked. The channel is taken under the lock so a
// poke between a claim and this call is not missed.
func (w *wake) wait() <-chan struct{} {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.changed
}

// reschedule tells the sweep a run parked until a time.
func (w *wake) reschedule() {
	select {
	case w.redue <- struct{}{}:
	default:
	}
}

// sweepDue wakes the pool when a run is due and nothing announced it: a parked
// run whose wake_at has arrived, or a run whose lease lapsed. It claims nothing
// itself, so an idle engine runs no claim between due times.
func (e *Engine) sweepDue(ctx context.Context) {
	if e.db == nil {
		// A test engine runs its workers against fakes; there is no due time to
		// read and nothing to wake.
		return
	}
	for {
		d, ok, err := e.db.NextDue(ctx)
		poke, wait := dueAction(d, ok, err)
		if poke {
			e.wake.poke()
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		case <-e.wake.redue:
			timer.Stop()
		}
	}
}

// dueAction is what the sweep does next: whether to wake the pool, and how long
// to wait before looking again. A run that is due but was not claimed is looked
// at again after dueRetry, which is the case where another run holds its
// repository.
func dueAction(due time.Duration, ok bool, err error) (poke bool, wait time.Duration) {
	switch {
	case err != nil:
		return false, dueRetry
	case !ok:
		return false, idleFallback
	case due <= 0:
		return true, dueRetry
	case due < idleFallback:
		return false, due
	default:
		return false, idleFallback
	}
}
