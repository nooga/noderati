package host

import (
	"bytes"
	_ "embed"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
)

// child_process_ipc.go implements the IPC channel behind
// child_process.fork(): a Unix socketpair whose child end is fd 3 in the
// child, announced through NODE_CHANNEL_FD/NODE_CHANNEL_SERIALIZATION_MODE
// exactly as real Node does. The wire formats are Node's own
// (lib/internal/child_process/serialization.js): "json" is one
// JSON.stringify'd message per line, "advanced" is a 4-byte big-endian
// length followed by a v8.serialize payload. The same code drives both
// ends: the ChildProcess object in the parent, process in the child.

//go:embed ipc.js
var ipcShim string

// ipcDrivers lets the "advanced" serialization reach the JS v8 module.
var ipcDrivers sync.Map // *vm.VM -> *driver.Paserati

func registerIPCDriver(p *driver.Paserati) {
	if vmInst := p.GetVM(); vmInst != nil {
		ipcDrivers.Store(vmInst, p)
	}
}

type ipcWrite struct {
	data   []byte
	handle syscall.Conn // sent along with the first byte
	done   vm.Value
}

// ipcChannel moves messages and descriptors over the socket. What they mean
// is ipc.js's business, which gets this as its "link" object.
type ipcChannel struct {
	vmInst   *vm.VM
	rt       runtime.AsyncRuntime
	obj      *vm.PlainObject
	file     *os.File
	advanced bool
	hold     *keepAlive
	writes   chan ipcWrite
	closed   bool
	pending  []byte
	received []int // descriptors nobody has taken yet
	// inflight counts writes queued to or being written by the writer
	// goroutine; while it is zero write() may write directly.
	inflight atomic.Int32
	queued   atomic.Int64
	ended    chan struct{} // closed when there is nothing more to read
}

// sendSome is one attempt to write data, with handle attached, on a socket
// that is ready. It returns how many bytes went out.
func (c *ipcChannel) sendSome(fd int, data []byte, handle syscall.Conn) (n int, err error) {
	if handle == nil {
		for {
			if n, err = syscall.Write(fd, data); err != syscall.EINTR {
				return max(n, 0), err
			}
		}
	}
	raw, err := handle.SyscallConn()
	if err != nil {
		return 0, err
	}
	if cerr := raw.Control(func(sent uintptr) {
		for {
			if n, err = unix.SendmsgN(fd, data, unix.UnixRights(int(sent)), nil, 0); err != unix.EINTR {
				return
			}
		}
	}); cerr != nil {
		return 0, cerr
	}
	return max(n, 0), err
}

// tryWrite is libuv's uv_try_write: one attempt that never waits. A full
// socket is not an error (0 bytes written).
func (c *ipcChannel) tryWrite(data []byte, handle syscall.Conn) (int, error) {
	rc, err := c.file.SyscallConn()
	if err != nil {
		return 0, err
	}
	var n int
	var werr error
	if err := rc.Write(func(fd uintptr) bool {
		n, werr = c.sendSome(int(fd), data, handle)
		return true
	}); err != nil {
		return 0, err
	}
	if werr == syscall.EAGAIN {
		return 0, nil
	}
	return n, werr
}

// writeAll waits for the peer as long as it takes.
func (c *ipcChannel) writeAll(data []byte, handle syscall.Conn) error {
	rc, err := c.file.SyscallConn()
	if err != nil {
		return err
	}
	for len(data) > 0 {
		var n int
		var werr error
		if err := rc.Write(func(fd uintptr) bool {
			n, werr = c.sendSome(int(fd), data, handle)
			return werr != syscall.EAGAIN
		}); err != nil {
			return err
		}
		if werr != nil {
			return werr
		}
		if n > 0 {
			data, handle = data[n:], nil
		}
	}
	return nil
}

