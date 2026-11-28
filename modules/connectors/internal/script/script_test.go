package script

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

func testLimits() Limits {
	return Limits{
		CallTimeout: 300 * time.Millisecond, MatchTimeout: 50 * time.Millisecond,
		MaxCallStack: 64, MaxInput: 1024, MaxOutput: 1024,
	}
}

// TestCallsAreBounded guards the engine's promise that core, not the package,
// stops a runaway call: sobek has no memory limit and its regular expressions
// ignore Interrupt, so each bound is core's and each case here hangs or
// crashes the process when its bound is missing.
func TestCallsAreBounded(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		input   string
		wantErr error
		wantIn  string
	}{
		{name: "an infinite loop hits the deadline", source: `function f() { while (true) {} }`, input: `null`, wantErr: ErrTimeout},
		{
			name:   "a catastrophic regular expression hits the match timeout",
			source: `function f() { return /^(a+)+$/.test("a".repeat(40) + "b"); }`, input: `null`, wantIn: "timeout",
		},
		{name: "unbounded recursion is a catchable error", source: `function f() { return f(); }`, input: `null`, wantErr: ErrCallStack},
		{name: "an input over the cap is refused", source: `function f(x) { return x; }`, input: `"` + strings.Repeat("x", 2048) + `"`, wantErr: ErrTooLarge},
		{name: "an output over the cap is refused", source: `function f() { return "x".repeat(4096); }`, input: `null`, wantErr: ErrTooLarge},
		{name: "a missing handler is named", source: `function g() {}`, input: `null`, wantErr: ErrNoHandler},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt, err := New(testLimits()).Load(context.Background(), "pkg.ts", tt.source)
			if err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			_, err = rt.Call(t.Context(), "f", []byte(tt.input))
			if err == nil {
				t.Fatal("call succeeded")
			}
			if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if tt.wantIn != "" && !strings.Contains(strings.ToLower(err.Error()), tt.wantIn) {
				t.Fatalf("error = %v, want it to mention %q", err, tt.wantIn)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("call took %v", took)
			}
		})
	}
}

// TestHeapWatchdogInterruptsCallsInFlight guards the memory bound sobek lacks:
// a call that allocates without end is stopped when the process heap passes
// its limit, and reports why.
func TestHeapWatchdogInterruptsCallsInFlight(t *testing.T) {
	limits := testLimits()
	limits.CallTimeout = 20 * time.Second
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	limits.HeapLimit = m.HeapAlloc + 64<<20
	engine := New(limits)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go engine.Watch(ctx, 5*time.Millisecond)
	rt, err := engine.Load(context.Background(), "pkg.ts", `function f() { const keep = []; while (true) { keep.push("x".repeat(1 << 20) + keep.length); } }`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := rt.Call(ctx, "f", []byte(`null`)); !errors.Is(err, ErrHeapLimit) {
		t.Fatalf("error = %v, want %v", err, ErrHeapLimit)
	}
}

// TestRuntimesDoNotShareState guards one runtime per package: a global one
// package sets is not visible to another.
func TestRuntimesDoNotShareState(t *testing.T) {
	engine := New(testLimits())
	a, err := engine.Load(context.Background(), "a.ts", `globalThis.secret = "a"; function f() { return globalThis.secret; }`)
	if err != nil {
		t.Fatal(err)
	}
	b, err := engine.Load(context.Background(), "b.ts", `function f() { return typeof globalThis.secret; }`)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := b.Call(t.Context(), "f", []byte(`null`)); err != nil || string(got) != `"undefined"` {
		t.Fatalf("package b saw %s, %v", got, err)
	}
	if got, err := a.Call(t.Context(), "f", []byte(`null`)); err != nil || string(got) != `"a"` {
		t.Fatalf("package a read %s, %v", got, err)
	}
}

// TestBlockingHostFunctionStopsAtTheDeadline guards that a host function that
// waits, as fetch does, ends with the call that made it.
func TestBlockingHostFunctionStopsAtTheDeadline(t *testing.T) {
	rt, err := New(testLimits()).Load(context.Background(), "pkg.ts", `function f() { return wait(); }`)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.Bind("wait", func(ctx context.Context, _ []any) (any, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if _, err := rt.Call(t.Context(), "f", []byte(`null`)); err == nil {
		t.Fatal("call succeeded")
	}
	if took := time.Since(start); took > 3*time.Second {
		t.Fatalf("call took %v", took)
	}
}

// TestTypeScriptRuns checks the source is stripped of its types in-process.
func TestTypeScriptRuns(t *testing.T) {
	rt, err := New(testLimits()).Load(context.Background(), "pkg.ts", `function f(x: {n: number}): number { return x.n + 1; }`)
	if err != nil {
		t.Fatal(err)
	}
	if got, err := rt.Call(t.Context(), "f", []byte(`{"n":41}`)); err != nil || string(got) != `42` {
		t.Fatalf("result = %s, %v", got, err)
	}
}
