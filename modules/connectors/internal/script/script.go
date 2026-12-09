// Package script runs package scripts on QuickJS-WASI under wazero. The
// engine enforces bounded heap memory, stack depth, wall-clock timeouts (for
// regular expressions as well as infinite loops), and input/output JSON caps
// per package runtime.
package script

import (
	"context"
	stdjson "encoding/json"
	json "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/evanw/esbuild/pkg/api"
)

// Why a call was stopped.
var (
	// ErrTimeout means the call passed its deadline.
	ErrTimeout = errors.New("script call timed out")
	// ErrHeapLimit means the script runtime passed its heap memory bound.
	ErrHeapLimit = errors.New("script call stopped: heap memory passed its bound")
	// ErrCallStack means the script's calls nested past the stack cap.
	ErrCallStack = errors.New("script call stack too deep")
	// ErrTooLarge means an input or output passed its size cap.
	ErrTooLarge = errors.New("script value too large")
	// ErrNoHandler means the script defines no function by that name.
	ErrNoHandler = errors.New("script has no such handler")
)

const (
	defaultHeapLimit  = 32 << 20
	defaultStackLimit = 256
	stackBytesPerSlot = 1024
	maxQJSStackBytes  = 512 * 1024
)

// Limits are the bounds every call runs under.
type Limits struct {
	// CallTimeout is the deadline of one entry-point call.
	CallTimeout time.Duration
	// MaxCallStack scales the maximum guest stack depth.
	MaxCallStack int
	// MaxInput and MaxOutput cap a call's JSON, in bytes.
	MaxInput, MaxOutput int
	// HeapLimit caps a package runtime's guest heap in bytes. Zero uses 32 MiB.
	HeapLimit uint64
}

// DefaultLimits are the bounds a package runs under unless the host sets
// others.
var DefaultLimits = Limits{
	CallTimeout:  5 * time.Second,
	MaxCallStack: defaultStackLimit,
	MaxInput:     1 << 20,
	MaxOutput:    1 << 20,
	HeapLimit:    defaultHeapLimit,
}

// Engine compiles package TypeScript/JavaScript sources into isolated QuickJS
// runtimes.
type Engine struct {
	limits Limits
}

// New returns an engine enforcing l on every loaded runtime.
func New(l Limits) *Engine {
	return &Engine{limits: l}
}

type callGuard struct {
	done     <-chan struct{}
	deadline time.Time
}

var _ io.Closer = (*Runtime)(nil)

// Runtime is one package's script loaded into its own QuickJS-WASI VM.
type Runtime struct {
	engine   *Engine
	name     string
	mu       sync.Mutex
	vm       *qjsVM
	bindings map[string]func(ctx context.Context, args []any) (any, error)
	handlers map[string]bool
	active   *callGuard
	closed   bool
}

// Load compiles a package's TypeScript or JavaScript source into an isolated
// runtime and evaluates its top level.
func (e *Engine) Load(ctx context.Context, name, source string) (*Runtime, error) {
	out := api.Transform(source, api.TransformOptions{
		Loader:     api.LoaderTS,
		Target:     api.ES2022,
		Sourcefile: name,
	})
	if len(out.Errors) > 0 {
		return nil, fmt.Errorf("compile %s: %s", name, out.Errors[0].Text)
	}
	memLimit := e.limits.HeapLimit
	if memLimit == 0 {
		memLimit = defaultHeapLimit
	}
	stackSlots := e.limits.MaxCallStack
	if stackSlots <= 0 {
		stackSlots = defaultStackLimit
	}
	stackBytes := min(uint64(stackSlots)*stackBytesPerSlot, maxQJSStackBytes)

	r := &Runtime{
		engine:   e,
		name:     name,
		bindings: map[string]func(context.Context, []any) (any, error){},
		handlers: map[string]bool{},
	}
	vm, err := bootQJS(ctx, memLimit, stackBytes, r)
	if err != nil {
		return nil, fmt.Errorf("load %s: %w", name, err)
	}
	r.vm = vm
	runtime.AddCleanup(r, closeWazero, vm.rt)

	if err := r.evalInitial(ctx, string(out.Code)); err != nil {
		vm.closeWith(ctx)
		r.closed = true
		return nil, fmt.Errorf("load %s: %w", name, err)
	}
	return r, nil
}

func (r *Runtime) evalInitial(ctx context.Context, compiled string) error {
	runCtx, cancel := r.beginCall(ctx)
	defer cancel()
	if _, err := r.vm.evalString(runCtx, qjsBootstrap); err != nil {
		return r.classifyErr(runCtx, err)
	}
	if _, err := r.vm.evalString(runCtx, compiled); err != nil {
		return r.classifyErr(runCtx, err)
	}
	raw, err := r.vm.evalString(runCtx, `JSON.stringify(Object.getOwnPropertyNames(globalThis).filter((k) => typeof globalThis[k] === "function"))`)
	if err != nil {
		return r.classifyErr(runCtx, err)
	}
	var names []string
	if err := json.Unmarshal([]byte(raw), &names); err == nil {
		for _, n := range names {
			r.handlers[n] = true
		}
	}
	return nil
}

