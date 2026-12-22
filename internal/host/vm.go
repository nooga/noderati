package host

import (
	"crypto/sha256"
	_ "embed"
	"errors"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// node:vm is vm.js, which checks arguments and has the classes, on top of the
// functions declared here. Contexts are in vm_context.go, compiling and
// running code in vm_script.go, and timeouts in vm_guard.go.

//go:embed vm.js
var vmShim string

//go:embed vm_modules.js
var vmModulesShim string

const vmModulesSpec = "noderati-internal:vm-modules"

// vmHost is what the contexts of one engine share.
type vmHost struct {
	p    *driver.Paserati
	main *vmContext // the program's own, for runInThisContext

	// used says that there is code for vmResolver to answer for.
	used bool
	// homed says that homeNatives has been called for the main realm.
	homed   bool
	modules map[string]*vmDefinition
}

func declareVM(p *driver.Paserati) {
	h := &vmHost{p: p, modules: map[string]*vmDefinition{}}
	p.AddResolver(&vmResolver{h})
	loaderFor(p).vm = h
	if ctor, ok := p.GetVM().GetGlobal("ReferenceError"); ok {
		cleanTDZMessages(ctor)
	}
	h.main = &vmContext{host: h, p: p, lexical: map[string]bool{}, declared: map[string]bool{}}
	vmInst := p.GetVM()

	shim := vmShim
	modules := hasExecArg(vmInst, "--experimental-vm-modules")
	if modules {
		shim += "export { Module, SourceTextModule, SyntheticModule };\n"
	}
	registerJSShim("vm", shim)
	registerJSShim(vmModulesSpec, vmModulesShim)
	registerBuiltinName("vm")
	p.DeclareModule("noderati-internal-vm", func(m *driver.ModuleBuilder) {
		native := func(name string, fn func(args []vm.Value) (vm.Value, error)) {
			m.Const(name, vm.NewNativeFunction(0, true, name, fn))
		}
		// contextOf is the context arg stands for; undefined is the main one.
		contextOf := func(arg vm.Value) (*vmContext, error) {
			if arg.IsUndefined() {
				return h.main, nil
			}
			if c := vmContextOf(arg); c != nil {
				return c, nil
			}
			return nil, errors.New("not a vm.Context")
		}

		native("modulesEnabled", func([]vm.Value) (vm.Value, error) { return vm.BooleanValue(modules), nil })
		declareVMModules(m, h, contextOf)

		// makeContext(sandbox | undefined, afterEvaluate, strings, wasm)
		native("makeContext", func(args []vm.Value) (vm.Value, error) {
			c, err := newVMContext(h, argAt(args, 0), contextOptions{
				afterEvaluate: argAt(args, 1).IsTruthy(),
				noStrings:     argAt(args, 2).Is(vm.False),
				noWasm:        argAt(args, 3).Is(vm.False),
			})
			if err != nil {
				return vm.Undefined, err
			}
			return c.sandbox, nil
		})
		native("isContext", func(args []vm.Value) (vm.Value, error) {
			return vm.BooleanValue(vmContextOf(argAt(args, 0)) != nil), nil
		})
		// compileScript(source, filename, line, column, referrer, importer)
		native("compileScript", func(args []vm.Value) (vm.Value, error) {
			h.used = true
			s, err := compileScript(p, argAt(args, 0).ToString(), scriptOriginOf(args[1:]))
			if err != nil {
				return vm.Undefined, err
			}
			handle := vm.NewObject(vm.Null).AsPlainObject()
			handle.SetInternalSlots(s)
			return vm.NewValueFromPlainObject(handle), nil
		})
		// runScript(handle, context, displayErrors, timeout, breakOnSigint)
		native("runScript", func(args []vm.Value) (vm.Value, error) {
			s, ok := argAt(args, 0).AsPlainObject().InternalSlots().(*compiledScript)
			if !ok {
				return vm.Undefined, errors.New("not a script")
			}
			c, err := contextOf(argAt(args, 1))
			if err != nil {
				return vm.Undefined, err
			}
			return s.run(c, runOptions{displayErrors: argAt(args, 2).IsTruthy(), guard: guardOf(h, argAt(args, 3), argAt(args, 4))})
		})
		// compileFunction(source, params, context, extensions, filename, line, column, referrer, importer)
		native("compileFunction", func(args []vm.Value) (vm.Value, error) {
			h.used = true
			c, err := contextOf(argAt(args, 2))
			if err != nil {
				return vm.Undefined, err
			}
			var params []string
			for i := range args[1].AsArray().Length() {
				params = append(params, args[1].AsArray().Get(i).ToString())
			}
			return compileVMFunction(p, args[0].ToString(), params, scriptOriginOf(args[4:]), c, args[3])
		})
		// codeCache(source): there is no compiled form to save, so the cache
		// only identifies the source it was made from.
		native("codeCache", func(args []vm.Value) (vm.Value, error) {
			sum := sha256.Sum256([]byte(argAt(args, 0).ToString()))
			return wrapBuffer(vmInst, append([]byte("noderati"), sum[:]...)), nil
		})
	})
}

// scriptOriginOf reads the arguments filename, line, column, referrer, importer.
func scriptOriginOf(args []vm.Value) scriptOrigin {
	return scriptOrigin{
		filename:     argAt(args, 0).ToString(),
		lineOffset:   int(argAt(args, 1).ToFloat()),
		columnOffset: int(argAt(args, 2).ToFloat()),
		referrer:     argAt(args, 3).ToString(),
		importer:     argAt(args, 4),
	}
}
