package script

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func testLimits() Limits {
	return Limits{
		CallTimeout:  300 * time.Millisecond,
		MaxCallStack: 64,
		MaxInput:     1024,
		MaxOutput:    1024,
		HeapLimit:    8 << 20,
	}
}

// TestCallsAreBounded guards the engine's resource limits: an infinite loop
// and a catastrophic regex both stop at the deadline, unbounded recursion stops
// with ErrCallStack, and input/output size caps are enforced.
func TestCallsAreBounded(t *testing.T) {
	tests := []struct {
		name    string
		source  string
		input   string
		wantErr error
	}{
		{name: "an infinite loop hits the deadline", source: `function f() { while (true) {} }`, input: `null`, wantErr: ErrTimeout},
		{
			name:   "a catastrophic regular expression hits the call timeout",
			source: `function f() { return /^(a+)+$/.test("a".repeat(40) + "b"); }`, input: `null`, wantErr: ErrTimeout,
		},
		{name: "unbounded recursion is a catchable error", source: `function f() { return f(); }`, input: `null`, wantErr: ErrCallStack},
		{name: "an input over the cap is refused", source: `function f(x) { return x; }`, input: `"` + strings.Repeat("x", 2048) + `"`, wantErr: ErrTooLarge},
		{name: "an output over the cap is refused", source: `function f() { return "x".repeat(4096); }`, input: `null`, wantErr: ErrTooLarge},
		{name: "a missing handler is named", source: `function g() {}`, input: `null`, wantErr: ErrNoHandler},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rt, err := New(testLimits()).Load(t.Context(), "pkg.ts", tt.source)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = rt.Close() })
			start := time.Now()
			_, err = rt.Call(t.Context(), "f", []byte(tt.input))
			if err == nil {
				t.Fatal("call succeeded")
			}
			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}
			if took := time.Since(start); took > 3*time.Second {
				t.Fatalf("call took %v", took)
			}
		})
	}
}

// TestHeapLimitStopsRunawayAllocation guards the guest heap bound per runtime:
// a runaway allocator is stopped inside its QuickJS sandbox with ErrHeapLimit.
func TestHeapLimitStopsRunawayAllocation(t *testing.T) {
	limits := testLimits()
	limits.CallTimeout = 20 * time.Second
	limits.HeapLimit = 4 << 20
	engine := New(limits)
	rt, err := engine.Load(t.Context(), "pkg.ts", `function f() { const keep = []; while (true) { keep.push("x".repeat(1 << 16) + keep.length); } }`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if _, err := rt.Call(t.Context(), "f", []byte(`null`)); !errors.Is(err, ErrHeapLimit) {
		t.Fatalf("error = %v, want %v", err, ErrHeapLimit)
	}
}

// TestRuntimesDoNotShareState guards one runtime per package: a global one
// package sets is not visible to another.
func TestRuntimesDoNotShareState(t *testing.T) {
	engine := New(testLimits())
	a, err := engine.Load(t.Context(), "a.ts", `globalThis.secret = "a"; function f() { return globalThis.secret; }`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = a.Close() })
	b, err := engine.Load(t.Context(), "b.ts", `function f() { return typeof globalThis.secret; }`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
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
	rt, err := New(testLimits()).Load(t.Context(), "pkg.ts", `function f() { return wait(); }`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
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
	rt, err := New(testLimits()).Load(t.Context(), "pkg.ts", `function f(x: {n: number}): number { return x.n + 1; }`)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close() })
	if got, err := rt.Call(t.Context(), "f", []byte(`{"n":41}`)); err != nil || string(got) != `42` {
		t.Fatalf("result = %s, %v", got, err)
	}
}
