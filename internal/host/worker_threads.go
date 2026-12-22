package host

import (
	_ "embed"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// workerShim is the JS half of worker_threads: the Worker class, what a
// worker thread sets up before its program runs, environment data,
// postMessageToThread and an in-process Web Locks LockManager. It is loaded
// on first use: undici requires worker_threads at startup, and none of this
// is needed until then.
//
//go:embed worker_threads.js
var workerShim string

const workerShimSpec = "noderati-internal:worker"

func init() { registerJSShim(workerShimSpec, workerShim) }

func declareWorkerThreads(p *driver.Paserati) {
	p.DeclareModule("worker_threads", func(m *driver.ModuleBuilder) {
		m.Const("parentPort", nil)
		m.Const("isMainThread", true)
		m.Default(nil)
	})
	_ = p.DeclareModuleAlias("node:worker_threads", "worker_threads")
}

func installWorkerThreadsExports(p *driver.Paserati) {
	vmInst := p.GetVM()
	rec, err := p.LoadModule("worker_threads", ".")
	if err != nil {
		return
	}
	installWorkerNative(p)
	ts := threadOf(vmInst)
	exports := rec.GetExportValues()
	exports["isMainThread"] = vm.BooleanValue(ts.worker == nil)
	exports["parentPort"] = vm.Null
	exports["threadId"] = vm.NumberValue(float64(ts.id))
	exports["threadName"] = vm.NewString("")
	exports["isInternalThread"] = vm.False
	exports["workerData"] = vm.Null
	exports["SHARE_ENV"] = workerShareEnvSymbol(vmInst)
	exports["resourceLimits"] = vm.NewObject(vmInst.ObjectPrototype)

	ns := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	for name, val := range inOrder(exports) {
		if name == "default" {
			continue
		}
		ns.SetOwn(name, val)
	}
	exports["default"] = vm.NewValueFromPlainObject(ns)

	installLazyJSExportsFrom(p, "worker_threads", ts.messaging,
		[]string{"markAsUncloneable", "markAsUntransferable", "isMarkedAsUntransferable", "moveMessagePortToContext", "receiveMessageOnPort"},
		[]string{"MessageChannel", "MessagePort", "BroadcastChannel"})
	installLazyJSExportsFrom(p, "worker_threads", ts.lazy,
		[]string{"getEnvironmentData", "setEnvironmentData", "postMessageToThread"},
		[]string{"Worker"})
	// locks is an object, resolved on first read of the default export.
	yes := true
	ns.DefineAccessorProperty("locks", vm.NewNativeFunction(0, false, "get locks", func(_ []vm.Value) (vm.Value, error) {
		return ts.lazy.get("locks")
	}), true, vm.Undefined, false, &yes, &yes)
	exports["locks"] = vm.Undefined
	// A worker's shim says what the exports are there.
	set := vm.NewNativeFunction(2, false, "setExport", func(args []vm.Value) (vm.Value, error) {
		name := argAt(args, 0).ToString()
		exports[name] = argAt(args, 1)
		ns.SetOwn(name, argAt(args, 1))
		return vm.Undefined, nil
	})
	if native, ok := vmInst.GlobalObject.GetOwn("__noderatiWorkerNative"); ok {
		native.AsPlainObject().SetOwn("setExport", set)
	}
}
