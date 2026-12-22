package host

import (
	"strings"
	"sync"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/lexer"
	"github.com/nooga/paserati/pkg/modules"
	"github.com/nooga/paserati/pkg/parser"
	"github.com/nooga/paserati/pkg/vm"
)

// paserati copies every export of a Go-declared (native) module into the
// global heap under its bare name whenever that module is preloaded, or a
// module that statically imports it is compiled (registerNativeModuleExports,
// nooga/paserati#747). The heap's names are what `for (k in globalThis)`
// and a bare identifier see, so `typeof fchown` was "function" in a script
// that never required fs, and Node's own test harness (test/common's
// leaked-globals check at exit) failed every test.
//
// Import bindings don't read those slots: they are bound when the module
// links. So noderati empties any global slot that still holds the value a
// loaded native module exports under that name, unless the name is a real
// own property of globalThis or one of the engine's own globals. A
// script's own global (vm.runInThisContext "var x") is left alone unless
// it holds that very export value.

type nativeExportSweeper struct {
	p    *driver.Paserati
	mu   sync.Mutex
	seen int // module count at the last sweep
	// engine holds the global names the engine itself defined, before any
	// native module loaded: those are never touched.
	engine map[string]bool
	// swept are the modules whose exports have been cleared: what holds one
	// of those names since is the program's own.
	swept map[*modules.ModuleRecord]bool
	// declared are the top-level names of the program given with -e.
	declared map[string]bool
}

// keepDeclaredGlobals has the sweeps leave the names alone that source
// declares: `const { parentPort } = require("worker_threads")` holds just
// what a leaked export would.
func keepDeclaredGlobals(vmInst *vm.VM, source string) {
	v, ok := nativeExportSweepers.Load(vmInst)
	if !ok {
		return
	}
	prog, errs := parser.NewParser(lexer.NewLexer(source)).ParseProgram()
	if len(errs) > 0 {
		return
	}
	s := v.(*nativeExportSweeper)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.declared = map[string]bool{}
	lexical, vars := declaredNames(prog)
	for _, name := range append(lexical, vars...) {
		s.declared[name] = true
	}
}

var nativeExportSweepers sync.Map // *vm.VM -> *nativeExportSweeper

// startNativeExportSweep records the engine's own globals. It must run
// right after the driver is created, before any module is declared.
func startNativeExportSweep(p *driver.Paserati) {
	engine := make(map[string]bool)
	for name := range p.GetVM().GetHeap().GetNameToIndex() {
		engine[name] = true
	}
	nativeExportSweepers.Store(p.GetVM(), &nativeExportSweeper{p: p, seen: -1, engine: engine, swept: map[*modules.ModuleRecord]bool{}})
}

// installNativeExportSweep runs the first sweep, at the end of host setup.
func installNativeExportSweep(p *driver.Paserati) {
	sweepNativeExportGlobals(p.GetVM(), true)
}

// sweepNativeExportGlobals clears leaked native exports once more modules
// have loaded since the last sweep, or always when force is set (after
// code that may have compiled a module importing a native one).
func sweepNativeExportGlobals(vmInst *vm.VM, force bool) {
	if s, ok := nativeExportSweepers.Load(vmInst); ok {
		s.(*nativeExportSweeper).sweep(force)
	}
}

