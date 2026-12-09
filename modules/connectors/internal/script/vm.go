package script

import (
	"context"
	_ "embed"
	"fmt"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"
)

//go:embed quickjs.wasm
var quickjsWasm []byte

const (
	qjsSourceName     = "package.js"
	qjsHostBridgeName = "__archie_host_call"
	qjsInvokeFuncName = "__archie_invoke"
	qjsBootstrap      = `globalThis.__archie_invoke = function(name, inputJSON) {
  const fn = globalThis[name];
  const res = fn(JSON.parse(inputJSON));
  return res === undefined ? "null" : JSON.stringify(res);
};`
)

var qjsCache struct {
	once  sync.Once
	cache wazero.CompilationCache
	err   error
}

func compilationCache(ctx context.Context) (wazero.CompilationCache, error) {
	qjsCache.once.Do(func() {
		cache := wazero.NewCompilationCache()
		rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCompilationCache(cache))
		_, err := rt.CompileModule(ctx, quickjsWasm)
		_ = rt.Close(ctx)
		if err != nil {
			_ = cache.Close(ctx)
			qjsCache.err = err
			return
		}
		qjsCache.cache = cache
	})
	return qjsCache.cache, qjsCache.err
}

type qjsVM struct {
	rt   wazero.Runtime
	inst api.Module
	mem  api.Memory
	f    map[string]api.Function
}

type hostDispatcher interface {
	dispatchHost(ctx context.Context, name string, argc, argvPtr uint32) uint32
	isInterrupted() bool
}

var qjsExports = []string{
	"_initialize", "qjs_init", "qjs_set_memory_limit", "qjs_set_max_stack_size",
	"qjs_set_interrupt_handler", "qjs_eval", "qjs_get_exception", "qjs_is_exception",
	"qjs_new_host_function", "qjs_call", "qjs_get_global", "qjs_set_prop_string",
	"qjs_get_prop_string", "qjs_new_string", "qjs_get_string_len", "qjs_free_cstring",
	"qjs_is_string", "qjs_get_undefined", "qjs_free_value", "qjs_throw",
	"qjs_new_error", "wasm_malloc", "wasm_free",
}

func bootQJS(ctx context.Context, memLimit, stackLimit uint64, disp hostDispatcher) (*qjsVM, error) {
	cache, err := compilationCache(ctx)
	if err != nil {
		return nil, fmt.Errorf("compile quickjs.wasm: %w", err)
	}
	rt := wazero.NewRuntimeWithConfig(ctx, wazero.NewRuntimeConfig().WithCompilationCache(cache))
	cleanup := func() { _ = rt.Close(ctx) }
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		cleanup()
		return nil, fmt.Errorf("instantiate wasi: %w", err)
	}
	if err := registerEnvModule(ctx, rt, disp); err != nil {
		cleanup()
		return nil, err
	}
	inst, err := rt.InstantiateWithConfig(ctx, quickjsWasm, wazero.NewModuleConfig())
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("instantiate quickjs.wasm: %w", err)
	}
	vm := &qjsVM{rt: rt, inst: inst, mem: inst.ExportedMemory("memory"), f: make(map[string]api.Function, len(qjsExports))}
	if err := vm.bindExports(); err != nil {
		cleanup()
		return nil, err
	}
	if err := vm.initLimits(ctx, memLimit, stackLimit); err != nil {
		cleanup()
		return nil, err
	}
	vm.installHostFunc(ctx, qjsHostBridgeName)
	return vm, nil
}

func registerEnvModule(ctx context.Context, rt wazero.Runtime, disp hostDispatcher) error {
	i32 := api.ValueTypeI32
	hostCall := api.GoModuleFunc(func(callCtx context.Context, m api.Module, stack []uint64) {
		name := readMem(m.Memory(), uint32(stack[0]), uint32(stack[1]))
		stack[0] = uint64(disp.dispatchHost(callCtx, name, uint32(stack[3]), uint32(stack[4])))
	})
	hostInterrupt := api.GoModuleFunc(func(_ context.Context, _ api.Module, stack []uint64) {
		if disp.isInterrupted() {
			stack[0] = 1
			return
		}
		stack[0] = 0
	})
	stub := func(ret uint64) api.GoModuleFunc {
		return func(context.Context, api.Module, []uint64) {}
	}
	// Provide the non-WASI env imports expected by quickjs-wasi. Only
	// host_call and host_interrupt are active; module/timezone/rejection hooks stay stubs.
	_, err := rt.NewHostModuleBuilder("env").
		NewFunctionBuilder().WithGoModuleFunction(hostCall, []api.ValueType{i32, i32, i32, i32, i32}, []api.ValueType{i32}).Export("host_call").
		NewFunctionBuilder().WithGoModuleFunction(hostInterrupt, []api.ValueType{}, []api.ValueType{i32}).Export("host_interrupt").
		NewFunctionBuilder().WithGoModuleFunction(stub(0), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("host_get_timezone_offset").
		NewFunctionBuilder().WithGoModuleFunction(stub(0), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("host_module_load").
		NewFunctionBuilder().WithGoModuleFunction(stub(0), []api.ValueType{i32, i32}, []api.ValueType{i32}).Export("host_module_normalize").
		NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(context.Context, api.Module, []uint64) {}), []api.ValueType{i32, i32, i32}, []api.ValueType{}).Export("host_promise_rejection").
		Instantiate(ctx)
	if err != nil {
		return fmt.Errorf("build env module: %w", err)
	}
	return nil
}

