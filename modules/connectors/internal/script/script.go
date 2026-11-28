// Package script runs package scripts on sobek. The engine, not the package,
// enforces every bound: sobek has no memory limit and its regular expressions
// ignore Interrupt, so a call is stopped by a deadline, a stack cap, a match
// timeout and a heap watchdog that core owns. Each package gets its own runtime,
// and a runtime serves one call at a time.
package script

import (
	"context"
	"errors"
	"fmt"
	"runtime/metrics"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dlclark/regexp2/v2"
	"github.com/evanw/esbuild/pkg/api"
	"github.com/grafana/sobek"
)

// Why a call was stopped.
var (
	// ErrTimeout means the call passed its deadline.
	ErrTimeout = errors.New("script call timed out")
	// ErrHeapLimit means the process heap passed its bound while the call ran.
	ErrHeapLimit = errors.New("script call stopped: process heap passed its bound")
	// ErrCallStack means the script's calls nested past the stack cap.
	ErrCallStack = errors.New("script call stack too deep")
	// ErrTooLarge means an input or output passed its size cap.
	ErrTooLarge = errors.New("script value too large")
	// ErrNoHandler means the script defines no function by that name.
	ErrNoHandler = errors.New("script has no such handler")
)

// Limits are the bounds every call runs under.
type Limits struct {
	// CallTimeout is the deadline of one entry-point call.
	CallTimeout time.Duration
	// MatchTimeout bounds one regular expression match. It is process-wide.
	MatchTimeout time.Duration
	// MaxCallStack is the deepest call stack a script may build.
	MaxCallStack int
	// MaxInput and MaxOutput cap a call's JSON, in bytes.
	MaxInput, MaxOutput int
	// HeapLimit is the live heap, in bytes, above which calls in flight are
	// interrupted. Zero disables the watchdog.
	HeapLimit uint64
}

// DefaultLimits are the bounds a package runs under unless the host sets
// others.
var DefaultLimits = Limits{
	CallTimeout:  5 * time.Second,
	MatchTimeout: 100 * time.Millisecond,
	MaxCallStack: 256,
	MaxInput:     1 << 20,
	MaxOutput:    1 << 20,
}

// Engine loads package scripts and watches the heap their calls share.
type Engine struct {
	limits Limits
	mu     sync.Mutex
	flight map[*call]struct{}
}

// call is one call in flight, so the watchdog can interrupt it.
type call struct{ vm *sobek.Runtime }

// New returns an engine. It sets the process-wide regular expression match
// timeout, which must happen before any script compiles a pattern: without it
// one catastrophic pattern hangs its call for good.
func New(l Limits) *Engine {
	regexp2.DefaultMatchTimeout = l.MatchTimeout
	return &Engine{limits: l, flight: map[*call]struct{}{}}
}

// Watch interrupts every call in flight whenever the live heap passes the
// limit, until ctx ends. It can't tell which package allocated, so it stops
// them all and each call reports ErrHeapLimit.
func (e *Engine) Watch(ctx context.Context, every time.Duration) {
	if e.limits.HeapLimit == 0 {
		return
	}
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	tick := time.NewTicker(every)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			metrics.Read(sample)
			if sample[0].Value.Uint64() > e.limits.HeapLimit {
				e.interruptAll(ErrHeapLimit)
			}
		}
	}
}

func (e *Engine) interruptAll(cause error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for c := range e.flight {
		c.vm.Interrupt(cause)
	}
}

// Runtime is one package's script, loaded.
type Runtime struct {
	engine *Engine
	name   string
	// mu serialises calls: a sobek runtime isn't safe for concurrent use.
	mu sync.Mutex
	vm *sobek.Runtime
	// current is the context of the call that is running.
	current atomic.Pointer[context.Context]
}

// Load compiles a package's TypeScript or JavaScript source into a runtime of
// its own and runs its top level.
func (e *Engine) Load(ctx context.Context, name, source string) (*Runtime, error) {
	out := api.Transform(source, api.TransformOptions{Loader: api.LoaderTS, Target: api.ES2020, Sourcefile: name})
	if len(out.Errors) > 0 {
		return nil, fmt.Errorf("compile %s: %s", name, out.Errors[0].Text)
	}
	vm := sobek.New()
	vm.SetMaxCallStackSize(e.limits.MaxCallStack)
	r := &Runtime{engine: e, name: name, vm: vm}
	if _, err := r.run(ctx, func() (sobek.Value, error) { return vm.RunString(string(out.Code)) }); err != nil {
		return nil, fmt.Errorf("load %s: %w", name, err)
	}
	return r, nil
}

