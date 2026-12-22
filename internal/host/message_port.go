package host

import (
	_ "embed"
	"sync"
	"sync/atomic"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// message_port.go is MessagePort's native half. A port is two objects, as in
// Node: portData is the end of a channel with its queue of messages, which
// belongs to no thread, and messagePort is the object through which one
// thread uses it. Transferring a port detaches the first from the second and
// puts it into the message.

//go:embed message_port.js
var messagePortShim string

const messagePortShimSpec = "noderati-internal:messaging"

func init() { registerJSShim(messagePortShimSpec, messagePortShim) }

// portGroup are the ports that hear each other: the two ends of a channel, or
// all BroadcastChannels of one name.
type portGroup struct {
	mu    sync.Mutex
	ports []*portData
	key   *broadcastKey // of a BroadcastChannel
}

// broadcastKey names a BroadcastChannel. Channels are scoped to one main
// thread and its workers, so separate host sessions in one Go process never
// hear each other.
type broadcastKey struct {
	root *threadState
	name string
}

var (
	broadcastMu     sync.Mutex
	broadcastGroups = map[broadcastKey]*portGroup{}
)

type portData struct {
	group *portGroup

	mu      sync.Mutex
	queue   []*message
	owner   *messagePort // nil while the port is in transit
	arrived *sync.Cond   // set once wait is used
	gone    bool         // disentangled
}

// disentangle closes this end. The other end of a channel gets a last
// message that closes it too, after those already sent.
func (d *portData) disentangle() {
	g := d.group
	if g.key != nil {
		broadcastMu.Lock()
	}
	g.mu.Lock()
	var others []*portData
	for i, p := range g.ports {
		if p == d {
			g.ports = append(g.ports[:i:i], g.ports[i+1:]...)
			others = g.ports
			break
		}
	}
	if g.key != nil {
		if len(g.ports) == 0 && broadcastGroups[*g.key] == g {
			delete(broadcastGroups, *g.key)
		}
		broadcastMu.Unlock()
		others = nil
	}
	g.mu.Unlock()
	d.mu.Lock()
	queue := d.queue
	d.queue, d.owner, d.gone = nil, nil, true
	if d.arrived != nil {
		d.arrived.Broadcast()
	}
	d.mu.Unlock()
	for _, p := range others {
		p.push(&message{end: true})
	}
	for _, m := range queue {
		m.discard()
	}
}

func (d *portData) push(m *message) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.gone {
		return
	}
	d.queue = append(d.queue, m)
	if d.owner != nil {
		d.owner.wake()
	}
	if d.arrived != nil {
		d.arrived.Broadcast()
	}
}

// post sends m to the other ports of the group.
func (d *portData) post(m *message) {
	g := d.group
	g.mu.Lock()
	var others []*portData
	for _, p := range g.ports {
		if p != d {
			others = append(others, p)
		}
	}
	g.mu.Unlock()
	m.broadcast = len(others) > 1
	for _, p := range others {
		p.push(m)
	}
	if len(others) == 0 {
		m.discard()
	}
}

// next takes the oldest message. Unless force is set, it leaves messages
// alone that nobody listens for; the one that ends the channel always counts.
func (d *portData) next(receiving bool) *message {
	d.mu.Lock()
	defer d.mu.Unlock()
	if len(d.queue) == 0 || (!receiving && !d.queue[0].end) {
		return nil
	}
	m := d.queue[0]
	d.queue[0] = nil
	d.queue = d.queue[1:]
	return m
}

// wait takes the oldest message, waiting for one to come. It returns nil when
// the other end is gone.
func (d *portData) wait() *message {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.arrived == nil {
		d.arrived = sync.NewCond(&d.mu)
	}
	for len(d.queue) == 0 && !d.gone {
		d.arrived.Wait()
	}
	if d.gone || d.queue[0].end {
		return nil
	}
	m := d.queue[0]
	d.queue = d.queue[1:]
	return m
}

