package host

import (
	"encoding/binary"
	"os"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// child_process_ipc.go implements the IPC channel behind
// child_process.fork() and of 'ipc' in spawn()'s stdio: a Unix socketpair
// whose child end is, by default, fd 3 in the child, announced through NODE_CHANNEL_FD/NODE_CHANNEL_SERIALIZATION_MODE
// exactly as real Node does. The wire formats are Node's own
// (lib/internal/child_process/serialization.js): "json" is one
// JSON.stringify'd message per line, "advanced" is a 4-byte big-endian
// length followed by a v8.serialize payload. The same code drives both
// ends: the ChildProcess object in the parent, process in the child.

// ipcDrivers lets the "advanced" serialization reach the JS v8 module.
var ipcDrivers sync.Map // *vm.VM -> *driver.Paserati

func registerIPCDriver(p *driver.Paserati) {
	if vmInst := p.GetVM(); vmInst != nil {
		ipcDrivers.Store(vmInst, p)
	}
}

type ipcWrite struct {
	data []byte
	done func(error)
}

type ipcChannel struct {
	vmInst    *vm.VM
	target    *vm.PlainObject
	file      *os.File
	fd        int
	mode      string
	hold      *keepAlive
	writes    chan ipcWrite
	connected bool
	started   bool
	explicit  bool // ref()/unref() was called: listener counting no longer applies
	isChild   bool
	pending   []byte
	// inflight counts writes queued to or being written by the writer
	// goroutine; while it is zero send() may write directly.
	inflight atomic.Int32
	// gone is set once 'disconnect' was emitted; onGone is what waits for it.
	gone   bool
	onGone func()
}

// whenGone runs fn once 'disconnect' was emitted.
func (c *ipcChannel) whenGone(fn func()) {
	if c.gone {
		fn()
		return
	}
	c.onGone = fn
}

// tryWrite is libuv's uv_try_write: one non-blocking write attempt on the
// socket, never waiting. It returns how many bytes went out; EAGAIN is
// not an error (0 bytes written).
func (c *ipcChannel) tryWrite(data []byte) (int, error) {
	rc, err := c.file.SyscallConn()
	if err != nil {
		return 0, nil
	}
	var n int
	var werr error
	if err := rc.Write(func(fd uintptr) bool {
		for {
			n, werr = syscall.Write(int(fd), data)
			if werr != syscall.EINTR {
				break
			}
		}
		return true
	}); err != nil {
		return 0, err
	}
	if werr == syscall.EAGAIN || werr == syscall.EWOULDBLOCK {
		return 0, nil
	}
	if n < 0 {
		n = 0
	}
	return n, werr
}

func (c *ipcChannel) jsonCall(method string, arg vm.Value) (vm.Value, error) {
	jsonVal, ok := c.vmInst.GetGlobal("JSON")
	if !ok {
		return vm.Undefined, nil
	}
	fn, err := c.vmInst.GetProperty(jsonVal, method)
	if err != nil {
		return vm.Undefined, err
	}
	return c.vmInst.Call(fn, jsonVal, []vm.Value{arg})
}

func (c *ipcChannel) v8Call(method string, arg vm.Value) (vm.Value, error) {
	pv, ok := ipcDrivers.Load(c.vmInst)
	if !ok {
		return vm.Undefined, newNodeTypeError(c.vmInst, "ERR_IPC_UNSUPPORTED", "advanced serialization is unavailable")
	}
	rec, err := pv.(*driver.Paserati).LoadModule("v8", ".")
	if err != nil {
		return vm.Undefined, err
	}
	fn, ok := rec.GetExportValues()[method]
	if !ok {
		if _, _, runErrs := pv.(*driver.Paserati).RunModuleWithValue("v8"); len(runErrs) == 0 {
			fn, ok = rec.GetExportValues()[method]
		}
	}
	if !ok {
		return vm.Undefined, newNodeTypeError(c.vmInst, "ERR_IPC_UNSUPPORTED", "v8."+method+" is unavailable")
	}
	return c.vmInst.Call(fn, vm.Undefined, []vm.Value{arg})
}

func (c *ipcChannel) encode(message vm.Value) ([]byte, error) {
	if c.mode == "advanced" {
		buf, err := c.v8Call("serialize", message)
		if err != nil {
			return nil, err
		}
		payload := valueToBytes(c.vmInst, buf)
		out := make([]byte, 4+len(payload))
		binary.BigEndian.PutUint32(out, uint32(len(payload)))
		copy(out[4:], payload)
		return out, nil
	}
	s, err := c.jsonCall("stringify", message)
	if err != nil {
		return nil, err
	}
	return []byte(s.ToString() + "\n"), nil
}

func (c *ipcChannel) startWriter() {
	go func() {
		rt := c.vmInst.GetAsyncRuntime()
		for w := range c.writes {
			_, err := c.file.Write(w.data)
			c.inflight.Add(-1)
			if w.done != nil {
				// The write request's oncomplete is an I/O callback.
				done, werr := w.done, err
				rt.ScheduleMacrotask(func() { done(werr) })
			}
			// Balances send()'s BeginExternalOp: like a libuv write
			// request, a message in flight keeps the loop alive.
			rt.EndExternalOp()
		}
		_ = c.file.Close()
	}()
}

// startReader begins pulling bytes off the socket. The child starts it
// lazily, once something listens: until then messages wait in the
// kernel buffer rather than being emitted with nobody to receive them.
func (c *ipcChannel) startReader() {
	if c.started {
		return
	}
	c.started = true
	rt := c.vmInst.GetAsyncRuntime()
	go func() {
		buf := make([]byte, 64*1024)
		for {
			n, err := c.file.Read(buf)
			if n > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				// Delivered from the I/O phase, as libuv's read callback
				// is: never ahead of nextTicks and promise jobs queued
				// by the code that is running now.
				rt.ScheduleMacrotask(func() { c.onData(chunk) })
			}
			if err != nil {
				rt.ScheduleMacrotask(c.onEOF)
				return
			}
		}
	}()
}

