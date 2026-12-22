package host

import (
	"sort"
	"strings"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// ExposeBuiltinGlobals is what node -e, -p and the REPL add: every
// built-in module is a global under its own name, loaded when first read.
// As in Node they are non-enumerable accessors, assigning one replaces it,
// and names that are already globals (process, console, crypto) stay.
func ExposeBuiltinGlobals(p *driver.Paserati) {
	vmInst := p.GetVM()
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok || gt.AsPlainObject() == nil {
		return
	}
	gobj := gt.AsPlainObject()
	l := loaderFor(p)

	names := make([]string, 0, len(nativeRequireNames))
	for name := range nativeRequireNames {
		if !strings.HasPrefix(name, "_") && !strings.ContainsAny(name, "/:") {
			names = append(names, name)
		}
	}
	sort.Strings(names)

	enumerable, configurable := false, true
	for _, name := range names {
		if gobj.HasOwn(name) {
			continue
		}
		if v, ok := vmInst.GetGlobal(name); ok && !v.IsUndefined() {
			continue
		}
		get := vm.NewNativeFunction(0, false, "get "+name, func(_ []vm.Value) (vm.Value, error) {
			return l.requireNative(name)
		})
		set := vm.NewNativeFunction(1, false, "set "+name, func(args []vm.Value) (vm.Value, error) {
			// The accessor is configurable: drop it and define plain data.
			gobj.DeleteOwn(name)
			gobj.SetOwn(name, argAt(args, 0))
			return vm.Undefined, nil
		})
		gobj.DefineAccessorProperty(name, get, true, set, true, &enumerable, &configurable)
	}
}