func (c *ipcChannel) startWriter() {
	go func() {
		for w := range c.writes {
			err := c.writeAll(w.data, w.handle)
			c.inflight.Add(-1)
			c.queued.Add(-int64(len(w.data)))
			if w.done.IsCallable() {
				// The write request's oncomplete is an I/O callback.
				done := w.done
				c.rt.ScheduleMacrotask(func() {
					arg := vm.Null
					if err != nil {
						arg = newErrnoError(c.vmInst, err, "write")
					}
					callJSCallback(c.vmInst, done, arg)
				})
			}
			// Balances write()'s BeginExternalOp: like a libuv write
			// request, a message in flight keeps the loop alive.
			c.rt.EndExternalOp()
		}
		_ = c.file.Close()
	}()
}

// recv reads what is there, with the descriptors attached to it.
func (c *ipcChannel) recv(rc syscall.RawConn, buf, oob []byte) (n int, fds []int, err error) {
	rerr := rc.Read(func(fd uintptr) bool {
		// No process may start between a descriptor's arrival and its
		// close-on-exec flag.
		syscall.ForkLock.RLock()
		defer syscall.ForkLock.RUnlock()
		var oobn int
		for {
			if n, oobn, _, _, err = unix.Recvmsg(int(fd), buf, oob, 0); err != unix.EINTR {
				break
			}
		}
		if err == unix.EAGAIN {
			return false
		}
		if err == nil && oobn > 0 {
			if msgs, perr := unix.ParseSocketControlMessage(oob[:oobn]); perr == nil {
				for i := range msgs {
					if got, rerr := unix.ParseUnixRights(&msgs[i]); rerr == nil {
						fds = append(fds, got...)
					}
				}
			}
			for _, got := range fds {
				syscall.CloseOnExec(got)
			}
		}
		return true
	})
	if err == nil {
		err = rerr
	}
	if err == nil && n == 0 {
		err = io.EOF
	}
	return max(n, 0), fds, err
}

func (c *ipcChannel) startReader() {
	rc, err := c.file.SyscallConn()
	if err != nil {
		close(c.ended)
		return
	}
	go func() {
		defer close(c.ended)
		buf := make([]byte, 64*1024)
		oob := make([]byte, unix.CmsgSpace(16*4))
		for {
			n, fds, err := c.recv(rc, buf, oob)
			if n > 0 || len(fds) > 0 {
				chunk := append([]byte(nil), buf[:n]...)
				// Delivered from the I/O phase, as libuv's read callback
				// is: never ahead of nextTicks and promise jobs queued
				// by the code that is running now.
				c.rt.ScheduleMacrotask(func() { c.onData(chunk, fds) })
			}
			if err != nil {
				c.rt.ScheduleMacrotask(func() { c.call("onend") })
				return
			}
		}
	}()
}

func (c *ipcChannel) call(name string, args ...vm.Value) {
	if c.closed {
		return
	}
	if fn, ok := c.obj.GetOwn(name); ok {
		callJSCallback(c.vmInst, fn, args...)
	}
}

func (c *ipcChannel) onData(chunk []byte, fds []int) {
	c.received = append(c.received, fds...)
	c.pending = append(c.pending, chunk...)
	for !c.closed {
		if c.advanced {
			if len(c.pending) < 4 {
				return
			}
			end := 4 + int(binary.BigEndian.Uint32(c.pending))
			if len(c.pending) < end {
				return
			}
			payload := append([]byte(nil), c.pending[4:end]...)
			c.pending = c.pending[end:]
			c.call("onmessage", wrapBuffer(c.vmInst, payload))
			continue
		}
		i := bytes.IndexByte(c.pending, '\n')
		if i < 0 {
			return
		}
		line := string(c.pending[:i])
		c.pending = c.pending[i+1:]
		c.call("onmessage", vm.NewString(line))
	}
	c.dropReceived()
}

func (c *ipcChannel) dropReceived() {
	for _, fd := range c.received {
		_ = syscall.Close(fd)
	}
	c.received = nil
}

func (c *ipcChannel) close() {
	if c.closed {
		return
	}
	c.closed = true
	forgetAtThreadEnd(c.vmInst, c)
	close(c.writes)
	c.hold.release()
	c.dropReceived()
}