func newPortPair() (a, b *portData) {
	g := &portGroup{}
	a, b = &portData{group: g}, &portData{group: g}
	g.ports = []*portData{a, b}
	return a, b
}

func openBroadcast(root *threadState, name string) *portData {
	key := broadcastKey{root, name}
	broadcastMu.Lock()
	defer broadcastMu.Unlock()
	g := broadcastGroups[key]
	if g == nil {
		g = &portGroup{key: &key}
		broadcastGroups[key] = g
	}
	d := &portData{group: g}
	g.mu.Lock()
	g.ports = append(g.ports, d)
	g.mu.Unlock()
	return d
}

// messagePort is used by its thread only, except for wake.
type messagePort struct {
	ts  *threadState
	ctx *vmContext // the port was moved to
	obj vm.Value
	// data is nil once the port is closed or was transferred.
	data      *portData
	receiving bool
	closing   bool // close was called; what is queued is still delivered
	refed     bool
	held      bool
	frame     *asyncFrame
	awake     atomic.Bool
	unrefed   atomic.Bool // !refed, for wake
}

func portOf(v vm.Value) *messagePort {
	if v.Type() != vm.TypeObject {
		return nil
	}
	p, _ := v.AsPlainObject().InternalSlots().(*messagePort)
	return p
}

// newPort makes the MessagePort object for d in this thread.
func (ts *threadState) newPort(d *portData, ctx *vmContext) (*messagePort, error) {
	vmInst := ts.p.GetVM()
	p := &messagePort{ts: ts, ctx: ctx, data: d}
	p.unrefed.Store(true)
	proto, err := ts.messaging.get("portPrototype")
	if err != nil {
		return nil, err
	}
	if ctx != nil {
		api, err := ts.contextMessaging(ctx)
		if err != nil {
			return nil, err
		}
		proto, _ = api.AsPlainObject().GetOwn("portPrototype")
	}
	obj := vm.NewObject(proto).AsPlainObject()
	obj.SetInternalSlots(p)
	p.obj = vm.NewValueFromPlainObject(obj)
	if ctx == nil {
		initPort, err := ts.messaging.get("initPort")
		if err != nil {
			return nil, err
		}
		if _, err := vmInst.Call(initPort, vm.Undefined, []vm.Value{p.obj}); err != nil {
			return nil, err
		}
	}
	p.frame = contextRuntime(vmInst).newResource("MESSAGEPORT", p.obj)
	if ts.worker != nil {
		ts.ports[p] = true
	}
	d.mu.Lock()
	d.owner = p
	if len(d.queue) > 0 {
		p.wake()
	}
	d.mu.Unlock()
	return p, nil
}

// wake has the owner's thread look at the queue. Any goroutine may call it.
func (p *messagePort) wake() {
	if !p.awake.CompareAndSwap(false, true) {
		return
	}
	rt := rawRuntime(p.ts.p.GetVM().GetAsyncRuntime())
	if p.unrefed.Load() {
		// Messages for a port that is not ref'd do not keep a program running.
		rt.ScheduleUnrefTimer(0, p.receive)
		return
	}
	rt.ScheduleMacrotask(p.receive)
}

// receive delivers the messages in the queue, but not forever: a listener may
// be sending new ones all the time, and timers want their turn.
func (p *messagePort) receive() {
	p.awake.Store(false)
	if p.data == nil {
		return
	}
	p.data.mu.Lock()
	limit := max(len(p.data.queue), 1000)
	p.data.mu.Unlock()
	rt := contextRuntime(p.ts.p.GetVM())
	for p.data != nil && !p.ts.stopping() {
		if limit--; limit < 0 {
			p.wake()
			return
		}
		m := p.data.next(p.receiving)
		if m == nil {
			return
		}
		if m.end {
			p.close()
			return
		}
		p.deliver(m)
		rt.runTicks()
	}
}

// drain delivers what is in the queue now, whether or not anyone started the
// port: what a worker sent before it ended.
func (p *messagePort) drain() {
	for p.data != nil && !p.ts.stopping() {
		m := p.data.next(true)
		if m == nil || m.end {
			return
		}
		p.deliver(m)
	}
}

