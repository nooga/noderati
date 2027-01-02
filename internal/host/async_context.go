package host

import (
	"sync/atomic"
	"time"

	"github.com/nooga/paserati/pkg/builtins"
	"github.com/nooga/paserati/pkg/driver"
	prt "github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
)

// async_context.go gives node:async_hooks its execution context: every
// callback the engine's async runtime schedules (promise jobs, nextTick,
// setImmediate, timers) is wrapped so it runs inside the frame that was
// current when it was scheduled. A frame carries the async id, trigger
// id, resource object and the AsyncLocalStorage store map (an opaque JS
// value owned by the async_hooks shim).
//
// Known gaps, both needing engine support to close:
//   - The engine schedules a promise's reaction jobs when the promise
//     settles, not when then()/await registers them, so a reaction
//     inherits the context of whatever settled the promise. That is the
//     same context in the usual case (a timer or callback created inside
//     run() settles it).
//   - Work a host goroutine schedules has no context of its own. While the
//     VM thread is parked waiting for events that is detected exactly and
//     such work starts in the root context; but a goroutine scheduling
//     while the VM thread is busy cannot be told apart from the VM thread
//     itself cheaply (identifying the goroutine means unwinding through
//     the interpreter loop, ~100us per call), so it inherits the frame
//     running at that moment.

type asyncFrame struct {
	id       int64
	trigger  int64
	kind     string
	store    vm.Value // the ALS store map, or Undefined
	resource vm.Value // lazily created executionAsyncResource() object
}

type asyncContextRuntime struct {
	prt.AsyncRuntime
	vmInst  *vm.VM
	enabled atomic.Bool
	hooks   atomic.Bool
	parked  atomic.Bool // the VM thread is blocked waiting for events
	inHook  bool
	// For loopTimes, in nanoseconds since processStartTime.
	loopStart, waitingSince, idle atomic.Int64
	cur                           atomic.Pointer[asyncFrame]
	nextID                        atomic.Int64
	// dispatch is the shim's hook dispatcher: (event, asyncId, type,
	// triggerAsyncId, resource).
	dispatch vm.Value
	// microtasksFirst makes the next RunNextTicks drain microtasks first:
	// set for an ES module entry, whose evaluation Node runs as a promise
	// job, so its microtasks settle before its nextTicks run.
	microtasksFirst atomic.Bool
	// sweepForced makes the next loop turn clear native exports leaked
	// into globals by the entry module's own imports (see
	// native_export_globals.go).
	sweepForced atomic.Bool
}

func (r *asyncContextRuntime) WaitForIdleProgress() {
	r.wait(r.AsyncRuntime.WaitForIdleProgress)
}

func (r *asyncContextRuntime) WaitForExternalOp() {
	r.wait(r.AsyncRuntime.WaitForExternalOp)
}

func (r *asyncContextRuntime) wait(forWork func()) {
	start := time.Since(processStartTime)
	r.waitingSince.Store(int64(start))
	r.parked.Store(true)
	forWork()
	r.parked.Store(false)
	r.waitingSince.Store(0)
	r.idle.Add(int64(time.Since(processStartTime) - start))
}

// loopTimes is how long the thread has been waiting for events and how long
// it has been running, in milliseconds, since loopStart. Safe from any
// goroutine.
func (r *asyncContextRuntime) loopTimes() (idle, active float64) {
	start := r.loopStart.Load()
	if start == 0 {
		return 0, 0
	}
	now := int64(time.Since(processStartTime))
	waited := r.idle.Load()
	if since := r.waitingSince.Load(); since > 0 {
		waited += now - since
	}
	waited = min(waited, now-start)
	return float64(waited) / 1e6, float64(now-start-waited) / 1e6
}

// startLoopClock begins the time loopTimes counts.
func (r *asyncContextRuntime) startLoopClock() {
	r.idle.Store(0)
	r.loopStart.CompareAndSwap(0, int64(time.Since(processStartTime)))
}