// v8Call is the "advanced" serialization: node:v8's.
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

// write(data, handle, callback) sends one encoded message. A write that
// completes at once calls back on the next tick, before any message that
// arrives later; only what would block goes to the writer. The result is the
// error of a write that failed at once.
func (c *ipcChannel) write(data []byte, handle syscall.Conn, cb vm.Value) vm.Value {
	if c.closed {
		return newErrnoError(c.vmInst, syscall.EPIPE, "write")
	}
	if c.inflight.Load() == 0 {
		n, err := c.tryWrite(data, handle)
		if err != nil {
			return newErrnoError(c.vmInst, err, "write")
		}
		if n == len(data) {
			if cb.IsCallable() {
				c.rt.ScheduleNextTick(func() { callJSCallback(c.vmInst, cb, vm.Null) })
			}
			return vm.Undefined
		}
		if n > 0 {
			data, handle = data[n:], nil
		}
	}
	c.inflight.Add(1)
	c.queued.Add(int64(len(data)))
	c.rt.BeginExternalOp()
	c.writes <- ipcWrite{data: data, handle: handle, done: cb}
	return vm.Undefined
}

func (c *ipcChannel) buildLink(fd int) {
	vmInst := c.vmInst
	c.obj = vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	fn := func(name string, arity int, f func(args []vm.Value) (vm.Value, error)) {
		c.obj.SetOwn(name, vm.NewNativeFunction(arity, true, name, f))
	}
	c.obj.SetOwn("fd", vm.NumberValue(float64(fd)))
	c.obj.SetOwn("advanced", vm.BooleanValue(c.advanced))
	fn("write", 3, func(args []vm.Value) (vm.Value, error) {
		var handle syscall.Conn
		if h := argAt(args, 1); !h.IsUndefined() {
			handle, _ = passableSocket(h)
		}
		return c.write(valueToBytes(vmInst, argAt(args, 0)), handle, argAt(args, 2)), nil
	})
	fn("serialize", 1, func(args []vm.Value) (vm.Value, error) {
		buf, err := c.v8Call("serialize", argAt(args, 0))
		if err != nil {
			return vm.Undefined, err
		}
		payload := valueToBytes(vmInst, buf)
		return wrapBuffer(vmInst, append(binary.BigEndian.AppendUint32(nil, uint32(len(payload))), payload...)), nil
	})
	fn("deserialize", 1, func(args []vm.Value) (vm.Value, error) { return c.v8Call("deserialize", argAt(args, 0)) })
	fn("kindOf", 1, func(args []vm.Value) (vm.Value, error) {
		if _, kind := passableSocket(argAt(args, 0)); kind != "" {
			return vm.NewString(kind), nil
		}
		return vm.Undefined, nil
	})
	fn("takeHandle", 1, func(args []vm.Value) (vm.Value, error) {
		if len(c.received) == 0 {
			return vm.Undefined, nil
		}
		fd := c.received[0]
		c.received = c.received[1:]
		h, err := adoptSocket(vmInst, fd, argAt(args, 0).ToString())
		_ = syscall.Close(fd)
		if err != nil {
			return vm.Undefined, nil
		}
		return h, nil
	})
	fn("queued", 0, func(_ []vm.Value) (vm.Value, error) { return vm.NumberValue(float64(c.queued.Load())), nil })
	fn("buffering", 0, func(_ []vm.Value) (vm.Value, error) { return vm.BooleanValue(len(c.pending) > 0), nil })
	fn("close", 0, func(_ []vm.Value) (vm.Value, error) { c.close(); return vm.Undefined, nil })
	fn("ref", 0, func(_ []vm.Value) (vm.Value, error) { c.hold.ref(); return vm.Undefined, nil })
	fn("unref", 0, func(_ []vm.Value) (vm.Value, error) { c.hold.unref(); return vm.Undefined, nil })
}