func (s *nativeExportSweeper) sweep(force bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	loader := s.p.GetModuleLoader()
	if loader == nil {
		return
	}
	n := loader.GetStats().Registry.TotalModules
	if !force && n == s.seen {
		return
	}
	s.seen = n
	vmInst := s.p.GetVM()
	heap := vmInst.GetHeap()
	names := heap.GetNameToIndex()
	global := vmInst.GlobalObject
	// No declaration can bind a reserved word, so a global named
	// "default" can only be a leaked default export, whichever module's
	// (a host may have replaced that module's default since).
	if idx, ok := names["default"]; ok && heap.IsInitialized(idx) {
		heap.Delete(idx)
	}
	for _, rec := range loader.Modules() {
		if rec == nil || !rec.IsNativeModule() || (s.swept[rec] && !force) {
			continue
		}
		s.swept[rec] = true
		for name, val := range rec.RealmExportValues(vmInst) {
			idx, ok := names[name]
			if !ok || s.engine[name] || s.declared[name] || strings.Contains(name, "\x00") || !heap.IsInitialized(idx) {
				continue
			}
			if global != nil {
				if _, own := global.GetOwn(name); own {
					continue
				}
			}
			if cur, ok := heap.Get(idx); ok && (cur.Is(val) || isLeakedNative(cur, name)) {
				heap.Delete(idx)
			}
		}
	}
}

// isLeakedNative reports a Go-implemented function named after the
// export, or with paserati's generic name for a Go function bound by a
// module builder ("native_function"). A native module builds a separate
// set of exports for each realm that loads it, and paserati may leave
// another realm's copy in the global heap, so identity with this realm's
// export is not enough. The name check keeps the rule from matching an
// unrelated native value that happens to occupy the slot.
func isLeakedNative(v vm.Value, name string) bool {
	var fname string
	switch v.Type() {
	case vm.TypeNativeFunction:
		fname = v.AsNativeFunction().Name
	case vm.TypeNativeFunctionWithProps:
		fname = v.AsNativeFunctionWithProps().Name
	case vm.TypeAsyncNativeFunction:
		fname = v.AsAsyncNativeFunction().Name
	default:
		return false
	}
	return fname == name || fname == "native_function"
}

// nodeEnumerableGlobals are the globals `for (k in globalThis)` lists in
// Node v26 (no flags): everything else Node installs is non-enumerable.
// sessionStorage is left out: Node exposes it only in a build with SQLite
// (process.versions.sqlite), which noderati is not, and Node's own
// test/common counts it as a known global only then.
var nodeEnumerableGlobals = map[string]bool{
	"global": true, "clearImmediate": true, "setImmediate": true,
	"clearInterval": true, "clearTimeout": true, "setInterval": true,
	"setTimeout": true, "queueMicrotask": true, "structuredClone": true,
	"atob": true, "btoa": true, "performance": true, "fetch": true,
	"crypto": true, "navigator": true,
}

// hideHostGlobals gives the globals noderati installed with SetOwn Node's
// enumerability: only nodeEnumerableGlobals are enumerable.
// It runs once, at the end of host setup, so properties a program adds
// to globalThis keep their ordinary attributes.
func hideHostGlobals(vmInst *vm.VM) {
	global := vmInst.GlobalObject
	if global == nil {
		return
	}
	for _, name := range global.OwnKeys() {
		// gc exists only under --expose-gc, where V8 makes it enumerable
		want := nodeEnumerableGlobals[name] || name == "gc"
		v, _, enumerable, _, ok := global.GetOwnDescriptor(name)
		if !ok || enumerable == want {
			continue
		}
		if get, set, _, _, isAccessor := global.GetOwnAccessor(name); isAccessor {
			global.DefineAccessorProperty(name, get, get.Type() != vm.TypeUndefined, set, set.Type() != vm.TypeUndefined, &want, nil)
			continue
		}
		global.DefineOwnProperty(name, v, nil, &want, nil)
	}
}

// clearLeakedExport empties the global slot paserati filled with a native
// export that the host is about to replace (setNativeExport): the sweep
// compares against current export values and would no longer recognise it.
func clearLeakedExport(vmInst *vm.VM, name string, old vm.Value) {
	heap := vmInst.GetHeap()
	idx, ok := heap.GetNameToIndex()[name]
	if !ok || !heap.IsInitialized(idx) {
		return
	}
	if global := vmInst.GlobalObject; global != nil {
		if _, own := global.GetOwn(name); own {
			return
		}
	}
	if cur, ok := heap.Get(idx); ok && cur.Is(old) {
		heap.Delete(idx)
	}
}
