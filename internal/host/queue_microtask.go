package host

import (
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// installQueueMicrotask defines the global queueMicrotask. The engine's own
// drops what the callback throws, and puts the job in the queue of the
// callback's realm, where Node's always uses the program's queue, also for a
// callback from a node:vm context with a queue of its own.
func installQueueMicrotask(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	realm := vmInst.DefaultRealm()
	fn := vm.NewNativeFunction(1, false, "queueMicrotask", func(args []vm.Value) (vm.Value, error) {
		callback := argAt(args, 0)
		if !callback.IsCallable() {
			return vm.Undefined, errInvalidArgType(vmInst, "callback", "of type function", callback)
		}
		vmInst.EnqueueJob(realm, func() {
			if _, err := vmInst.Call(callback, vm.Undefined, nil); err != nil {
				reportUncaughtCallbackException(vmInst, err)
			}
		})
		return vm.Undefined, nil
	})
	realm.SetGlobal("queueMicrotask", fn)
	realm.GlobalObject.SetOwn("queueMicrotask", fn)
}