func (p *messagePort) deliver(m *message) {
	vmInst := p.ts.p.GetVM()
	contextRuntime(vmInst).runIn(p.frame, func() {
		p.inRealm(func() {
			value, ports, err := p.ts.materialize(m, p.ctx)
			kind := "message"
			if err != nil {
				kind, value, ports = "messageerror", vmInst.ExceptionValueFromError(err), nil
			}
			emit, err := p.ts.portFunction(p.ctx, "emitMessage")
			if err == nil {
				_, err = vmInst.Call(emit, p.obj, []vm.Value{value, vmInst.NewArrayFromSlice(ports), vm.NewString(kind)})
			}
			if err != nil {
				reportUncaughtCallbackException(vmInst, err)
			}
		})
	})
}

func (p *messagePort) inRealm(fn func()) {
	if p.ctx != nil {
		p.ctx.in(fn)
		return
	}
	inMainRealm(p.ts.p.GetVM(), fn)
}

func (p *messagePort) updateHold() {
	want := p.refed && p.data != nil && !p.closing
	p.unrefed.Store(!p.refed)
	rt := rawRuntime(p.ts.p.GetVM().GetAsyncRuntime())
	if want && !p.held {
		rt.BeginExternalOp()
	} else if !want && p.held {
		rt.EndExternalOp()
	}
	p.held = want
}

func (p *messagePort) setRef(on bool) {
	p.refed = on
	p.updateHold()
	if on && p.held && p.awake.Load() {
		// The wake-up may be waiting on a timer that does not count.
		rawRuntime(p.ts.p.GetVM().GetAsyncRuntime()).ScheduleMacrotask(p.receive)
	}
}

func (p *messagePort) start() {
	p.receiving = true
	if p.data == nil {
		return
	}
	p.data.mu.Lock()
	defer p.data.mu.Unlock()
	if len(p.data.queue) > 0 {
		p.wake()
	}
}

// open reports whether the port can still be used.
func (p *messagePort) open() bool { return p.data != nil && !p.closing }

// detach takes the channel's end away from this object, which is closed.
func (p *messagePort) detach() *portData {
	d := p.data
	d.mu.Lock()
	d.owner = nil
	d.mu.Unlock()
	p.data = nil
	p.closing = true
	p.updateHold()
	p.later(p.closed)
	return d
}

func (p *messagePort) close() {
	if !p.open() {
		return
	}
	p.closing = true
	p.updateHold()
	p.later(func() {
		p.end()
		p.closed()
	})
}

// end gives up the channel at once, without telling anyone in this thread.
func (p *messagePort) end() {
	delete(p.ts.ports, p)
	if d := p.data; d != nil {
		p.data = nil
		d.disentangle()
	}
}

func (p *messagePort) later(fn func()) {
	rawRuntime(p.ts.p.GetVM().GetAsyncRuntime()).ScheduleMacrotask(fn)
}

func (p *messagePort) closed() {
	delete(p.ts.ports, p)
	if p.ts.stopping() {
		return
	}
	vmInst := p.ts.p.GetVM()
	rt := contextRuntime(vmInst)
	if p.ctx == nil {
		rt.runIn(p.frame, func() {
			emit, err := p.ts.messaging.get("emitClose")
			if err == nil {
				_, err = vmInst.Call(emit, p.obj, nil)
			}
			if err != nil {
				reportUncaughtCallbackException(vmInst, err)
			}
		})
	}
	rt.destroyResource(p.frame)
}

// --- ports in vm contexts ---