// Bind makes fn callable from the script as name, which may be dotted
// ("state.get") to place it on an object. fn gets the context of the call that
// is running, so a blocking host function stops at the same deadline.
func (r *Runtime) Bind(name string, fn func(ctx context.Context, args []any) (any, error)) error {
	parts := strings.Split(name, ".")
	holder := r.vm.GlobalObject()
	for _, part := range parts[:len(parts)-1] {
		next, ok := holder.Get(part).(*sobek.Object)
		if !ok {
			next = r.vm.NewObject()
			if err := holder.Set(part, next); err != nil {
				return err
			}
		}
		holder = next
	}
	return holder.Set(parts[len(parts)-1], func(call sobek.FunctionCall) sobek.Value {
		args := make([]any, len(call.Arguments))
		for i, a := range call.Arguments {
			args[i] = a.Export()
		}
		out, err := fn(*r.current.Load(), args)
		if err != nil {
			panic(r.vm.NewGoError(err))
		}
		return r.vm.ToValue(out)
	})
}

// Has reports whether the script defines a function named handler.
func (r *Runtime) Has(handler string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := sobek.AssertFunction(r.vm.Get(handler))
	return ok
}

// Call runs the script's function handler with input, a JSON document, and
// returns its JSON result.
func (r *Runtime) Call(ctx context.Context, handler string, input []byte) ([]byte, error) {
	if len(input) > r.engine.limits.MaxInput {
		return nil, fmt.Errorf("%w: input is %d bytes, the cap is %d", ErrTooLarge, len(input), r.engine.limits.MaxInput)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	fn, ok := sobek.AssertFunction(r.vm.Get(handler))
	if !ok {
		return nil, fmt.Errorf("%w: %s", ErrNoHandler, handler)
	}
	out, err := r.run(ctx, func() (sobek.Value, error) {
		parsed, err := r.vm.RunString("JSON.parse")
		if err != nil {
			return nil, err
		}
		parse, _ := sobek.AssertFunction(parsed)
		arg, err := parse(sobek.Undefined(), r.vm.ToValue(string(input)))
		if err != nil {
			return nil, err
		}
		res, err := fn(sobek.Undefined(), arg)
		if err != nil {
			return nil, err
		}
		stringify, err := r.vm.RunString("JSON.stringify")
		if err != nil {
			return nil, err
		}
		str, _ := sobek.AssertFunction(stringify)
		return str(sobek.Undefined(), res)
	})
	if err != nil {
		return nil, err
	}
	if out == nil || sobek.IsUndefined(out) {
		return []byte("null"), nil
	}
	text := out.String()
	if len(text) > r.engine.limits.MaxOutput {
		return nil, fmt.Errorf("%w: output is %d bytes, the cap is %d", ErrTooLarge, len(text), r.engine.limits.MaxOutput)
	}
	return []byte(text), nil
}

// run executes f under the call deadline, the caller's context and the heap
// watchdog, and turns an interrupt into the reason for it.
func (r *Runtime) run(ctx context.Context, f func() (sobek.Value, error)) (sobek.Value, error) {
	ctx, cancel := context.WithTimeout(ctx, r.engine.limits.CallTimeout)
	defer cancel()
	r.current.Store(&ctx)
	c := &call{vm: r.vm}
	r.engine.mu.Lock()
	r.engine.flight[c] = struct{}{}
	r.engine.mu.Unlock()
	stop := context.AfterFunc(ctx, func() {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			r.vm.Interrupt(ErrTimeout)
			return
		}
		r.vm.Interrupt(ctx.Err())
	})
	defer func() {
		stop()
		r.engine.mu.Lock()
		delete(r.engine.flight, c)
		r.engine.mu.Unlock()
		r.vm.ClearInterrupt()
	}()
	v, err := f()
	if _, ok := errors.AsType[*sobek.StackOverflowError](err); ok {
		return nil, ErrCallStack
	}
	if interrupted, ok := errors.AsType[*sobek.InterruptedError](err); ok {
		if cause, ok := interrupted.Value().(error); ok {
			return nil, cause
		}
	}
	return v, err
}
