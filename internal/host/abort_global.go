package host

import (
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// abortListenersKey is the hidden method a signal answers with its
// registered 'abort' listeners, for events.getEventListeners and
// listenerCount.
const abortListenersKey = "__noderatiAbortListeners"

type abortEntry struct {
	callback vm.Value
	once     bool
}

// installAbortGlobals gives the engine's AbortSignal Node's shape: the
// engine defines it as a plain object holding the static methods, so
// instanceof throws. It becomes a function (that always throws, as
// Node's does) sharing the engine's prototype. The engine keeps a
// signal's listeners in Go and installs addEventListener on each signal,
// so signals are wrapped as they are made to keep a list JS can read.
func installAbortGlobals(p *driver.Paserati) {
	vmInst := p.GetVM()
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok || gt.AsPlainObject() == nil {
		return
	}
	gobj := gt.AsPlainObject()
	define := func(name string, value vm.Value) {
		vmInst.CurrentRealm().SetGlobal(name, value)
		gobj.SetOwnNonEnumerable(name, value)
	}
	engineSignal, ok := vmInst.GetGlobal("AbortSignal")
	if !ok || engineSignal.IsCallable() || engineSignal.Type() != vm.TypeObject {
		return
	}
	engineController, ok := vmInst.GetGlobal("AbortController")
	if !ok || !engineController.IsCallable() {
		return
	}
	statics := engineSignal.AsPlainObject()
	signalProto, ok := statics.GetOwn("prototype")
	if !ok {
		return
	}

	// Set while AbortSignal.any subscribes to its sources: Node does not
	// show that as a listener.
	internal := false

	adopt := func(signal vm.Value) {
		if signal.Type() != vm.TypeObject {
			return
		}
		obj := signal.AsPlainObject()
		if obj == nil || obj.HasOwn(abortListenersKey) {
			return
		}
		add, hasAdd := obj.GetOwn("addEventListener")
		remove, hasRemove := obj.GetOwn("removeEventListener")
		if !hasAdd || !hasRemove {
			return
		}
		var entries []abortEntry
		find := func(cb vm.Value) int {
			for i, e := range entries {
				if e.callback.StrictlyEquals(cb) {
					return i
				}
			}
			return -1
		}
		obj.SetOwnNonEnumerable("addEventListener", vm.NewNativeFunction(2, true, "addEventListener", func(args []vm.Value) (vm.Value, error) {
			res, err := vmInst.Call(add, signal, args)
			if err == nil && !internal && len(args) > 1 && args[0].ToString() == "abort" &&
				(args[1].IsCallable() || args[1].Type() == vm.TypeObject) && find(args[1]) < 0 {
				entries = append(entries, abortEntry{args[1], len(args) > 2 && args[2].Type() == vm.TypeObject && truthyProp(vmInst, args[2], "once")})
			}
			return res, err
		}))
		obj.SetOwnNonEnumerable("removeEventListener", vm.NewNativeFunction(2, true, "removeEventListener", func(args []vm.Value) (vm.Value, error) {
			if len(args) > 1 && args[0].ToString() == "abort" {
				if i := find(args[1]); i >= 0 {
					entries = append(entries[:i], entries[i+1:]...)
				}
			}
			return vmInst.Call(remove, signal, args)
		}))
		obj.SetOwnNonEnumerable(abortListenersKey, vm.NewNativeFunction(0, false, abortListenersKey, func(_ []vm.Value) (vm.Value, error) {
			// abort fires once: by then every once listener is gone.
			aborted, _ := obj.GetOwn("aborted")
			live := vm.NewArray()
			for _, e := range entries {
				if !(e.once && aborted.IsTruthy()) {
					live.AsArray().Append(e.callback)
				}
			}
			return live, nil
		}))
	}

	illegal := func(_ []vm.Value) (vm.Value, error) {
		return vm.Undefined, newNodeTypeError(vmInst, "ERR_ILLEGAL_CONSTRUCTOR", "Illegal constructor")
	}
	signalCtor := vm.NewConstructorWithProps(0, true, "AbortSignal", illegal)
	props := signalCtor.AsNativeFunctionWithProps().Properties
	props.DefineFixedProperty("prototype", signalProto)
	for _, name := range []string{"abort", "timeout", "any"} {
		orig, ok := statics.GetOwn(name)
		if !ok {
			continue
		}
		isAny := name == "any"
		props.SetOwnNonEnumerable(name, vm.NewNativeFunction(1, true, name, func(args []vm.Value) (vm.Value, error) {
			prev := internal
			internal = isAny
			res, err := vmInst.Call(orig, engineSignal, args)
			internal = prev
			if err == nil {
				adopt(res)
			}
			return res, err
		}))
	}
	if proto := signalProto.AsPlainObject(); proto != nil {
		proto.SetOwnNonEnumerable("constructor", signalCtor)
	}
	define("AbortSignal", signalCtor)

	controllerCtor := vm.NewConstructorWithProps(0, true, "AbortController", func(args []vm.Value) (vm.Value, error) {
		controller, err := vmInst.Construct(engineController, args)
		if err != nil {
			return vm.Undefined, err
		}
		if signal, err := vmInst.GetProperty(controller, "signal"); err == nil {
			adopt(signal)
		}
		return controller, nil
	})
	if proto, err := vmInst.GetProperty(engineController, "prototype"); err == nil && proto.AsPlainObject() != nil {
		controllerCtor.AsNativeFunctionWithProps().Properties.DefineFixedProperty("prototype", proto)
		proto.AsPlainObject().SetOwnNonEnumerable("constructor", controllerCtor)
	}
	define("AbortController", controllerCtor)
}

func truthyProp(vmInst *vm.VM, obj vm.Value, name string) bool {
	v, err := vmInst.GetProperty(obj, name)
	return err == nil && v.IsTruthy()
}