func (vm *qjsVM) bindExports() error {
	for _, name := range qjsExports {
		fn := vm.inst.ExportedFunction(name)
		if fn == nil {
			return fmt.Errorf("quickjs.wasm export %q missing", name)
		}
		vm.f[name] = fn
	}
	return nil
}

func (vm *qjsVM) initLimits(ctx context.Context, memLimit, stackLimit uint64) error {
	if _, err := vm.f["_initialize"].Call(ctx); err != nil {
		return fmt.Errorf("wasi init: %w", err)
	}
	if res, err := vm.f["qjs_init"].Call(ctx); err != nil || res[0] != 0 {
		return fmt.Errorf("qjs_init failed: %v %w", res, err)
	}
	if _, err := vm.f["qjs_set_memory_limit"].Call(ctx, memLimit); err != nil {
		return err
	}
	if _, err := vm.f["qjs_set_max_stack_size"].Call(ctx, stackLimit); err != nil {
		return err
	}
	_, err := vm.f["qjs_set_interrupt_handler"].Call(ctx, 1)
	return err
}

func closeWazero(rt wazero.Runtime) {
	if rt != nil {
		_ = rt.Close(context.Background())
	}
}

func (vm *qjsVM) closeWith(ctx context.Context) {
	if vm != nil && vm.rt != nil {
		_ = vm.rt.Close(ctx)
	}
}

func (vm *qjsVM) call(ctx context.Context, name string, params ...uint64) (uint64, error) {
	res, err := vm.f[name].Call(ctx, params...)
	if err != nil {
		return 0, err
	}
	if len(res) == 0 {
		return 0, nil
	}
	return res[0], nil
}

func (vm *qjsVM) allocCString(ctx context.Context, s string) uint32 {
	ptr, err := vm.call(ctx, "wasm_malloc", uint64(len(s)+1))
	if err != nil || ptr == 0 {
		return 0
	}
	vm.mem.Write(uint32(ptr), append([]byte(s), 0))
	return uint32(ptr)
}

func (vm *qjsVM) freeCString(ctx context.Context, ptr uint32) {
	if ptr != 0 {
		_, _ = vm.call(ctx, "wasm_free", uint64(ptr))
	}
}

func (vm *qjsVM) free(ctx context.Context, ptr uint32) {
	if ptr != 0 {
		_, _ = vm.call(ctx, "qjs_free_value", uint64(ptr))
	}
}

func (vm *qjsVM) newString(ctx context.Context, s string) uint32 {
	buf := vm.allocCString(ctx, s)
	if buf == 0 {
		u, _ := vm.call(ctx, "qjs_get_undefined")
		return uint32(u)
	}
	ptr, err := vm.call(ctx, "qjs_new_string", uint64(buf), uint64(len(s)))
	vm.freeCString(ctx, buf)
	if err != nil {
		u, _ := vm.call(ctx, "qjs_get_undefined")
		return uint32(u)
	}
	return uint32(ptr)
}

func (vm *qjsVM) readString(ctx context.Context, ptr uint32) string {
	if ptr == 0 {
		return ""
	}
	isStr, _ := vm.call(ctx, "qjs_is_string", uint64(ptr))
	if isStr == 0 {
		return ""
	}
	lenOut, _ := vm.call(ctx, "wasm_malloc", 4)
	cstr, err := vm.call(ctx, "qjs_get_string_len", uint64(ptr), lenOut)
	if err != nil || cstr == 0 {
		vm.freeCString(ctx, uint32(lenOut))
		return ""
	}
	n, _ := vm.mem.ReadUint32Le(uint32(lenOut))
	b, _ := vm.mem.Read(uint32(cstr), n)
	s := string(b)
	_, _ = vm.call(ctx, "qjs_free_cstring", cstr)
	vm.freeCString(ctx, uint32(lenOut))
	return s
}

func (vm *qjsVM) evalString(ctx context.Context, code string) (string, error) {
	ptr, err := vm.evalRaw(ctx, code)
	if err != nil {
		return "", err
	}
	defer vm.free(ctx, ptr)
	isExc, _ := vm.call(ctx, "qjs_is_exception", uint64(ptr))
	if isExc != 0 {
		return "", vm.readException(ctx)
	}
	return vm.readString(ctx, ptr), nil
}