// deliver emits in the same tick onData runs in (itself a tick after the
// read): a message that arrived before the peer's EOF must be emitted
// before onEOF - queued behind it in the same order - marks the channel
// disconnected, or a send()-then-disconnect() from the peer would be lost.
func (c *ipcChannel) deliver(message vm.Value) {
	emitOnObject(c.vmInst, c.target, "message", message)
}

func (c *ipcChannel) onData(chunk []byte) {
	if !c.connected {
		return
	}
	c.pending = append(c.pending, chunk...)
	for {
		if c.mode == "advanced" {
			if len(c.pending) < 4 {
				return
			}
			size := int(binary.BigEndian.Uint32(c.pending))
			if len(c.pending) < 4+size {
				return
			}
			payload := append([]byte(nil), c.pending[4:4+size]...)
			c.pending = c.pending[4+size:]
			msg, err := c.v8Call("deserialize", wrapBuffer(c.vmInst, payload))
			if err != nil {
				reportUncaughtCallbackException(c.vmInst, err)
				continue
			}
			c.deliver(msg)
			continue
		}
		i := indexByte(c.pending, '\n')
		if i < 0 {
			return
		}
		line := string(c.pending[:i])
		c.pending = c.pending[i+1:]
		msg, err := c.jsonCall("parse", vm.NewString(line))
		if err != nil {
			reportUncaughtCallbackException(c.vmInst, err)
			continue
		}
		c.deliver(msg)
	}
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

func (c *ipcChannel) onEOF() {
	c.shutdown()
}

// shutdown marks the channel disconnected and emits 'disconnect' on the
// next tick, as Node's own finish() does.
func (c *ipcChannel) shutdown() {
	if !c.connected {
		return
	}
	c.connected = false
	c.target.SetOwn("connected", vm.False)
	close(c.writes)
	c.hold.release()
	c.vmInst.GetAsyncRuntime().ScheduleNextTick(func() {
		emitOnObject(c.vmInst, c.target, "disconnect")
		c.gone = true
		if c.onGone != nil {
			c.onGone()
		}
	})
}

func (c *ipcChannel) channelClosedError(code, message string) vm.Value {
	errVal := newJSError(c.vmInst, message)
	if obj := errVal.AsPlainObject(); obj != nil {
		obj.SetOwn("code", vm.NewString(code))
	}
	return errVal
}

// updateRef applies the child's listener-counted ref, the same rule as
// Node's _forkChild: the channel keeps the process alive only while
// 'message' or 'disconnect' listeners exist, unless ref()/unref() was
// called explicitly.
func (c *ipcChannel) updateRef() {
	if c.explicit || !c.connected {
		return
	}
	if listenerCount(c.target, "message")+listenerCount(c.target, "disconnect") > 0 {
		c.hold.ref()
		c.startReader()
	} else {
		c.hold.unref()
	}
}

func setupIPCChannel(vmInst *vm.VM, target *vm.PlainObject, file *os.File, fd int, mode string, isChild bool) *ipcChannel {
	c := &ipcChannel{
		vmInst: vmInst, target: target, file: file, fd: fd, mode: mode,
		hold:      newKeepAlive(vmInst, !isChild),
		writes:    make(chan ipcWrite, 1024),
		connected: true,
		isChild:   isChild,
	}
	c.startWriter()
	target.SetOwn("connected", vm.True)

	target.SetOwn("send", vm.NewNativeFunction(4, true, "send", func(args []vm.Value) (vm.Value, error) {
		// Node's send(message, handle, options, callback) and _send checks.
		message, handle, options, cb := argAt(args, 0), argAt(args, 1), argAt(args, 2), argAt(args, 3)
		if handle.IsCallable() {
			cb, handle, options = handle, vm.Undefined, vm.Undefined
		} else if options.IsCallable() {
			cb, options = options, vm.Undefined
		} else if !options.IsUndefined() && (options.Type() != vm.TypeObject || options.AsPlainObject() == nil) {
			return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
				`The "options" argument must be of type object.`+receivedSuffix(vmInst, options))
		}
		if c.connected {
			if message.IsUndefined() {
				return vm.Undefined, newNodeTypeError(vmInst, "ERR_MISSING_ARGS", `The "message" argument must be specified`)
			}
			switch message.Type() {
			case vm.TypeString, vm.TypeFloatNumber, vm.TypeIntegerNumber, vm.TypeBoolean, vm.TypeNull:
			default:
				if message.IsCallable() || message.Type() == vm.TypeSymbol || message.Type() == vm.TypeBigInt {
					return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
						`The "message" argument must be one of type string, object, number, or boolean.`+receivedSuffix(vmInst, message))
				}
			}
			// Handles are not passed; one that is not even an object is
			// refused as Node refuses any handle it cannot send.
			if handle.IsTruthy() && handle.Type() != vm.TypeObject {
				return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_HANDLE_TYPE", "This handle type cannot be sent")
			}
		}
		if !c.connected {
			errVal := c.channelClosedError("ERR_IPC_CHANNEL_CLOSED", "Channel closed")
			rt := vmInst.GetAsyncRuntime()
			if cb.IsCallable() {
				rt.ScheduleNextTick(func() { _, _ = vmInst.Call(cb, vm.Undefined, []vm.Value{errVal}) })
			} else {
				rt.ScheduleNextTick(func() { emitOnObject(vmInst, target, "error", errVal) })
			}
			return vm.False, nil
		}
		data, err := c.encode(args[0])
		if err != nil {
			return vm.Undefined, err
		}
		w := ipcWrite{data: data}
		if cb.IsCallable() {
			w.done = func(werr error) {
				arg := vm.Null
				if werr != nil {
					arg = newJSError(vmInst, werr.Error())
				}
				if _, err := vmInst.Call(cb, vm.Undefined, []vm.Value{arg}); err != nil {
					reportUncaughtCallbackException(vmInst, err)
				}
			}
		}
		// Like Node's ChildProcess._send: write synchronously when nothing
		// is queued; a write that completes there calls back on the next
		// tick, before any message that arrives later, and only the part
		// that would block goes to the async writer.
		if c.inflight.Load() == 0 {
			n, werr := c.tryWrite(data)
			if werr != nil {
				errVal := newErrnoError(vmInst, werr, "write")
				rt := vmInst.GetAsyncRuntime()
				if cb.IsCallable() {
					rt.ScheduleNextTick(func() { _, _ = vmInst.Call(cb, vm.Undefined, []vm.Value{errVal}) })
				} else {
					rt.ScheduleNextTick(func() { emitOnObject(vmInst, target, "error", errVal) })
				}
				return vm.True, nil
			}
			if n == len(data) {
				if w.done != nil {
					done := w.done
					vmInst.GetAsyncRuntime().ScheduleNextTick(func() { done(nil) })
				}
				return vm.True, nil
			}
			w.data = data[n:]
		}
		c.inflight.Add(1)
		vmInst.GetAsyncRuntime().BeginExternalOp()
		c.writes <- w
		return vm.True, nil
	}))
	target.SetOwn("disconnect", vm.NewNativeFunction(0, false, "disconnect", func(_ []vm.Value) (vm.Value, error) {
		if !c.connected {
			errVal := c.channelClosedError("ERR_IPC_DISCONNECTED", "IPC channel is already disconnected")
			vmInst.GetAsyncRuntime().ScheduleNextTick(func() { emitOnObject(vmInst, target, "error", errVal) })
			return vm.Undefined, nil
		}
		c.shutdown()
		return vm.Undefined, nil
	}))

	control := newEventEmitterObject(vmInst)
	control.SetOwn("fd", vm.NumberValue(float64(fd)))
	control.SetOwn("ref", vm.NewNativeFunction(0, false, "ref", func(_ []vm.Value) (vm.Value, error) {
		c.explicit = true
		c.hold.ref()
		c.startReader()
		return vm.Undefined, nil
	}))
	control.SetOwn("unref", vm.NewNativeFunction(0, false, "unref", func(_ []vm.Value) (vm.Value, error) {
		c.explicit = true
		c.hold.unref()
		return vm.Undefined, nil
	}))
	target.SetOwn("channel", vm.NewValueFromPlainObject(control))

	if isChild {
		// Re-evaluate the listener-counted ref whenever process gains or
		// loses listeners (Node does this via 'newListener'/'removeListener').
		for _, name := range []string{"on", "addListener", "once", "prependListener", "prependOnceListener", "off", "removeListener", "removeAllListeners"} {
			orig, ok := target.GetOwn(name)
			if !ok || !orig.IsCallable() {
				continue
			}
			fnName := name
			target.SetOwn(fnName, vm.NewNativeFunction(2, true, fnName, func(args []vm.Value) (vm.Value, error) {
				res, err := vmInst.Call(orig, vm.NewValueFromPlainObject(target), args)
				c.updateRef()
				return res, err
			}))
		}
	} else {
		c.startReader()
	}
	return c
}

