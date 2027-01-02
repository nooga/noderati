package host

import (
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// Node's fs takes a path as a string, a Buffer or a file: URL. The Go and
// shim bodies take strings, so one wrapper in front of every fs and
// fs/promises entry point turns the other two into one, and no body has to.

var (
	fsOnePath  = []int{0}
	fsTwoPaths = []int{0, 1}
)

// fsPathArgs says which arguments of an fs function are paths. The stream
// constructors are not here: they keep the path they were given, and
// open it through fs.open, which is.
var fsPathArgs = map[string][]int{}

func init() {
	for _, name := range []string{
		"access", "appendFile", "chmod", "chown", "exists", "lchmod", "lchown", "lstat", "lutimes",
		"mkdir", "mkdtemp", "mkdtempDisposable", "open", "openAsBlob", "opendir", "readFile", "readdir",
		"readlink", "realpath", "rm", "rmdir", "stat", "statfs", "truncate", "unlink", "unwatchFile",
		"utimes", "watch", "watchFile", "writeFile",
	} {
		fsPathArgs[name] = fsOnePath
		fsPathArgs[name+"Sync"] = fsOnePath
	}
	// No paths, but options that may need copying.
	for _, name := range []string{"fstat", "read", "readv", "write", "writev"} {
		fsPathArgs[name] = []int{}
		fsPathArgs[name+"Sync"] = []int{}
	}
	for _, name := range []string{"copyFile", "cp", "link", "rename", "symlink"} {
		fsPathArgs[name] = fsTwoPaths
		fsPathArgs[name+"Sync"] = fsTwoPaths
	}
}

type fsPaths struct {
	vmInst *vm.VM
	url    *lazyJSModule // node:url, for fileURLToPath and its errors
}

// plain copies an options object that is a Proxy, whose properties the Go
// bodies would not see.
func (c *fsPaths) plain(v vm.Value) (vm.Value, error) {
	object, ok := c.vmInst.GetGlobal("Object")
	if !ok {
		return v, nil
	}
	assign, err := c.vmInst.GetProperty(object, "assign")
	if err != nil {
		return v, err
	}
	return c.vmInst.Call(assign, object, []vm.Value{vm.NewValueFromPlainObject(vm.NewObject(c.vmInst.ObjectPrototype).AsPlainObject()), v})
}

// convert returns args with every path argument of name as a string, where
// it was a Buffer or a URL, and Proxy options copied. A URL that names no
// file is an error.
func (c *fsPaths) convert(name string, args []vm.Value) ([]vm.Value, error) {
	copied := false
	set := func(i int, v vm.Value) {
		if !copied {
			args = append([]vm.Value(nil), args...)
			copied = true
		}
		args[i] = v
	}
	paths := fsPathArgs[name]
	for i := len(paths); i < len(args); i++ {
		// A buffer is data, not options, however it is wrapped.

		if args[i].Type() == vm.TypeProxy && !args[i].IsCallable() {
			copied, err := c.plain(args[i])
			if err != nil {
				return nil, err
			}
			set(i, copied)
		}
	}
	for _, i := range paths {
		if i >= len(args) || !args[i].IsObject() {
			continue
		}
		if ta := args[i].AsTypedArray(); ta != nil {
			set(i, vm.NewString(string(typedArrayLiveBytes(ta))))
			continue
		}
		if _, isURL := hrefFromURLLike(args[i]); !isURL {
			continue
		}
		fileURLToPath, err := c.url.get("fileURLToPath")
		if err != nil {
			return nil, err
		}
		p, err := c.vmInst.Call(fileURLToPath, vm.Undefined, []vm.Value{args[i]})
		if err != nil {
			if name != "exists" && name != "existsSync" {
				return nil, err
			}
			// No file has such a name.
			p = vm.NewString("")
		}
		set(i, p)
	}
	return args, nil
}

// around puts the conversion in front of fn. rejects says fn returns a
// promise, so a bad path rejects it rather than throwing.
func (c *fsPaths) around(name string, fn vm.Value, rejects bool) vm.Value {
	if _, ok := fsPathArgs[name]; !ok || !fn.IsCallable() {
		return fn
	}
	wrapper := vm.NewNativeFunction(fn.GetArity(), true, name, func(args []vm.Value) (vm.Value, error) {
		converted, err := c.convert(name, args)
		if err != nil {
			if !rejects {
				return vm.Undefined, err
			}
			return c.vmInst.NewRejectedPromise(c.vmInst.ExceptionValueFromError(err)), nil
		}
		return c.vmInst.Call(fn, c.vmInst.GetThis(), converted)
	})
	return wrapper
}

func newFSPaths(p *driver.Paserati) *fsPaths {
	return &fsPaths{vmInst: p.GetVM(), url: &lazyJSModule{p: p, spec: "url"}}
}

// install wraps the exports of module, except those skip names.
func (c *fsPaths) install(p *driver.Paserati, module string, rejects bool, skip map[string]bool) {
	rec, err := p.LoadModule(module, ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	var def *vm.PlainObject
	if d, ok := exports["default"]; ok && d.Type() == vm.TypeObject {
		def = d.AsPlainObject()
	}
	for name := range fsPathArgs {
		orig, ok := exports[name]
		if skip[name] || !ok || !orig.IsCallable() {
			continue
		}
		wrapped := c.around(name, orig, rejects)
		exports[name] = wrapped
		if def == nil {
			continue
		}
		if getter, setter, enumerable, configurable, isAccessor := def.GetOwnAccessor(name); isAccessor {
			// A lazily loaded JS export.
			w := vm.Undefined
			newGetter := vm.NewNativeFunction(0, false, "get "+name, func(_ []vm.Value) (vm.Value, error) {
				if w.IsUndefined() {
					real, err := c.vmInst.Call(getter, vm.NewValueFromPlainObject(def), nil)
					if err != nil {
						return vm.Undefined, err
					}
					w = c.around(name, real, rejects)
				}
				return w, nil
			})
			def.DefineAccessorProperty(name, newGetter, true, setter, setter.IsCallable(), &enumerable, &configurable)
		} else if _, ok := def.GetOwn(name); ok {
			def.SetOwn(name, wrapped)
		}
	}
}