func (r *asyncContextRuntime) wrap(kind string, cb func()) func() {
	if !r.enabled.Load() {
		return cb
	}
	parent := r.cur.Load()
	store, trigger := parent.store, parent.id
	if r.parked.Load() {
		// Only a host goroutine can be scheduling while the VM is parked.
		store, trigger = vm.Undefined, 1
	}
	f := &asyncFrame{id: r.nextID.Add(1), trigger: trigger, kind: kind, store: store, resource: vm.Undefined}
	// Hooks only ever run on the VM thread, so init is reported when the
	// callback starts rather than when (possibly off-thread) it's queued.
	return func() {
		prev := r.cur.Swap(f)
		fire := r.hooks.Load()
		if fire {
			r.emit("init", f)
			r.emit("before", f)
		}
		cb()
		if fire {
			r.emit("after", f)
			r.emit("destroy", f)
		}
		r.cur.Store(prev)
	}
}

// resourceCallbacks is for a long-lived resource made now, such as a file
// watcher, whose callbacks the host queues from its own goroutines: the
// returned function queues one of them, to run on the VM thread in the async
// context of this moment.
func resourceCallbacks(vmInst *vm.VM, kind string) func(cb func()) {
	rt := vmInst.GetAsyncRuntime()
	r, ok := rt.(*asyncContextRuntime)
	if !ok || !r.enabled.Load() {
		return func(cb func()) { scheduleBound(rt, cb) }
	}
	parent := r.cur.Load()
	f := &asyncFrame{id: r.nextID.Add(1), trigger: parent.id, kind: kind, store: parent.store, resource: vm.Undefined}
	if r.hooks.Load() {
		r.emit("init", f)
	}
	return func(cb func()) { scheduleBound(rt, func() { r.runIn(f, cb) }) }
}

// bindAsyncContext returns cb wrapped to run in the current async context,
// for host code that dispatches several JS callbacks from one runtime job.
func bindAsyncContext(rt prt.AsyncRuntime, kind string, cb func()) func() {
	if r, ok := rt.(*asyncContextRuntime); ok {
		return r.wrap(kind, cb)
	}
	return cb
}

func (r *asyncContextRuntime) emit(event string, f *asyncFrame) {
	// Work a hook itself schedules is not reported back to the hooks.
	if !r.dispatch.IsCallable() || r.inHook {
		return
	}
	r.inHook = true
	defer func() { r.inHook = false }()
	_, _ = r.vmInst.Call(r.dispatch, vm.Undefined, []vm.Value{
		vm.NewString(event), vm.NumberValue(float64(f.id)), vm.NewString(f.kind),
		vm.NumberValue(float64(f.trigger)), r.resourceOf(f),
	})
}

// newResource makes the frame of a long-lived resource (a MessagePort, a
// Worker) and reports it to the hooks.
func (r *asyncContextRuntime) newResource(kind string, resource vm.Value) *asyncFrame {
	f := &asyncFrame{id: r.nextID.Add(1), trigger: r.cur.Load().id, kind: kind, store: vm.Undefined, resource: resource}
	if r.hooks.Load() {
		r.emit("init", f)
	}
	return f
}

// runIn runs one callback of the resource f stands for.
func (r *asyncContextRuntime) runIn(f *asyncFrame, cb func()) {
	prev := r.cur.Swap(f)
	defer r.cur.Store(prev)
	if !r.hooks.Load() {
		cb()
		return
	}
	r.emit("before", f)
	cb()
	r.emit("after", f)
}

// destroyResource reports the end of f to the hooks.
func (r *asyncContextRuntime) destroyResource(f *asyncFrame) {
	if r.hooks.Load() {
		r.emit("destroy", f)
	}
}

// contextRuntime is the runtime of a VM as host.New set it up.
func contextRuntime(vmInst *vm.VM) *asyncContextRuntime {
	return vmInst.GetAsyncRuntime().(*asyncContextRuntime)
}

// runTicks empties the nextTick and microtask queues, as Node does when a
// callback returns to the event loop.
func (r *asyncContextRuntime) runTicks() {
	for i := 0; i < 10000 && !r.vmInst.Cancelled(); i++ {
		ticks := r.RunNextTicks()
		if micro := r.RunUntilIdle(); !ticks && !micro {
			break
		}
	}
}