// ipcFile wraps an IPC socket fd in non-blocking mode so Go's poller owns
// it: only then does Close() on disconnect interrupt this side's pending
// Read and actually close the socket (a blocking fd's close is deferred
// until that Read returns, so the peer would never see EOF).
func ipcFile(fd int, name string) *os.File {
	_ = syscall.SetNonblock(fd, true)
	return os.NewFile(uintptr(fd), name)
}

// setupChildIPCFromEnv wires process.send & co. when this process was
// started by fork(), then removes the NODE_CHANNEL_* variables from
// process.env as real Node does.
func setupChildIPCFromEnv(vmInst *vm.VM, processObj, envObj *vm.PlainObject) {
	fdStr := os.Getenv("NODE_CHANNEL_FD")
	if fdStr == "" {
		return
	}
	fd, err := strconv.Atoi(fdStr)
	if err != nil || fd < 0 {
		return
	}
	mode := os.Getenv("NODE_CHANNEL_SERIALIZATION_MODE")
	if mode != "advanced" {
		mode = "json"
	}
	envObj.DeleteOwn("NODE_CHANNEL_FD")
	envObj.DeleteOwn("NODE_CHANNEL_SERIALIZATION_MODE")
	_ = os.Unsetenv("NODE_CHANNEL_FD")
	_ = os.Unsetenv("NODE_CHANNEL_SERIALIZATION_MODE")
	syscall.CloseOnExec(fd)
	setupIPCChannel(vmInst, processObj, ipcFile(fd, "ipc"), fd, mode, true)
}

