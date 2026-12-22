package host

import (
	goruntime "runtime"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// installExposeGC defines globalThis.gc under --expose-gc (or
// --expose_gc), as V8 does (an enumerable global), and a Go collection is the
// closest thing noderati has to V8's. gc({ execution: 'async' }) returns
// a promise, as Node's does.
func installExposeGC(p *driver.Paserati) {
	if !exposeGCRequested(p.GetVM()) {
		return
	}
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok || gt.AsPlainObject() == nil {
		return
	}
	gt.AsPlainObject().SetOwn("gc", vm.NewNativeFunction(0, true, "gc", func(args []vm.Value) (vm.Value, error) {
		goruntime.GC()
		if opts := argAt(args, 0); opts.Type() == vm.TypeObject {
			if ex, ok := opts.AsPlainObject().Get("execution"); ok && ex.ToString() == "async" {
				if pr, ok := vmInst.GetGlobal("Promise"); ok {
					if res, err := vmInst.GetProperty(pr, "resolve"); err == nil && res.IsCallable() {
						return vmInst.Call(res, pr, nil)
					}
				}
			}
		}
		return vm.Undefined, nil
	}))
}

func exposeGCRequested(vmInst *vm.VM) bool {
	for _, a := range optionsOf(vmInst).execArgv {
		if a == "--expose-gc" || a == "--expose_gc" {
			return true
		}
	}
	return false
}