func (r *asyncContextRuntime) resourceOf(f *asyncFrame) vm.Value {
	if f.resource.IsUndefined() {
		f.resource = vm.NewObject(r.vmInst.ObjectPrototype)
	}
	return f.resource
}

func (r *asyncContextRuntime) ScheduleMicrotask(cb func()) {
	r.AsyncRuntime.ScheduleMicrotask(r.wrap("PROMISE", cb))
}

// contextMicrotasks is the job queue of one realm (vm.Realm.Microtasks), whose
// jobs run in the async context they were queued in.
type contextMicrotasks struct {
	*prt.MicrotaskQueue
	rt prt.AsyncRuntime
}

func (q *contextMicrotasks) ScheduleMicrotask(cb func()) {
	q.MicrotaskQueue.ScheduleMicrotask(bindAsyncContext(q.rt, "PROMISE", cb))
}

// RunUntilIdle drains the microtask queue to empty, including microtasks
// queued while it runs. paserati's runtime runs one snapshot per call and
// its loop runs process.nextTick callbacks between calls, so a tick queued
// in a promise callback ran ahead of the rest of the promise chain; Node
// (processTicksAndRejections) runs ticks only once microtasks are drained.
// The batch cap returns control so a cancelled VM can stop a job that
// keeps queueing jobs.
func (r *asyncContextRuntime) RunUntilIdle() bool {
	ran := false
	for i := 0; i < 10000 && r.AsyncRuntime.RunUntilIdle(); i++ {
		ran = true
	}
	return ran
}

// RunNextTicks runs the nextTick queue, after the microtask queue when
// microtasksFirst is set.
func (r *asyncContextRuntime) RunNextTicks() bool {
	if r.sweepForced.Swap(false) {
		sweepNativeExportGlobals(r.vmInst, true)
	}
	if r.microtasksFirst.Swap(false) && r.RunUntilIdle() {
		return true
	}
	return r.AsyncRuntime.RunNextTicks()
}

// PrepareESMEntry is called before running an ES module as the program's
// entry point: like Node, its microtasks run before its nextTicks.
func PrepareESMEntry(p *driver.Paserati) {
	if r, ok := p.GetVM().GetAsyncRuntime().(*asyncContextRuntime); ok {
		r.microtasksFirst.Store(true)
		r.sweepForced.Store(true)
	}
}

// A loop turn that runs timers or immediates may follow an import() that
// loaded modules; clear any native exports that leaked into globals.
func (r *asyncContextRuntime) RunMacrotasks() bool {
	sweepNativeExportGlobals(r.vmInst, false)
	return r.AsyncRuntime.RunMacrotasks()
}

func (r *asyncContextRuntime) RunDueTimers() bool {
	sweepNativeExportGlobals(r.vmInst, false)
	return r.AsyncRuntime.RunDueTimers()
}

func (r *asyncContextRuntime) ScheduleNextTick(cb func()) {
	r.AsyncRuntime.ScheduleNextTick(r.wrap("TickObject", cb))
}
func (r *asyncContextRuntime) ScheduleMacrotask(cb func()) {
	r.AsyncRuntime.ScheduleMacrotask(r.wrap("Immediate", cb))
}
func (r *asyncContextRuntime) ScheduleTimer(d time.Duration, cb func()) uint64 {
	return r.AsyncRuntime.ScheduleTimer(d, r.wrap("Timeout", cb))
}
func (r *asyncContextRuntime) ScheduleUnrefTimer(d time.Duration, cb func()) uint64 {
	return r.AsyncRuntime.ScheduleUnrefTimer(d, r.wrap("Timeout", cb))
}

// asyncContextInitializer wraps the VM's async runtime before any other
// initializer can capture it (process.nextTick, timers and others keep
// the runtime they saw at init time).
type asyncContextInitializer struct{ options *sessionOptions }

