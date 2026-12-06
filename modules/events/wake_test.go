package events

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/archie-platform/archie-core/modules/connectors"
	"github.com/archie-platform/archie-core/modules/events/internal/store"
)

// listedSources lists the sources a test sets, in place of the store.
type listedSources struct{ byID map[uuid.UUID]store.Source }

func (f listedSources) Sources(context.Context, string) ([]store.Source, error) {
	out := make([]store.Source, 0, len(f.byID))
	for _, s := range f.byID {
		out = append(out, s)
	}
	return out, nil
}

// fakeConn is a listening connector that blocks until its context ends, so a
// test can see exactly when a listener started and stopped.
type fakeConn struct {
	listens bool
	mu      sync.Mutex
	started int
}

func (c *fakeConn) Parse(context.Context, []byte, map[string]string) ([]connectors.Event, error) {
	return nil, nil
}

func (c *fakeConn) Listens() bool { return c.listens }

func (c *fakeConn) Listen(ctx context.Context, _ string, _ func([]connectors.Event, string) error) error {
	c.mu.Lock()
	c.started++
	c.mu.Unlock()
	<-ctx.Done()
	return ctx.Err()
}

func (c *fakeConn) starts() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.started
}

type fakeConnectors struct{ byName map[string]Connector }

func (f fakeConnectors) Get(_ context.Context, name string) (Connector, bool) {
	c, ok := f.byName[name]
	return c, ok
}

func (f fakeConnectors) Capabilities(context.Context, string) (connectors.Capabilities, bool, error) {
	return connectors.Capabilities{}, false, nil
}