// ipcSlot is the index of 'ipc' in options.stdio, the descriptor the child
// finds its channel on, or -1.
func ipcSlot(optsVal vm.Value) int {
	stdio, ok := objOption(optsVal, "stdio")
	if !ok || stdio.Type() != vm.TypeArray {
		return -1
	}
	return slices.IndexFunc(arrayValues(stdio.AsArray()), func(v vm.Value) bool {
		return v.IsString() && v.ToString() == "ipc"
	})
}

// spawnWithIPC starts a child that has a channel to this process: one end of
// a fresh socketpair becomes the descriptor slot in the child.
func spawnWithIPC(vmInst *vm.VM, command string, args []string, optsVal vm.Value, slot int, extras spawnExtras) (*vm.PlainObject, error) {
	mode := "json"
	if v, ok := objOption(optsVal, "serialization"); ok && v.IsString() && v.ToString() == "advanced" {
		mode = "advanced"
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	parentEnd := ipcFile(fds[0], "ipc-parent")
	childEnd := os.NewFile(uintptr(fds[1]), "ipc-child")
	extras.ipcSlot, extras.ipcFile = slot, childEnd
	extras.extraEnv = []string{"NODE_CHANNEL_FD=" + strconv.Itoa(slot), "NODE_CHANNEL_SERIALIZATION_MODE=" + mode}
	var c *ipcChannel
	extras.beforeClose = func(emitClose func()) { c.whenGone(emitClose) }
	child, started := spawnProcessWith(vmInst, command, args, optsVal, extras)
	_ = childEnd.Close()
	c = setupIPCChannel(vmInst, child, parentEnd, fds[0], mode, false)
	if !started {
		c.shutdown()
	}
	return child, nil
}

// forkChild is the Go side of child_process.fork(), which always has a
// channel: fd 3 unless options.stdio puts it elsewhere.
func forkChild(vmInst *vm.VM, execPath string, argv []string, optsVal vm.Value) (vm.Value, error) {
	slot := ipcSlot(optsVal)
	if slot < 0 {
		slot = 3
	}
	child, err := spawnWithIPC(vmInst, execPath, argv, optsVal, slot, spawnExtras{})
	if err != nil {
		return vm.Undefined, err
	}
	return vm.NewValueFromPlainObject(child), nil
}

// newErrnoError is Node's ErrnoException(err, syscall): "write EPIPE"
// with errno, code and syscall.
func newErrnoError(vmInst *vm.VM, err error, syscallName string) vm.Value {
	info := netErrInfo(err, syscallName)
	errVal := newJSError(vmInst, syscallName+" "+info.code)
	if obj := errVal.AsPlainObject(); obj != nil {
		obj.SetOwn("errno", vm.NumberValue(float64(info.errno)))
		obj.SetOwn("code", vm.NewString(info.code))
		obj.SetOwn("syscall", vm.NewString(syscallName))
	}
	return errVal
}
