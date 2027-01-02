package host

import (
	_ "embed"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// fs_validate.js holds node:fs's argument validation, ported from Node's
// lib/fs.js. fs's functions are implemented in Go (and a few lazily in
// JS shims); rather than re-deriving Node's checks in every Go body,
// installFSValidation puts one wrapper in front of each export the JS
// module has a validator for. The wrapper runs that validator with the
// call's arguments (it throws Node's error, byte for byte) and then calls
// the real function, with the validator's replacement arguments when it
// returned some. The validator module loads on the first fs call.

//go:embed fs_validate.js
var fsValidateShim string

func init() {
	registerJSShim("noderati-internal:fs-validate", fsValidateShim)
}

// installFSValidation must run after everything that installs or replaces
// fs exports (installFSLazyExtras and friends).
func installFSValidation(p *driver.Paserati) {
	vmInst := p.GetVM()
	jv := newJSValidators(p, "noderati-internal:fs-validate", "fs")
	rec, err := p.LoadModule("fs", ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	var def *vm.PlainObject
	if d, ok := exports["default"]; ok && d.Type() == vm.TypeObject {
		def = d.AsPlainObject()
	}
	paths := newFSPaths(p)
	paths.install(p, "fs/promises", true, nil)
	validated := map[string]bool{}
	for _, entry := range fsValidated {
		validated[entry.name] = true
	}
	paths.install(p, "fs", false, validated)
	installFSPromisesValidation(p)
	// The validators see the arguments as given; the body gets its paths as
	// strings.
	wrap := func(name string, length int, real func() (vm.Value, error)) vm.Value {
		return jv.wrap(name, length, func() (vm.Value, error) {
			fn, err := real()
			if err != nil {
				return vm.Undefined, err
			}
			return paths.around(name, fn, false), nil
		})
	}
	// keepNative carries realpath's .native over to its wrapper.
	keepNative := func(w, orig vm.Value) vm.Value {
		nat, err := vmInst.GetProperty(orig, "native")
		if err != nil || !nat.IsCallable() {
			return w
		}
		if nat.StrictlyEquals(orig) {
			nat = w
		}
		if props := w.AsNativeFunctionWithProps(); props != nil && props.Properties != nil {
			props.Properties.SetOwn("native", nat)
		}
		return w
	}
	for _, entry := range fsValidated {
		name, length := entry.name, entry.length
		wrapped, haveWrapped := vm.Undefined, false
		var origExport vm.Value
		if orig, ok := exports[name]; ok && orig.IsCallable() {
			defer namePromisifyResults(vmInst, exports, def, name)
			wrapped, haveWrapped, origExport = keepNative(wrap(name, length, func() (vm.Value, error) { return orig, nil }), orig), true, orig
			exports[name] = wrapped
		}
		if def == nil {
			continue
		}
		if getter, setter, enumerable, configurable, isAccessor := def.GetOwnAccessor(name); isAccessor {
			// A lazily loaded JS export: the getter yields the real
			// function on first use; hand out one wrapper around it.
			w, haveW := vm.Undefined, false
			newGetter := vm.NewNativeFunction(0, false, "get "+name, func(_ []vm.Value) (vm.Value, error) {
				if !haveW {
					w, haveW = wrap(name, length, func() (vm.Value, error) {
						return vmInst.Call(getter, vm.NewValueFromPlainObject(def), nil)
					}), true
				}
				return w, nil
			})
			def.DefineAccessorProperty(name, newGetter, true, setter, setter.IsCallable(), &enumerable, &configurable)
			continue
		}
		if orig, ok := def.GetOwn(name); ok && orig.IsCallable() {
			if !haveWrapped || !origExport.StrictlyEquals(orig) {
				wrapped = keepNative(wrap(name, length, func() (vm.Value, error) { return orig, nil }), orig)
			}
			def.SetOwn(name, wrapped)
		}
	}
}

// installFSPromisesValidation puts Node's argument checks in front of the
// fs/promises functions that take a path, as installFSValidation does for fs,
// except that a failed check rejects.
func installFSPromisesValidation(p *driver.Paserati) {
	vmInst := p.GetVM()
	jv := newJSValidators(p, "noderati-internal:fs-validate", "promises")
	rec, err := p.LoadModule("fs/promises", ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	var def *vm.PlainObject
	if d, ok := exports["default"]; ok && d.Type() == vm.TypeObject {
		def = d.AsPlainObject()
	}
	rejecting := func(name string, length int, real func() (vm.Value, error)) vm.Value {
		checked := jv.wrap(name, length, real)
		return vm.NewNativeFunction(length, true, name, func(args []vm.Value) (vm.Value, error) {
			result, err := vmInst.Call(checked, vmInst.GetThis(), args)
			if err != nil {
				return vmInst.NewRejectedPromise(vmInst.ExceptionValueFromError(err)), nil
			}
			return result, nil
		})
	}
	for _, entry := range fsPromisesValidated {
		name, length := entry.name, entry.length
		orig, ok := exports[name]
		if !ok || !orig.IsCallable() {
			continue
		}
		wrapped := rejecting(name, length, func() (vm.Value, error) { return orig, nil })
		exports[name] = wrapped
		if def == nil {
			continue
		}
		if getter, setter, enumerable, configurable, isAccessor := def.GetOwnAccessor(name); isAccessor {
			w := vm.Undefined
			newGetter := vm.NewNativeFunction(0, false, "get "+name, func(_ []vm.Value) (vm.Value, error) {
				if w.IsUndefined() {
					w = rejecting(name, length, func() (vm.Value, error) {
						return vmInst.Call(getter, vm.NewValueFromPlainObject(def), nil)
					})
				}
				return w, nil
			})
			def.DefineAccessorProperty(name, newGetter, true, setter, setter.IsCallable(), &enumerable, &configurable)
		} else if _, ok := def.GetOwn(name); ok {
			def.SetOwn(name, wrapped)
		}
	}
}

var fsPromisesValidated = []struct {
	name   string
	length int
}{
	{"access", 1}, {"lstat", 1}, {"mkdir", 2}, {"readdir", 2}, {"readFile", 2},
	{"realpath", 2}, {"rm", 2}, {"rmdir", 2}, {"stat", 1}, {"unlink", 1},
}

// fsResultNames are the fs functions whose callback gets two results.
var fsResultNames = map[string][2]string{
	"read":   {"bytesRead", "buffer"},
	"write":  {"bytesWritten", "buffer"},
	"readv":  {"bytesRead", "buffers"},
	"writev": {"bytesWritten", "buffers"},
}

func namePromisifyResults(vmInst *vm.VM, exports map[string]vm.Value, def *vm.PlainObject, name string) {
	if name == "exists" {
		customPromisifyExists(vmInst, exports, def)
		return
	}
	names, ok := fsResultNames[name]
	if !ok {
		return
	}
	list := vm.NewArrayWithArgs([]vm.Value{vm.NewString(names[0]), vm.NewString(names[1])})
	sym := jsSymbolFor(vmInst, promisifyArgsKey)
	_ = jsDefineHidden(vmInst, exports[name], sym, list)
	if def == nil {
		return
	}
	if fn, ok := def.GetOwn(name); ok && !fn.StrictlyEquals(exports[name]) {
		_ = jsDefineHidden(vmInst, fn, sym, list)
	}
}

// customPromisifyExists: exists's callback has no error argument.
func customPromisifyExists(vmInst *vm.VM, exports map[string]vm.Value, def *vm.PlainObject) {
	exists := exports["exists"]
	custom := vm.NewNativeFunction(1, false, "exists", func(args []vm.Value) (vm.Value, error) {
		resolve := vm.Undefined
		executor := vm.NewNativeFunction(2, false, "executor", func(rr []vm.Value) (vm.Value, error) {
			resolve = argAt(rr, 0)
			return vm.Undefined, nil
		})
		promise, err := vmInst.NewPromiseFromExecutor(executor)
		if err != nil {
			return vm.Undefined, err
		}
		callback := vm.NewNativeFunction(1, false, "callback", func(cb []vm.Value) (vm.Value, error) {
			return vmInst.Call(resolve, vm.Undefined, []vm.Value{argAt(cb, 0)})
		})
		_, err = vmInst.Call(exists, vm.Undefined, []vm.Value{argAt(args, 0), callback})
		return promise, err
	})
	sym := jsSymbolFor(vmInst, "nodejs.util.promisify.custom")
	_ = jsDefineHidden(vmInst, exists, sym, custom)
	if def != nil {
		if _, _, _, _, lazy := def.GetOwnAccessor("exists"); lazy {
			// The default export's accessor yields its own wrapper.
			def.DeleteOwn("exists")
			def.SetOwn("exists", exists)
		}
	}
}

// fsValidated is every fs export fs_validate.js has a validator for, with
// the function's length in Node (the wrappers report it).
var fsValidated = []struct {
	name   string
	length int
}{
	{"access", 3},
	{"accessSync", 2},
	{"existsSync", 1},
	{"exists", 2},
	{"readFile", 3},
	{"readFileSync", 2},
	{"writeFile", 4},
	{"writeFileSync", 3},
	{"appendFile", 4},
	{"appendFileSync", 3},
	{"close", 1},
	{"closeSync", 1},
	{"open", 4},
	{"openSync", 3},
	{"read", 6},
	{"readSync", 5},
	{"readv", 4},
	{"readvSync", 3},
	{"write", 6},
	{"writeSync", 5},
	{"writev", 4},
	{"writevSync", 3},
	{"rename", 3},
	{"renameSync", 2},
	{"truncate", 3},
	{"truncateSync", 2},
	{"ftruncate", 1},
	{"ftruncateSync", 1},
	{"rmdir", 3},
	{"rmdirSync", 2},
	{"rm", 3},
	{"rmSync", 2},
	{"mkdir", 3},
	{"mkdirSync", 2},
	{"readdir", 3},
	{"readdirSync", 2},
	{"fstat", 1},
	{"lstat", 1},
	{"stat", 1},
	{"statfs", 1},
	{"fstatSync", 1},
	{"lstatSync", 1},
	{"statSync", 1},
	{"statfsSync", 1},
	{"readlink", 3},
	{"readlinkSync", 2},
	{"symlink", 4},
	{"symlinkSync", 3},
	{"link", 3},
	{"linkSync", 2},
	{"unlink", 2},
	{"unlinkSync", 1},
	{"fchmod", 3},
	{"fchmodSync", 2},
	{"lchmod", 3},
	{"lchmodSync", 2},
	{"chmod", 3},
	{"chmodSync", 2},
	{"lchown", 4},
	{"lchownSync", 3},
	{"fchown", 4},
	{"fchownSync", 3},
	{"chown", 4},
	{"chownSync", 3},
	{"utimes", 4},
	{"utimesSync", 3},
	{"futimes", 4},
	{"futimesSync", 3},
	{"lutimes", 4},
	{"lutimesSync", 3},
	{"fsync", 2},
	{"fsyncSync", 1},
	{"fdatasync", 2},
	{"fdatasyncSync", 1},
	{"mkdtemp", 3},
	{"mkdtempSync", 2},
	{"copyFile", 4},
	{"copyFileSync", 3},
	{"realpath", 3},
	{"realpathSync", 2},
	{"opendir", 3},
	{"opendirSync", 2},
	{"cp", 4},
	{"cpSync", 3},
	{"watch", 3},
	{"watchFile", 3},
	{"unwatchFile", 2},
}
