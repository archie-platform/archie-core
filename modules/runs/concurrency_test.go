package runs

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"
)

// storedLimit is a settings module whose run concurrency a test changes.
type storedLimit struct{ n atomic.Int64 }

func (s *storedLimit) RunConcurrency(context.Context) (int, error) { return int(s.n.Load()), nil }

// TestLoweredRunLimitLetsRunsInFlightFinish guards that lowering the limit
// while runs are underway waits for one of them to end rather than stopping it.
func TestLoweredRunLimitLetsRunsInFlightFinish(t *testing.T) {
	ctx := t.Context()
	g := newGate(2)
	for range 2 {
		if !g.take(ctx) {
			t.Fatal("the gate refused a slot under a limit of two")
		}
	}
	g.set(1)
	admitted := make(chan bool, 1)
	go func() { admitted <- g.take(ctx) }()
	if admittedWithin(admitted, 50*time.Millisecond) {
		t.Fatal("the gate admitted a run while two runs in flight filled a limit of one")
	}
	// One run ends; the other still fills the limit of one.
	g.release()
	if admittedWithin(admitted, 50*time.Millisecond) {
		t.Fatal("the gate admitted a run while one run in flight filled a limit of one")
	}
	// Both runs in flight have finished.
	g.release()
	if !admittedWithin(admitted, 2*time.Second) {
		t.Fatal("the gate did not admit a run once the runs in flight had ended")
	}
}

// admittedWithin reports whether a gate take reached the caller within d.
func admittedWithin(admitted <-chan bool, d time.Duration) bool {
	select {
	case ok := <-admitted:
		return ok
	case <-time.After(d):
		return false
	}
}

// TestWorkAppliesStoredRunLimit guards that a changed setting reaches a running
// engine within one poll interval, and that Runner reports the limit in force.
func TestWorkAppliesStoredRunLimit(t *testing.T) {
	stored := &storedLimit{}
	stored.n.Store(2)
	e := newEngine(nil, &fakeWork{}, slog.New(slog.DiscardHandler), Options{PollInterval: 10 * time.Millisecond})
	e.UseConcurrency(stored)
	if got := e.Runner().Workers; got != 4 {
		t.Fatalf("before Work, Runner reported %d runs, want the boot default 4", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.Work(ctx)
	}()
	defer func() {
		cancel()
		<-done
	}()
	waitLimit(t, e, 2)
	stored.n.Store(7)
	waitLimit(t, e, 7)
}

// waitLimit waits for the engine to report n as its limit on concurrent runs.
func waitLimit(t *testing.T, e *Engine, n int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if e.Runner().Workers == n {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("Runner still reports %d runs, want %d", e.Runner().Workers, n)
}

// TestSweepWaitsOnTheNextDueRun guards the engine's idle behaviour (#138): a
// pool with no work must not claim on a timer, so it parks on the store's wake
// and a single sweeper decides when a parked run's wake_at or a lapsed lease is
// worth waking it for. Claiming on a timer is what made an idle process issue
// 64 claims a second.
func TestSweepWaitsOnTheNextDueRun(t *testing.T) {
	tests := []struct {
		name   string
		due    time.Duration
		ok     bool
		err    error
		poke   bool
		within time.Duration
	}{
		{name: "nothing parked, so wait the fallback", ok: false, within: idleFallback},
		{name: "a run parked ten seconds out", due: 10 * time.Second, ok: true, within: 10 * time.Second},
		{name: "a park further off than the fallback", due: time.Hour, ok: true, within: idleFallback},
		{name: "a run already due wakes the pool", due: -time.Second, ok: true, poke: true, within: dueRetry},
		{name: "a due run nothing claimed is looked at again", due: 0, ok: true, poke: true, within: dueRetry},
		{name: "a failed read retries before the fallback", err: errors.New("the database is down"), within: dueRetry},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			poke, wait := dueAction(tt.due, tt.ok, tt.err)
			if poke != tt.poke {
				t.Errorf("poke = %v, want %v", poke, tt.poke)
			}
			if wait != tt.within {
				t.Errorf("wait = %v, want %v", wait, tt.within)
			}
		})
	}
}