// setupIPCChannel gives target (a ChildProcess, or process in a forked
// process) its channel over file.
func setupIPCChannel(vmInst *vm.VM, target *vm.PlainObject, file *os.File, fd int, mode string, isChild bool) (*ipcChannel, error) {
	c := &ipcChannel{
		vmInst: vmInst, rt: vmInst.GetAsyncRuntime(), file: file, advanced: mode == "advanced",
		hold:   newKeepAlive(vmInst, !isChild),
		writes: make(chan ipcWrite, 1024),
		ended:  make(chan struct{}),
	}
	c.buildLink(fd)
	c.startWriter()
	atThreadEnd(vmInst, c, c.close)
	pv, ok := ipcDrivers.Load(vmInst)
	if !ok {
		c.close()
		return nil, errors.New("noderati: no session for the IPC channel")
	}
	setup, err := (&lazyJSModule{p: pv.(*driver.Paserati), spec: "noderati-internal:ipc"}).get("setupChannel")
	if err == nil {
		_, err = vmInst.Call(setup, vm.Undefined, []vm.Value{
			vm.NewValueFromPlainObject(target), vm.NewValueFromPlainObject(c.obj), vm.BooleanValue(isChild)})
	}
	if err != nil {
		c.close()
		return nil, err
	}
	c.startReader()
	return c, nil
}

// ipcFile wraps an IPC socket fd in non-blocking mode so Go's poller owns
// it: only then does Close() on disconnect interrupt this side's pending
// Read and actually close the socket (a blocking fd's close is deferred
// until that Read returns, so the peer would never see EOF).
func ipcFile(fd int, name string) *os.File {
	_ = syscall.SetNonblock(fd, true)
	return os.NewFile(uintptr(fd), name)
}

// inheritedChannel is what fork() said about this process's channel. It is
// read once, by the first session: the variables are gone after that.
type inheritedChannel struct {
	fd   int
	mode string
}

func takeInheritedChannel(envObj *vm.PlainObject) *inheritedChannel {
	fdStr := os.Getenv("NODE_CHANNEL_FD")
	if fdStr == "" {
		return nil
	}
	mode := os.Getenv("NODE_CHANNEL_SERIALIZATION_MODE")
	for _, name := range []string{"NODE_CHANNEL_FD", "NODE_CHANNEL_SERIALIZATION_MODE"} {
		envObj.DeleteOwn(name)
		_ = os.Unsetenv(name)
	}
	fd, err := strconv.Atoi(fdStr)
	if err != nil || fd < 0 {
		return nil
	}
	syscall.CloseOnExec(fd)
	return &inheritedChannel{fd: fd, mode: mode}
}

// startForkedProcess gives a forked process process.send() and the rest, and
// makes a cluster worker of one that cluster.fork() started. It runs when the
// session is complete, before any of the program (see Preload).
func startForkedProcess(p *driver.Paserati) {
	vmInst := p.GetVM()
	in := optionsOf(vmInst).channel
	proc, ok := vmInst.GetGlobal("process")
	if in == nil || !ok || proc.AsPlainObject() == nil {
		return
	}
	if _, err := setupIPCChannel(vmInst, proc.AsPlainObject(), ipcFile(in.fd, "ipc"), in.fd, in.mode, true); err != nil {
		fmt.Fprintf(os.Stderr, "noderati: %v\n", err)
		return
	}
	start, err := (&lazyJSModule{p: p, spec: "noderati-internal:ipc"}).get("startClusterWorker")
	if err == nil {
		_, err = vmInst.Call(start, vm.Undefined, nil)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "noderati: %v\n", err)
	}
}

// ipcPair is a socketpair for a channel: this side's end, and the child's.
func ipcPair() (parent, child *os.File, fd int, err error) {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		return nil, nil, 0, err
	}
	syscall.CloseOnExec(fds[0])
	syscall.CloseOnExec(fds[1])
	return ipcFile(fds[0], "ipc-parent"), os.NewFile(uintptr(fds[1]), "ipc-child"), fds[0], nil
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