// contextMessagingScript makes what a port moved to a vm context needs from
// that context: classes and functions of its own realm.
const contextMessagingScript = `(function (native) {
  class DOMException extends Error {
    #name;
    constructor(message = "", name = "Error") {
      super(message);
      this.#name = String(name);
    }
    get name() { return this.#name; }
    get code() { return this.#name === "DataCloneError" ? 25 : 0; }
  }
  function transferList(list) {
    if (list === undefined || list === null) return [];
    if (typeof list === "object" && typeof list[Symbol.iterator] !== "function") list = list.transfer;
    return list === undefined ? [] : [...list];
  }
  class MessagePort {
    constructor() { throw new TypeError("Illegal constructor"); }
    postMessage(value, list) {
      if (arguments.length === 0) throw new TypeError("Not enough arguments to MessagePort.postMessage");
      native.post(this, value, transferList(list));
    }
    start() { native.start(this); }
    close() { native.close(this); }
    drain() { native.drain(this); }
    ref() { native.setRef(this, true); }
    unref() { native.setRef(this, false); }
    hasRef() { return native.hasRef(this); }
  }
  class MessageEvent {
    constructor(data, target, type, ports) {
      this.data = data;
      this.target = target;
      this.type = type;
      this.ports = ports;
    }
  }
  function emitMessage(data, ports, type) {
    const handler = type === "message" ? this.onmessage : this.onmessageerror;
    if (typeof handler === "function") handler.call(this, new MessageEvent(data, this, type, ports));
  }
  return { __proto__: null, DOMException, portPrototype: MessagePort.prototype, emitMessage };
})`

func (ts *threadState) contextMessaging(ctx *vmContext) (api vm.Value, err error) {
	if api, ok := ts.contexts[ctx]; ok {
		return api, nil
	}
	ctx.in(func() {
		fn, errs := ts.p.RunScript(contextMessagingScript, "noderati:context-messaging")
		if len(errs) > 0 {
			err = errs[0]
			return
		}
		api, err = ts.p.GetVM().Call(fn, vm.Undefined, []vm.Value{ts.portNative})
	})
	if err == nil {
		ts.contexts[ctx] = api
	}
	return api, err
}

func (ts *threadState) portFunction(ctx *vmContext, name string) (vm.Value, error) {
	if ctx == nil {
		return ts.messaging.get(name)
	}
	api, err := ts.contextMessaging(ctx)
	if err != nil {
		return vm.Undefined, err
	}
	fn, _ := api.AsPlainObject().GetOwn(name)
	return fn, nil
}

// domException is the DOMException of the running code's realm.
func (ts *threadState) domException() vm.Value {
	vmInst := ts.p.GetVM()
	for ctx, api := range ts.contexts {
		if ctx.realm != nil && ctx.realm == vmInst.CurrentRealm() {
			ctor, _ := api.AsPlainObject().GetOwn("DOMException")
			return ctor
		}
	}
	ctor, _ := globalValue(vmInst, "DOMException")
	return ctor
}

// --- the natives of message_port.js ---

