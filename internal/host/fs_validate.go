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
	lazy := &lazyJSModule{p: p, spec: "noderati-internal:fs-validate"}
	table, haveTable := vm.Undefined, false
	validator := func(name string) vm.Value {
		if !haveTable {
			t, err := lazy.get("fs")
			if err != nil {
				return vm.Undefined
			}
			table, haveTable = t, true
		}
		v, err := vmInst.GetProperty(table, name)
		if err != nil || !v.IsCallable() {
			return vm.Undefined
		}
		return v
	}
	rec, err := p.LoadModule("fs", ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	var def *vm.PlainObject
	if d, ok := exports["default"]; ok && d.Type() == vm.TypeObject {
		def = d.AsPlainObject()
	}
	// wrap returns the validating wrapper for name around whatever
	// target() yields at call time.
	wrap := func(name string, length int, target func() (vm.Value, error)) vm.Value {
		return vm.NewConstructorWithProps(length, true, name, func(args []vm.Value) (vm.Value, error) {
			this := vmInst.GetThis()
			if check := validator(name); check.IsCallable() {
				res, err := vmInst.Call(check, vm.Undefined, args)
				if err != nil {
					return vm.Undefined, err
				}
				if res.Type() == vm.TypeArray {
					arr := res.AsArray()
					args = make([]vm.Value, arr.Length())
					for i := range args {
						args[i] = arr.Get(i)
					}
				}
			}
			fn, err := target()
			if err != nil {
				return vm.Undefined, err
			}
			return vmInst.Call(fn, this, args)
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
	{"createReadStream", 2},
	{"createWriteStream", 2},
}