// Bind makes fn callable from the script as name, which may be dotted
// ("state.get") to place it on an object. fn gets the context of the call that
// is running, so a blocking host function stops at the same deadline.
func (r *Runtime) Bind(name string, fn func(ctx context.Context, args []any) (any, error)) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return errors.New("script runtime is closed")
	}
	r.bindings[name] = fn
	snippet := bindSnippet(name)
	_, err := r.vm.evalString(context.Background(), snippet) //nolint:contextcheck // Bind has no ctx parameter; creates a local JS wrapper without I/O
	return err
}

func bindSnippet(name string) string {
	parts := strings.Split(name, ".")
	var b strings.Builder
	b.WriteString("(function() { let obj = globalThis;\n")
	for _, part := range parts[:len(parts)-1] {
		q, _ := stdjson.Marshal(part)
		fmt.Fprintf(&b, "  if (!obj[%s] || typeof obj[%s] !== 'object') { obj[%s] = {}; }\n", q, q, q)
		fmt.Fprintf(&b, "  obj = obj[%s];\n", q)
	}
	leaf, _ := stdjson.Marshal(parts[len(parts)-1])
	full, _ := stdjson.Marshal(name)
	fmt.Fprintf(&b, "  obj[%s] = function(...args) {\n", leaf)
	fmt.Fprintf(&b, "    const raw = %s(%s, JSON.stringify(args.map((a) => (a === undefined ? null : a))));\n", qjsHostBridgeName, full)
	b.WriteString("    return JSON.parse(raw);\n  };\n})();")
	return b.String()
}

// Has reports whether the script defines a top-level function named handler.
func (r *Runtime) Has(handler string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.handlers[handler]
}

// Call runs the script's function handler with input, a JSON document, and
// returns its JSON result.
func (r *Runtime) Call(ctx context.Context, handler string, input []byte) ([]byte, error) {
	if len(input) > r.engine.limits.MaxInput {
		return nil, fmt.Errorf("%w: input is %d bytes, the cap is %d", ErrTooLarge, len(input), r.engine.limits.MaxInput)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil, errors.New("script runtime is closed")
	}
	if !r.handlers[handler] {
		return nil, fmt.Errorf("%w: %s", ErrNoHandler, handler)
	}
	callCtx, cancel := r.beginCall(ctx)
	defer cancel()

	text, err := r.vm.callGlobal(callCtx, qjsInvokeFuncName, handler, string(input))
	if err != nil {
		return nil, r.classifyErr(callCtx, err)
	}
	if text == "" {
		return []byte("null"), nil
	}
	if len(text) > r.engine.limits.MaxOutput {
		return nil, fmt.Errorf("%w: output is %d bytes, the cap is %d", ErrTooLarge, len(text), r.engine.limits.MaxOutput)
	}
	return []byte(text), nil
}

// Close releases the underlying wazero runtime.
func (r *Runtime) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	r.closed = true
	if r.vm != nil {
		closeWazero(r.vm.rt)
	}
	return nil
}

func (r *Runtime) beginCall(ctx context.Context) (context.Context, context.CancelFunc) {
	callCtx, cancel := context.WithTimeout(ctx, r.engine.limits.CallTimeout)
	deadline, _ := callCtx.Deadline()
	r.active = &callGuard{done: callCtx.Done(), deadline: deadline}
	return callCtx, func() {
		r.active = nil
		cancel()
	}
}

func (r *Runtime) isInterrupted() bool {
	g := r.active
	if g == nil {
		return false
	}
	select {
	case <-g.done:
		return true
	default:
	}
	return !g.deadline.IsZero() && time.Now().After(g.deadline)
}

func (r *Runtime) dispatchHost(ctx context.Context, name string, argc, argvPtr uint32) uint32 {
	if name != qjsHostBridgeName {
		return r.vm.throw(ctx, fmt.Sprintf("unknown host bridge %q", name))
	}
	bindingName := r.argString(ctx, argc, argvPtr, 0)
	argsRaw := r.argString(ctx, argc, argvPtr, 1)
	fn, ok := r.bindings[bindingName]
	if !ok {
		return r.vm.throw(ctx, fmt.Sprintf("unbound host function %q", bindingName))
	}
	var args []any
	if argsRaw != "" {
		if err := json.Unmarshal([]byte(argsRaw), &args); err != nil {
			return r.vm.throw(ctx, fmt.Sprintf("%s arguments: %v", bindingName, err))
		}
	}
	out, err := fn(ctx, args)
	if err != nil {
		return r.vm.throw(ctx, err.Error())
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return r.vm.throw(ctx, fmt.Sprintf("%s return value: %v", bindingName, err))
	}
	return r.vm.newString(ctx, string(encoded))
}

func (r *Runtime) argString(ctx context.Context, argc, argvPtr uint32, i int) string {
	if uint32(i) >= argc {
		return ""
	}
	ptr, ok := r.vm.mem.ReadUint32Le(argvPtr + uint32(i)*4)
	if !ok {
		return ""
	}
	return r.vm.readString(ctx, ptr)
}

func (r *Runtime) classifyErr(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return ErrTimeout
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	msg := strings.ToLower(err.Error())
	switch {
	case strings.Contains(msg, "out of memory"):
		return ErrHeapLimit
	case strings.Contains(msg, "stack"):
		return ErrCallStack
	case strings.Contains(msg, "interrupted"):
		return ErrTimeout
	}
	return err
}