func (ts *threadState) installPortNatives() {
	vmInst := ts.p.GetVM()
	native := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	fn := func(name string, f func(args []vm.Value) (vm.Value, error)) {
		native.SetOwn(name, vm.NewNativeFunction(0, true, name, f))
	}
	// Methods called on something else, or on a closed port, do nothing.
	method := func(name string, f func(p *messagePort, args []vm.Value) (vm.Value, error)) {
		fn(name, func(args []vm.Value) (vm.Value, error) {
			p := portOf(argAt(args, 0))
			if p == nil {
				return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_THIS", `Value of "this" must be of type MessagePort`)
			}
			return f(p, args[1:])
		})
	}
	native.SetOwn("cloneSymbol", ts.cloneSymbol)
	native.SetOwn("transferSymbol", ts.transferSymbol)
	native.SetOwn("restorers", vm.NewObject(vm.Null))
	native.SetOwn("deserializeSymbol", ts.deserializeSymbol)
	fn("isPort", func(args []vm.Value) (vm.Value, error) {
		return vm.BooleanValue(portOf(argAt(args, 0)) != nil), nil
	})
	fn("loadInternal", func(args []vm.Value) (vm.Value, error) {
		return (&lazyJSModule{p: ts.p, spec: argAt(args, 0).ToString()}).get("default")
	})
	// fdMoved(fd, here) says that a FileHandle left for another thread, or
	// came from one.
	fn("fdMoved", func(args []vm.Value) (vm.Value, error) {
		if fd := int64(argAt(args, 0).ToFloat()); ts.worker != nil && ts.worker.tracksFds {
			if argAt(args, 1).IsTruthy() {
				ts.fds[fd] = true
			} else {
				delete(ts.fds, fd)
			}
		}
		return vm.Undefined, nil
	})
	fn("isOpen", func(args []vm.Value) (vm.Value, error) {
		return vm.BooleanValue(portOf(argAt(args, 0)).open()), nil
	})
	fn("channel", func([]vm.Value) (vm.Value, error) {
		a, b := newPortPair()
		pa, err := ts.newPort(a, nil)
		if err != nil {
			return vm.Undefined, err
		}
		pb, err := ts.newPort(b, nil)
		if err != nil {
			return vm.Undefined, err
		}
		return vm.NewArrayWithArgs([]vm.Value{pa.obj, pb.obj}), nil
	})
	fn("broadcast", func(args []vm.Value) (vm.Value, error) {
		p, err := ts.newPort(openBroadcast(ts.root, argAt(args, 0).ToString()), nil)
		if err != nil {
			return vm.Undefined, err
		}
		return p.obj, nil
	})
	method("post", func(p *messagePort, args []vm.Value) (vm.Value, error) {
		m, err := ts.serialize(argAt(args, 0), transferItems(argAt(args, 1)), p)
		if err != nil {
			return vm.Undefined, err
		}
		if !p.open() {
			m.discard()
			return vm.Undefined, nil
		}
		for _, h := range m.hosts {
			if h.port != nil && h.port.group == p.data.group {
				m.discard()
				if warn, err := ts.messaging.get("warnLostChannel"); err == nil {
					_, _ = vmInst.Call(warn, vm.Undefined, nil)
				}
				return vm.True, nil
			}
		}
		p.data.post(m)
		return vm.True, nil
	})
	method("start", func(p *messagePort, _ []vm.Value) (vm.Value, error) {
		p.start()
		return vm.Undefined, nil
	})
	method("stop", func(p *messagePort, _ []vm.Value) (vm.Value, error) {
		p.receiving = false
		return vm.Undefined, nil
	})
	method("drain", func(p *messagePort, _ []vm.Value) (vm.Value, error) {
		p.drain()
		return vm.Undefined, nil
	})
	method("close", func(p *messagePort, _ []vm.Value) (vm.Value, error) {
		p.close()
		return vm.Undefined, nil
	})
	method("setRef", func(p *messagePort, args []vm.Value) (vm.Value, error) {
		if p.open() {
			p.setRef(argAt(args, 0).IsTruthy())
		}
		return vm.Undefined, nil
	})
	method("hasRef", func(p *messagePort, _ []vm.Value) (vm.Value, error) {
		if !p.open() {
			return vm.Undefined, nil
		}
		return vm.BooleanValue(p.refed), nil
	})
	// receive takes one message: [value], or undefined if there is none.
	take := func(p *messagePort, m *message) (vm.Value, error) {
		if m == nil {
			return vm.Undefined, nil
		}
		if m.end {
			p.close()
			return vm.Undefined, nil
		}
		value, _, err := ts.materialize(m, p.ctx)
		return vm.NewArrayWithArgs([]vm.Value{value}), err
	}
	method("receive", func(p *messagePort, _ []vm.Value) (vm.Value, error) {
		if p.data == nil {
			return vm.Undefined, nil
		}
		return take(p, p.data.next(true))
	})
	// wait is receive, but waits for a message without running the event
	// loop. It returns undefined once the other end is gone.
	method("wait", func(p *messagePort, _ []vm.Value) (vm.Value, error) {
		if p.data == nil {
			return vm.Undefined, nil
		}
		return take(p, p.data.wait())
	})
	// moveToContext returns the port as an object of a vm context, or
	// undefined if sandbox is not one.
	method("moveToContext", func(p *messagePort, args []vm.Value) (vm.Value, error) {
		ctx := vmContextOf(argAt(args, 0))
		if ctx == nil {
			return vm.Undefined, nil
		}
		if !p.open() {
			return vm.Undefined, newErrorWithProps(vmInst, "Error", "Cannot send data on closed MessagePort", "code", "ERR_CLOSED_MESSAGE_PORT")
		}
		moved, err := ts.newPort(p.detach(), ctx)
		if err != nil {
			return vm.Undefined, err
		}
		return moved.obj, nil
	})
	mark := func(name string, set vm.Value, used *bool) {
		fn(name, func(args []vm.Value) (vm.Value, error) {
			if set.AsWeakSet().Add(argAt(args, 0)) {
				*used = true
			}
			return vm.Undefined, nil
		})
	}
	var ignored bool
	mark("markUntransferable", ts.untransferable, &ignored)
	mark("markUncloneable", ts.uncloneable, &ts.marksUncloneable)
	fn("isUntransferable", func(args []vm.Value) (vm.Value, error) {
		return vm.BooleanValue(ts.untransferable.AsWeakSet().Has(argAt(args, 0))), nil
	})
	fn("structuredClone", func(args []vm.Value) (vm.Value, error) {
		m, err := ts.serialize(argAt(args, 0), transferItems(argAt(args, 1)), nil)
		if err != nil {
			return vm.Undefined, err
		}
		value, _, err := ts.materialize(m, nil)
		return value, err
	})
	ts.portNative = vm.NewValueFromPlainObject(native)
	vmInst.GlobalObject.SetOwnNonEnumerable("__noderatiMessaging", ts.portNative)
}