func testModule(sources listedSources, conns fakeConnectors) *Module {
	return &Module{
		orgID:        "default",
		log:          slog.New(slog.DiscardHandler),
		sourceLister: sources,
		connectors:   conns,
		dispatchWake: make(chan struct{}, 1),
		listenerWake: make(chan struct{}, 1),
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestCheckListenersReconcilesOnChange guards the listener lifecycle #139
// replaces polling with: a listening source gets one listener, a repeat check
// starts no second, a deleted source's listener stops, and a connector change
// restarts it, never two at once.
func TestCheckListenersReconcilesOnChange(t *testing.T) {
	srcA := uuid.New()
	tg := &fakeConn{listens: true}
	tg2 := &fakeConn{listens: true}
	sources := listedSources{byID: map[uuid.UUID]store.Source{
		srcA: {ID: srcA, OrgID: "default", Connector: "tg"},
	}}
	conns := fakeConnectors{byName: map[string]Connector{"tg": tg, "tg2": tg2}}
	m := testModule(sources, conns)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	listening := map[uuid.UUID]*listener{}
	check := func() { m.checkListeners(ctx, &wg, listening) }

	check()
	if len(listening) != 1 {
		t.Fatalf("after first check: %d listeners", len(listening))
	}
	waitFor(t, "listener start", func() bool { return tg.starts() == 1 })
	check()
	if tg.starts() != 1 {
		t.Fatalf("a repeat check started a second listener: %d starts", tg.starts())
	}

	// Delete the source: its listener is cancelled and, once exited, gone.
	delete(sources.byID, srcA)
	check()
	l := listening[srcA]
	if l == nil {
		t.Fatal("stopped listener left the map before exiting")
	}
	waitFor(t, "listener exit", l.exited)
	check()
	if _, ok := listening[srcA]; ok {
		t.Fatal("exited listener not removed")
	}
	if tg.starts() != 1 {
		t.Fatalf("a deleted source's listener restarted: %d starts", tg.starts())
	}

	// Re-add the source on tg: its listener starts again.
	sources.byID[srcA] = store.Source{ID: srcA, OrgID: "default", Connector: "tg"}
	check()
	waitFor(t, "listener restart", func() bool { return tg.starts() == 2 })

	// Change the connector: the old listener stops and the new one starts,
	// never both running.
	sources.byID[srcA] = store.Source{ID: srcA, OrgID: "default", Connector: "tg2"}
	check()
	waitFor(t, "old listener exit", listening[srcA].exited)
	check()
	waitFor(t, "new listener start", func() bool { return tg2.starts() == 1 })
	if tg.starts() != 2 {
		t.Fatalf("tg started %d times, want 2 (initial and re-add)", tg.starts())
	}
	if listening[srcA].src.Connector != "tg2" {
		t.Fatalf("listener still on %q, want tg2", listening[srcA].src.Connector)
	}
	cancel()
	wg.Wait()
}

// TestSaveWakesTheDispatcherOncePerNewEvent guards that storing a new event
// signals the dispatch loop in-process, and a duplicate does not. A batch that
// breaks part way leaves what it stored before the failure, so it wakes too.
func TestSaveWakesTheDispatcherOncePerNewEvent(t *testing.T) {
	src := store.Source{ID: uuid.New(), OrgID: "default", Connector: "tg"}
	tests := []struct {
		name     string
		inserter eventInserter
		parsed   []connectors.Event
		wantErr  bool
		wantWake bool
	}{
		{
			name:     "a new event wakes the dispatcher",
			inserter: &onceInserter{stored: map[string]bool{}},
			parsed:   []connectors.Event{{Type: "message", SourceEventID: "evt-1"}},
			wantWake: true,
		},
		{
			name:     "a duplicate wakes nothing",
			inserter: &onceInserter{stored: map[string]bool{"evt-1": true}},
			parsed:   []connectors.Event{{Type: "message", SourceEventID: "evt-1"}},
		},
		{
			name:     "a batch that fails part way wakes for what it stored",
			inserter: breakingInserter{},
			parsed: []connectors.Event{
				{Type: "message", SourceEventID: "evt-1"},
				{Type: "message", SourceEventID: "evt-2"},
			},
			wantErr:  true,
			wantWake: true,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := testModule(listedSources{}, fakeConnectors{})
			m.inserter = tt.inserter
			m.deliveries = noEcho{}
			if _, _, err := m.save(t.Context(), admission{src: src}, tt.parsed, nil, arrival{}); (err != nil) != tt.wantErr {
				t.Fatalf("save error = %v, want error %v", err, tt.wantErr)
			}
			select {
			case <-m.dispatchWake:
				if !tt.wantWake {
					t.Fatal("woke the dispatcher")
				}
			case <-time.After(50 * time.Millisecond):
				if tt.wantWake {
					t.Fatal("no dispatch wake")
				}
			}
		})
	}
}

// breakingInserter stores one event and fails the next, as a batch that breaks
// part way through save does.
type breakingInserter struct{}

func (breakingInserter) Insert(_ context.Context, e store.Event) (bool, error) {
	if e.SourceEventID == "evt-2" {
		return false, errors.New("store failed")
	}
	return true, nil
}

// TestStoppedListenerWakesTheCheck guards that a listener whose stream ended
// wakes the listener check, so a cancelled listener is replaced at once instead
// of at the fallback.
func TestStoppedListenerWakesTheCheck(t *testing.T) {
	src := uuid.New()
	conn := &fakeConn{listens: true}
	sources := listedSources{byID: map[uuid.UUID]store.Source{
		src: {ID: src, OrgID: "default", Connector: "tg"},
	}}
	m := testModule(sources, fakeConnectors{byName: map[string]Connector{"tg": conn}})

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var wg sync.WaitGroup
	listening := map[uuid.UUID]*listener{}
	m.checkListeners(ctx, &wg, listening)
	waitFor(t, "listener start", func() bool { return conn.starts() == 1 })

	listening[src].cancel()
	waitFor(t, "listener exit", listening[src].exited)
	select {
	case <-m.listenerWake:
	case <-time.After(2 * time.Second):
		t.Fatal("no wake after the listener stopped")
	}
	cancel()
	wg.Wait()
}

// TestWakeSignalsDoNotBlock guards that a wake on a channel nobody drains yet
// never blocks the writer, so intake and the API stay fast under load.
func TestWakeSignalsDoNotBlock(t *testing.T) {
	m := testModule(listedSources{}, fakeConnectors{})
	m.wakeDispatch()
	m.wakeDispatch()
	m.wakeListeners()
	m.wakeListeners()
	if len(m.dispatchWake) != 1 || len(m.listenerWake) != 1 {
		t.Fatalf("wake channels = %d/%d, want a single pending signal each", len(m.dispatchWake), len(m.listenerWake))
	}
}