func (vm *qjsVM) evalRaw(ctx context.Context, code string) (uint32, error) {
	codePtr := vm.allocCString(ctx, code)
	fnPtr := vm.allocCString(ctx, qjsSourceName)
	defer vm.freeCString(ctx, codePtr)
	defer vm.freeCString(ctx, fnPtr)
	res, err := vm.call(ctx, "qjs_eval", uint64(codePtr), uint64(len(code)), uint64(fnPtr), 0)
	if err != nil {
		return 0, err
	}
	return uint32(res), nil
}

func (vm *qjsVM) callGlobal(ctx context.Context, fnName string, args ...string) (string, error) {
	global, err := vm.call(ctx, "qjs_get_global")
	if err != nil {
		return "", err
	}
	defer vm.free(ctx, uint32(global))
	namePtr := vm.allocCString(ctx, fnName)
	fnVal, err := vm.call(ctx, "qjs_get_prop_string", global, uint64(namePtr))
	vm.freeCString(ctx, namePtr)
	if err != nil {
		return "", err
	}
	defer vm.free(ctx, uint32(fnVal))

	thisVal, _ := vm.call(ctx, "qjs_get_undefined")
	defer vm.free(ctx, uint32(thisVal))

	argv, _ := vm.call(ctx, "wasm_malloc", uint64(len(args)*4))
	defer vm.freeCString(ctx, uint32(argv))
	argVals := make([]uint32, len(args))
	for i, a := range args {
		v := vm.newString(ctx, a)
		argVals[i] = v
		vm.mem.WriteUint32Le(uint32(argv)+uint32(i)*4, v)
	}
	defer func() {
		for _, v := range argVals {
			vm.free(ctx, v)
		}
	}()

	res, err := vm.call(ctx, "qjs_call", fnVal, thisVal, uint64(len(args)), argv)
	if err != nil {
		return "", err
	}
	defer vm.free(ctx, uint32(res))
	isExc, _ := vm.call(ctx, "qjs_is_exception", res)
	if isExc != 0 {
		return "", vm.readException(ctx)
	}
	return vm.readString(ctx, uint32(res)), nil
}

type qjsException struct {
	name    string
	message string
}

func (e qjsException) Error() string {
	if e.name != "" && e.message != "" {
		return e.name + ": " + e.message
	}
	if e.message != "" {
		return e.message
	}
	return "script failed"
}

func (vm *qjsVM) readException(ctx context.Context) error {
	exc, err := vm.call(ctx, "qjs_get_exception")
	if err != nil || exc == 0 {
		return qjsException{message: "script failed"}
	}
	defer vm.free(ctx, uint32(exc))
	return qjsException{
		name:    vm.propString(ctx, uint32(exc), "name"),
		message: vm.propString(ctx, uint32(exc), "message"),
	}
}

func (vm *qjsVM) propString(ctx context.Context, obj uint32, prop string) string {
	namePtr := vm.allocCString(ctx, prop)
	v, err := vm.call(ctx, "qjs_get_prop_string", uint64(obj), uint64(namePtr))
	vm.freeCString(ctx, namePtr)
	if err != nil || v == 0 {
		return ""
	}
	defer vm.free(ctx, uint32(v))
	return vm.readString(ctx, uint32(v))
}

func (vm *qjsVM) throw(ctx context.Context, msg string) uint32 {
	exc, _ := vm.call(ctx, "qjs_new_error")
	vm.setPropString(ctx, uint32(exc), "name", vm.newString(ctx, "Error"))
	vm.setPropString(ctx, uint32(exc), "message", vm.newString(ctx, msg))
	_, _ = vm.call(ctx, "qjs_throw", exc)
	vm.free(ctx, uint32(exc))
	return 0
}

func (vm *qjsVM) setPropString(ctx context.Context, obj uint32, key string, val uint32) {
	kp := vm.allocCString(ctx, key)
	_, _ = vm.call(ctx, "qjs_set_prop_string", uint64(obj), uint64(kp), uint64(val))
	vm.freeCString(ctx, kp)
	vm.free(ctx, val)
}

func (vm *qjsVM) installHostFunc(ctx context.Context, name string) {
	namePtr := vm.allocCString(ctx, name)
	fn, err := vm.call(ctx, "qjs_new_host_function", uint64(namePtr), uint64(len(name)), 0)
	vm.freeCString(ctx, namePtr)
	if err != nil {
		return
	}
	global, _ := vm.call(ctx, "qjs_get_global")
	cname := vm.allocCString(ctx, name)
	_, _ = vm.call(ctx, "qjs_set_prop_string", global, uint64(cname), fn)
	vm.freeCString(ctx, cname)
	vm.free(ctx, uint32(fn))
	vm.free(ctx, uint32(global))
}

func readMem(mem api.Memory, ptr, length uint32) string {
	b, ok := mem.Read(ptr, length)
	if !ok {
		return ""
	}
	return string(b)
}