func transferItems(list vm.Value) []vm.Value {
	if list.Type() != vm.TypeArray {
		return nil
	}
	return arrayValues(list.AsArray())
}

func globalValue(vmInst *vm.VM, name string) (vm.Value, bool) {
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok {
		return vm.Undefined, false
	}
	gobj := gt.AsPlainObject()
	if gobj == nil {
		return vm.Undefined, false
	}
	v, ok := gobj.GetOwn(name)
	return v, ok && !v.IsUndefined()
}

// installLazyGlobal defines a global whose value is an export of a shim,
// which is loaded when the global is first read.
func installLazyGlobal(vmInst *vm.VM, name string, lazy *lazyJSModule) {
	g := vmInst.GlobalObject
	no, yes := false, true
	replace := func(v vm.Value) {
		g.DeleteOwn(name)
		g.SetOwnNonEnumerable(name, v)
	}
	g.DefineAccessorProperty(name, vm.NewNativeFunction(0, false, "get "+name, func([]vm.Value) (vm.Value, error) {
		v, err := lazy.get(name)
		if err == nil {
			replace(v)
		}
		return v, err
	}), true, vm.NewNativeFunction(1, false, "set "+name, func(args []vm.Value) (vm.Value, error) {
		replace(argAt(args, 0))
		return vm.Undefined, nil
	}), true, &no, &yes)
}

// installMessagingGlobals defines MessageChannel, MessagePort and
// BroadcastChannel and replaces the engine's structuredClone, which knows
// nothing of ports, transfer or Node's own cloneable objects.
func installMessagingGlobals(p *driver.Paserati) {
	vmInst := p.GetVM()
	ts := threadOf(vmInst)
	ts.installPortNatives()
	for _, name := range []string{"MessageChannel", "MessagePort", "BroadcastChannel"} {
		installLazyGlobal(vmInst, name, ts.messaging)
	}
	vmInst.CurrentRealm().SetGlobal("structuredClone", vm.NewNativeFunction(1, false, "structuredClone", func(args []vm.Value) (vm.Value, error) {
		fn, err := ts.messaging.get("structuredClone")
		if err != nil {
			return vm.Undefined, err
		}
		return vmInst.Call(fn, vm.Undefined, args)
	}))
}