func (asyncContextInitializer) Name() string                          { return "noderati-async-context" }
func (asyncContextInitializer) Priority() int                         { return -1000 }
func (asyncContextInitializer) InitTypes(*builtins.TypeContext) error { return nil }
func (i asyncContextInitializer) InitRuntime(ctx *builtins.RuntimeContext) error {
	vmInst := ctx.VM
	if _, ok := vmInst.GetAsyncRuntime().(*asyncContextRuntime); ok {
		return nil
	}
	processStateFor(vmInst).options = i.options
	r := &asyncContextRuntime{AsyncRuntime: vmInst.GetAsyncRuntime(), vmInst: vmInst, dispatch: vm.Undefined}
	r.nextID.Store(1)
	r.cur.Store(&asyncFrame{id: 1, trigger: 0, store: vm.Undefined, resource: vm.Undefined})
	vmInst.SetAsyncRuntime(r)
	return nil
}

// installAsyncContextAPI exposes the frame operations to the async_hooks
// shim as globalThis.__noderatiAsyncContext.
func installAsyncContextAPI(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	r, ok := vmInst.GetAsyncRuntime().(*asyncContextRuntime)
	if !ok {
		return
	}
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok || gt.AsPlainObject() == nil {
		return
	}
	api := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	fn := func(name string, arity int, f func(args []vm.Value) vm.Value) {
		api.SetOwn(name, vm.NewNativeFunction(arity, false, name, func(args []vm.Value) (vm.Value, error) {
			return f(args), nil
		}))
	}
	fn("enable", 0, func(_ []vm.Value) vm.Value {
		r.enabled.Store(true)
		return vm.Undefined
	})
	fn("getStore", 0, func(_ []vm.Value) vm.Value { return r.cur.Load().store })
	// setStore replaces the current frame (frames are immutable once
	// captured by scheduled callbacks) and returns the previous one's
	// handle, for restoreFrame.
	fn("setStore", 1, func(args []vm.Value) vm.Value {
		cur := r.cur.Load()
		next := *cur
		next.store = argAt(args, 0)
		r.cur.Store(&next)
		return vm.Undefined
	})
	fn("startLoopClock", 0, func([]vm.Value) vm.Value {
		r.startLoopClock()
		return vm.Undefined
	})
	fn("loopTimes", 0, func([]vm.Value) vm.Value {
		idle, active := r.loopTimes()
		return vm.NewArrayWithArgs([]vm.Value{vm.NumberValue(idle), vm.NumberValue(active)})
	})
	fn("executionAsyncId", 0, func(_ []vm.Value) vm.Value { return vm.NumberValue(float64(r.cur.Load().id)) })
	fn("triggerAsyncId", 0, func(_ []vm.Value) vm.Value { return vm.NumberValue(float64(r.cur.Load().trigger)) })
	fn("executionAsyncResource", 0, func(_ []vm.Value) vm.Value { return r.resourceOf(r.cur.Load()) })
	fn("newAsyncId", 0, func(_ []vm.Value) vm.Value { return vm.NumberValue(float64(r.nextID.Add(1))) })
	fn("setHooks", 1, func(args []vm.Value) vm.Value {
		r.dispatch = argAt(args, 0)
		r.hooks.Store(r.dispatch.IsCallable())
		if r.dispatch.IsCallable() {
			r.enabled.Store(true)
		}
		return vm.Undefined
	})
	// runInFrame(id, trigger, store, resource, fn, thisArg, args): what
	// AsyncResource.runInAsyncScope and the bind helpers run inside.
	api.SetOwn("runInFrame", vm.NewNativeFunction(7, false, "runInFrame", func(args []vm.Value) (vm.Value, error) {
		f := &asyncFrame{
			id: int64(argAt(args, 0).ToFloat()), trigger: int64(argAt(args, 1).ToFloat()),
			kind: "AsyncResource", store: argAt(args, 2), resource: argAt(args, 3),
		}
		var callArgs []vm.Value
		if a := argAt(args, 6); a.Type() == vm.TypeArray {
			arr := a.AsArray()
			for i := 0; i < arr.Length(); i++ {
				callArgs = append(callArgs, arr.Get(i))
			}
		}
		prev := r.cur.Swap(f)
		defer r.cur.Store(prev)
		return vmInst.Call(argAt(args, 4), argAt(args, 5), callArgs)
	}))
	gt.AsPlainObject().SetOwnNonEnumerable("__noderatiAsyncContext", vm.NewValueFromPlainObject(api))
}
