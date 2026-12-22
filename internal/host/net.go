package host

import (
	"cmp"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
)

// net.go is the native half of node:net, shaped like Node's own split
// between lib/net.js (JS: Socket/Server as real Duplex/EventEmitter
// classes, argument normalization, DNS lookup, autoSelectFamily, timeouts,
// half-close bookkeeping) and libuv's TCPWrap/PipeWrap (native: a "handle"
// that can connect, read, write, shutdown and close, and nothing else).
// netShim (net_shim.go) is the JS half and owns every observable
// semantic; this file only moves bytes between a Go net.Conn and the
// handle's JS callbacks:
//
//	handle.onread(buf)       - a chunk arrived (Buffer)
//	handle.onread(null)      - EOF
//	handle.onread(undefined, err) - read failed (err is {code, errno, syscall})
//
// Every callback into JS is scheduled as a macrotask (the I/O phase) from
// the goroutine that observed the event, never called directly off the VM
// thread. A handle keeps the process alive (one external op) while it is
// open and ref'd, exactly like a libuv handle; unref() drops that.
//
// tls.go layers a second handle of the same type on top of one of these, as
// Node's TLSWrap sits on a TCPWrap: its conn is a *tls.Conn over the conn it
// took from the handle below (takeOver). js_stream_conn.go gives a handle to
// a stream that has none.

const defaultNetHighWaterMark = 64 * 1024

type netWriteReq struct {
	data     []byte
	shutdown bool
	cb       vm.Value
}

type netHandle struct {
	vmInst *vm.VM
	rt     runtime.AsyncRuntime
	obj    *vm.PlainObject

	mu   sync.Mutex
	cond *sync.Cond

	conn   net.Conn
	ready  bool // conn usable (false while dialing or during a TLS handshake)
	failed bool // the TLS handshake failed: only a shutdown makes sense now
	// failedQuietly: JS is about to close it, so nothing is to be reported
	failedQuietly bool
	reading       bool
	inRead        bool
	closed        bool
	started       bool // reader/writer goroutines launched
	writeQ        []netWriteReq
	// undelivered holds chunks read but not yet handed to JS onread, in
	// order. The layer that takes the handle over claims them, so a
	// ClientHello read just before is not delivered as plain data.
	undelivered [][]byte
	readErr     error  // the read error or EOF seen, for takeOver
	readEnd     func() // tells JS of the EOF or error that follows them
	deliveries  int    // calls of deliver that are scheduled

	taken   bool          // a TLS layer reads the conn now (see takeOver)
	child   *netHandle    // that layer
	flushed chan struct{} // see flushOnCloseLocked
	tls     *tlsLayer     // set if this handle is a TLS layer itself
	js      *jsStreamConn // set if the bytes come from and go to a JS stream
	gone    chan struct{} // closed by close()

	refed    bool
	active   bool
	opHeld   bool
	readDone bool // JS was told of the EOF or error
	dialing  bool // connect() until its callback is queued
	writing  bool // a write or shutdown is in flight

	bytesRead    atomic.Int64
	bytesWritten atomic.Int64
	queuedBytes  atomic.Int64 // to write
	interrupted  atomic.Bool  // release() ended a Read
}

// netHandleRegistry holds the handles that have a socket of the system's, for
// belongsToHandle: *vm.PlainObject -> *netHandle.
var netHandleRegistry sync.Map

// netAsyncIDSeq numbers socket handles for handle.getAsyncId().
var netAsyncIDSeq atomic.Int64

func newNetHandle(vmInst *vm.VM) *netHandle {
	h := &netHandle{vmInst: vmInst, rt: vmInst.GetAsyncRuntime(), refed: true, gone: make(chan struct{})}
	h.cond = sync.NewCond(&h.mu)
	h.obj = buildNetHandleObject(h)
	h.obj.SetInternalSlots(h)
	atThreadEnd(vmInst, h, func() { h.close(vm.Undefined) })
	return h
}

func netHandleFromValue(v vm.Value) *netHandle {
	if v.Type() != vm.TypeObject {
		return nil
	}
	h, _ := v.AsPlainObject().InternalSlots().(*netHandle)
	return h
}

// updateOpLocked keeps exactly one external op registered while the
// handle is ref'd, not closed, and active the way a libuv stream is:
// connecting (or mid TLS upgrade), reading, or with writes pending. A
// paused socket with nothing to write does not keep the loop alive, and nor
// does waiting for a JS stream to do something: whatever that stream waits
// for has to.
func (h *netHandle) updateOpLocked() {
	want := false
	if h.refed && h.active && !h.closed {
		readBlocked, writeBlocked := h.js.blocked()
		want = h.dialing ||
			(!h.ready && !h.failed && !readBlocked && !writeBlocked) ||
			(h.reading && !h.readDone && !h.taken && !readBlocked) ||
			((len(h.writeQ) > 0 || h.writing) && !writeBlocked)
	}
	if want == h.opHeld {
		return
	}
	h.opHeld = want
	if want {
		h.rt.BeginExternalOp()
	} else {
		h.rt.EndExternalOp()
	}
}

// schedule runs fn on the VM thread in the I/O (macrotask) phase.
func (h *netHandle) schedule(fn func()) { scheduleNative(h.rt, fn) }

// scheduleNative runs fn in the I/O phase, and then what it left for
// process.nextTick, as every callback from native code does in Node: the next
// one may be queued already, and a 'readable' for one chunk has to be out
// before the next chunk comes.
func scheduleNative(rt runtime.AsyncRuntime, fn func()) {
	scheduleIO(rt, func() {
		fn()
		runTicks(rt)
	})
}

// scheduleIO queues fn, from any goroutine, for the event loop's I/O phase.
func scheduleIO(rt runtime.AsyncRuntime, fn func()) {
	rt.ScheduleMacrotask(fn)
}

func (h *netHandle) callJS(name string, args ...vm.Value) {
	fn, ok := h.obj.Get(name)
	if !ok || !fn.IsCallable() {
		return
	}
	if _, err := h.vmInst.Call(fn, vm.NewValueFromPlainObject(h.obj), args); err != nil {
		reportUncaughtCallbackException(h.vmInst, err)
	}
}

func callJSCallback(vmInst *vm.VM, cb vm.Value, args ...vm.Value) {
	if !cb.IsCallable() {
		return
	}
	if _, err := vmInst.Call(cb, vm.Undefined, args); err != nil {
		reportUncaughtCallbackException(vmInst, err)
	}
}

// attach installs an already-connected conn (accept, or a finished dial).
func (h *netHandle) attach(conn net.Conn) {
	h.mu.Lock()
	h.conn = conn
	if !h.closed {
		netHandleRegistry.Store(h.obj, h)
	}
	h.ready = true
	h.active = true
	h.updateOpLocked()
	h.startLoopsLocked()
	h.mu.Unlock()
	h.cond.Broadcast()
}

// takeOver hands the read side of h to a layer above it: from now on h
// neither reads its conn nor delivers to JS. awaitTaken gets the conn.
func (h *netHandle) takeOver(child *netHandle) {
	h.mu.Lock()
	h.taken = true
	h.child = child
	conn, inRead := h.conn, h.inRead
	h.updateOpLocked()
	h.mu.Unlock()
	if inRead {
		_ = conn.SetReadDeadline(time.Unix(1, 0)) // interrupts the Read
	}
	h.cond.Broadcast()
}

// awaitTaken waits until a handle that was taken over is connected and what
// it still had to write is out. It returns its conn, which first replays the
// bytes read but not consumed.
func (h *netHandle) awaitTaken() (*tlsTransport, error) {
	h.mu.Lock()
	for !h.closed && (!h.ready || h.inRead || len(h.writeQ) > 0 || h.writing) {
		h.cond.Wait()
	}
	if h.closed {
		h.mu.Unlock()
		return nil, net.ErrClosed
	}
	t := &tlsTransport{Conn: h.conn, readErr: h.readErr}
	for _, c := range h.undelivered {
		t.prefix = append(t.prefix, c...)
	}
	h.undelivered, h.readEnd = nil, nil
	h.mu.Unlock()
	_ = t.Conn.SetReadDeadline(time.Time{})
	return t, nil
}

// setRef refs or unrefs a handle and every layer above and below it.
func (h *netHandle) setRef(on bool) {
	if h.tls != nil && h.tls.parent != nil {
		h.tls.parent.setRef(on)
		return
	}
	h.setRefUp(on)
}

func (h *netHandle) setRefUp(on bool) {
	h.mu.Lock()
	h.refed = on
	h.updateOpLocked()
	child := h.child
	h.mu.Unlock()
	if child != nil {
		child.setRefUp(on)
	}
}

// socket is the handle at the bottom, the one with the OS socket if there is
// one.
func (h *netHandle) socket() *netHandle {
	for h.tls != nil && h.tls.parent != nil {
		h = h.tls.parent
	}
	return h
}

func (h *netHandle) startLoopsLocked() {
	if h.started {
		return
	}
	h.started = true
	go h.readLoop()
	go h.writeLoop()
}

// netReadAheadLimit bounds bytes read off a socket but not yet handed to JS.
const netReadAheadLimit = 1 << 20

// undeliveredBytes: callers hold h.mu.
func (h *netHandle) undeliveredBytes() int {
	n := 0
	for _, c := range h.undelivered {
		n += len(c)
	}
	return n
}

func (h *netHandle) readLoop() {
	buf := make([]byte, netChunkSize)
	for {
		h.mu.Lock()
		// Read ahead of JS only so far (like a kernel receive buffer):
		// otherwise a peer in this same process that never yields to the
		// loop gets an unbounded queue instead of back-pressure.
		for !h.closed && !h.taken && !h.failed && (!h.reading || !h.ready || h.undeliveredBytes() >= netReadAheadLimit) {
			h.cond.Wait()
		}
		if h.closed || h.taken || h.failed {
			h.mu.Unlock()
			return
		}
		conn := h.conn
		h.inRead = true
		h.mu.Unlock()

		n, err := conn.Read(buf)

		h.mu.Lock()
		h.inRead = false
		done := h.closed || h.taken
		if n > 0 {
			// before awaitTaken can see that the Read is over
			h.addUndeliveredLocked(buf[:n])
			h.deliverLaterLocked()
		}
		if h.taken && err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			h.readErr = err
		}
		h.mu.Unlock()
		h.cond.Broadcast()
		if done {
			return
		}
		if err != nil && isTimeoutErr(err) && h.interrupted.Swap(false) {
			continue
		}
		if err != nil {
			h.mu.Lock()
			h.readErr = err
			h.readEnd = h.endOfRead(err)
			h.deliverLaterLocked()
			h.inputEndedLocked()
			h.mu.Unlock()
			return
		}
	}
}

// inputEndedLocked tells JS that the stream under a TLS layer has given all
// it had, and that what came of it has been delivered.
func (h *netHandle) inputEndedLocked() {
	if h.js != nil {
		h.schedule(func() { h.callJS("oninputend") })
	}
}

// endOfRead returns the call that tells JS of a read error or EOF. As in
// Node, a TLS connection that ends without close_notify just ends.
func (h *netHandle) endOfRead(err error) func() {
	if errors.Is(err, io.EOF) || (h.tls != nil && errors.Is(err, io.ErrUnexpectedEOF)) {
		return func() { h.callJS("onread", vm.Null) }
	}
	if h.tls != nil {
		if errors.Is(err, net.ErrClosed) {
			// The socket below was destroyed; its 'close' says so.
			return func() {}
		}
		if info := tlsProtocolError(err, h.tls.isServer); info != nil {
			return func() { h.callJS("onerror", info.toValue(h.vmInst)) }
		}
	}
	info := netErrInfo(err, "read")
	return func() { h.callJS("onread", vm.Undefined, info.toValue(h.vmInst)) }
}

// netChunkSize is the most JS gets at once, as in libuv.
const netChunkSize = 64 * 1024

// addUndeliveredLocked queues data for JS. The reader runs ahead of a busy
// program and may find the data in many small pieces, which libuv would leave
// in the kernel and then read at once, so they are joined: a consumer that
// pauses after each chunk would take forever otherwise. TLS records stay
// apart, as in Node.
func (h *netHandle) addUndeliveredLocked(data []byte) {
	if i := len(h.undelivered) - 1; i >= 0 && h.tls == nil && len(h.undelivered[i])+len(data) <= netChunkSize {
		h.undelivered[i] = append(h.undelivered[i], data...)
		return
	}
	chunk := make([]byte, len(data))
	copy(chunk, data)
	h.undelivered = append(h.undelivered, chunk)
}

// deliverLaterLocked sees to it that a delivery is scheduled for every chunk,
// and for the end, if JS is reading. After readStop they wait for readStart.
func (h *netHandle) deliverLaterLocked() {
	if h.closed || h.taken || !h.reading {
		return
	}
	n := len(h.undelivered)
	if h.readEnd != nil {
		n++
	}
	for ; h.deliveries < n; h.deliveries++ {
		h.schedule(h.deliver)
	}
}

func (h *netHandle) deliver() {
	h.mu.Lock()
	h.deliveries--
	if h.closed || h.taken || !h.reading {
		h.mu.Unlock()
		return
	}
	if len(h.undelivered) > 0 {
		chunk := h.undelivered[0]
		h.undelivered = h.undelivered[1:]
		h.mu.Unlock()
		h.cond.Broadcast() // room to read ahead again
		h.bytesRead.Add(int64(len(chunk)))
		h.callJS("onread", wrapBuffer(h.vmInst, chunk))
		return
	}
	end := h.readEnd // nil if there is nothing left
	if end != nil {
		h.readEnd = nil
		h.readDone = true
		h.updateOpLocked()
	}
	h.mu.Unlock()
	if end != nil {
		end()
	}
}

// release makes this process stop reading, for good: the socket goes to
// another one, which must find there whatever has not been read yet.
func (h *netHandle) release() {
	h.mu.Lock()
	h.reading = false
	h.updateOpLocked()
	busy, conn := h.inRead, h.conn
	h.mu.Unlock()
	if busy && conn != nil {
		h.interrupted.Store(true)
		_ = conn.SetReadDeadline(time.Now().Add(-time.Second))
	}
}

func (h *netHandle) isClosed() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.closed
}

func (h *netHandle) writeLoop() {
	for {
		h.mu.Lock()
		for !h.closed && (len(h.writeQ) == 0 || (!h.ready && (!h.failed || h.failedQuietly))) {
			h.cond.Wait()
		}
		if h.closed {
			pending := h.writeQ
			h.writeQ = nil
			conn, flushed := h.conn, h.flushed
			h.mu.Unlock()
			var err error
			for _, req := range pending {
				if flushed == nil {
					err = syscall.ECANCELED
				} else if err == nil && len(req.data) > 0 {
					_, err = conn.Write(req.data)
				}
				h.writeDone(req, err, nil)
			}
			if flushed != nil {
				close(flushed)
			}
			return
		}
		req := h.writeQ[0]
		h.writeQ = h.writeQ[1:]
		h.writing = true
		conn, failed := h.conn, h.failed
		h.mu.Unlock()

		var err error
		if len(req.data) > 0 && failed {
			err = syscall.ECANCELED
		} else if len(req.data) > 0 {
			var n int
			n, err = conn.Write(req.data)
			h.bytesWritten.Add(int64(n))
		}
		var place *netCallback
		if err == nil && req.shutdown {
			place = h.reserve()
			err = closeWrite(conn)
		}
		if h.isClosed() {
			err = nil
		}
		h.writeDone(req, err, place)
		// drop the op only after the callback is queued, so the loop
		// stays alive to run it
		h.mu.Lock()
		h.writing = false
		h.updateOpLocked()
		h.mu.Unlock()
	}
}

// netCallback is a place in the queue of callbacks that is taken before it is
// known what to call.
type netCallback struct {
	h      *netHandle
	mu     sync.Mutex
	fn     func()
	passed bool // its turn came before fn was set
}

// reserve takes a place for the callback of something that a peer in this
// same process may react to before we know that it is done.
func (h *netHandle) reserve() *netCallback {
	c := &netCallback{h: h}
	h.schedule(func() {
		c.mu.Lock()
		fn := c.fn
		c.passed = true
		c.mu.Unlock()
		if fn != nil {
			fn()
		}
	})
	return c
}

func (c *netCallback) set(fn func()) {
	c.mu.Lock()
	passed := c.passed
	c.fn = fn
	c.mu.Unlock()
	if passed {
		c.h.schedule(fn)
	}
}

// writeDone queues the callback of a write, in place if that is not nil.
func (h *netHandle) writeDone(req netWriteReq, err error, place *netCallback) {
	h.queuedBytes.Add(-int64(len(req.data)))
	if !req.cb.IsCallable() {
		return
	}
	var info *netErrorInfo
	if err != nil {
		name := "write"
		if req.shutdown && len(req.data) == 0 {
			name = "shutdown"
		}
		info = netErrInfo(err, name)
	}
	fn := func() {
		if info != nil {
			callJSCallback(h.vmInst, req.cb, info.toValue(h.vmInst))
		} else {
			callJSCallback(h.vmInst, req.cb, vm.Null)
		}
	}
	if place != nil {
		place.set(fn)
	} else {
		h.schedule(fn)
	}
}

// flushOnCloseLocked lets a TLS layer that is destroyed with writes pending
// write what the socket takes at once. libuv tries every write when it is
// made, so in Node these bytes are with the kernel already. The handle below
// waits for it (awaitFlushed) before it closes.
func (h *netHandle) flushOnCloseLocked() {
	if h.tls == nil || h.js != nil || !h.ready || h.failed || (len(h.writeQ) == 0 && !h.writing) {
		return
	}
	h.flushed = make(chan struct{})
	if c := h.tls.parent.socketConn(); c != nil {
		_ = c.SetWriteDeadline(time.Now().Add(closeFlushTime))
	}
}

const closeFlushTime = 50 * time.Millisecond

func (h *netHandle) awaitFlushed() {
	h.mu.Lock()
	c := h.child
	h.mu.Unlock()
	for c != nil {
		c.mu.Lock()
		flushed, next := c.flushed, c.child
		c.mu.Unlock()
		if flushed != nil {
			<-flushed
		}
		c = next
	}
}

func (h *netHandle) enqueue(req netWriteReq) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		if req.cb.IsCallable() {
			cb := req.cb
			h.schedule(func() { callJSCallback(h.vmInst, cb, vm.Null) })
		}
		return
	}
	h.queuedBytes.Add(int64(len(req.data)))
	h.writeQ = append(h.writeQ, req)
	h.updateOpLocked()
	h.mu.Unlock()
	h.cond.Broadcast()
}

func (h *netHandle) close(cb vm.Value) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		if cb.IsCallable() {
			h.schedule(func() { callJSCallback(h.vmInst, cb) })
		}
		return
	}
	h.flushOnCloseLocked()
	if h.tls != nil {
		h.setHandshakeTimeout(0)
	}
	h.closed = true
	close(h.gone)
	conn := h.conn
	h.mu.Unlock()
	h.cond.Broadcast()
	// A TLS layer only stops: tls.Conn.Close would send close_notify, which
	// destroy() does not in Node, and can block. JS closes the handle below.
	if conn != nil && h.tls == nil {
		h.awaitFlushed()
		_ = conn.Close()
	}
	// Like uv_close, closing always completes in the I/O phase, callback
	// or not, so the loop stays alive for that turn (a 'beforeExit'
	// listener that closed a handle gets another 'beforeExit'). It comes after
	// the setImmediate callbacks that are due, as libuv's closing phase does.
	h.schedule(func() {
		if cb.IsCallable() {
			h.schedule(func() { callJSCallback(h.vmInst, cb) })
		}
	})
	h.mu.Lock()
	h.updateOpLocked()
	h.mu.Unlock()
	netHandleRegistry.Delete(h.obj)
	forgetAtThreadEnd(h.vmInst, h)
}

// connect dials asynchronously; cb(err|null) runs on the VM thread.
func (h *netHandle) connect(network, address, localAddr string, localPort int, timeout time.Duration, cb vm.Value) {
	h.mu.Lock()
	h.active = true
	h.dialing = true
	h.updateOpLocked()
	h.mu.Unlock()
	// the op stays held until the callback is queued, so attach() (not
	// reading yet, nothing to write) cannot let the loop go idle first
	go func() {
		defer func() {
			h.mu.Lock()
			h.dialing = false
			h.updateOpLocked()
			h.mu.Unlock()
		}()
		d := net.Dialer{Timeout: timeout}
		if network == "tcp" && (localAddr != "" || localPort != 0) {
			d.LocalAddr = &net.TCPAddr{IP: net.ParseIP(localAddr), Port: localPort}
		}
		conn, err := d.Dial(network, address)
		if err != nil {
			info := netErrInfo(err, "connect")
			h.schedule(func() {
				if h.isClosed() {
					return
				}
				callJSCallback(h.vmInst, cb, info.toValue(h.vmInst))
			})
			return
		}
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			_ = conn.Close()
			return
		}
		h.mu.Unlock()
		h.attach(conn)
		h.schedule(func() {
			if h.isClosed() {
				return
			}
			callJSCallback(h.vmInst, cb, vm.Null)
		})
	}()
}

// netErrorInfo is a libuv-shaped error description; the JS side turns it
// into a real Error via errnoException/exceptionWithHostPort.
type netErrorInfo struct {
	code    string
	errno   int
	syscall string
	message string
	reason  string // OpenSSL's words for a TLS error
}

func (e *netErrorInfo) toValue(vmInst *vm.VM) vm.Value {
	o := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	o.SetOwn("code", vm.NewString(e.code))
	o.SetOwn("errno", vm.NumberValue(float64(e.errno)))
	o.SetOwn("syscall", vm.NewString(e.syscall))
	if e.message != "" {
		o.SetOwn("message", vm.NewString(e.message))
	}
	if e.reason != "" {
		o.SetOwn("reason", vm.NewString(e.reason))
	}
	return vm.NewValueFromPlainObject(o)
}

var errnoNames = func() map[syscall.Errno]string {
	m := map[syscall.Errno]string{}
	for name, e := range sysErrno {
		if name == "EWOULDBLOCK" || name == "ENOTSUP" {
			if _, dup := m[e]; dup {
				continue
			}
		}
		m[e] = name
	}
	return m
}()

func netErrInfo(err error, syscallName string) *netErrorInfo {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		name := errnoNames[errno]
		if name == "" {
			name = "UNKNOWN"
		}
		return &netErrorInfo{code: name, errno: -int(errno), syscall: syscallName}
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return &netErrorInfo{code: "ENOTFOUND", errno: -3008, syscall: "getaddrinfo"}
	}
	if errors.Is(err, os.ErrDeadlineExceeded) || isTimeoutErr(err) {
		return &netErrorInfo{code: "ETIMEDOUT", errno: -int(syscall.ETIMEDOUT), syscall: syscallName}
	}
	if errors.Is(err, net.ErrClosed) {
		return &netErrorInfo{code: "EBADF", errno: -int(syscall.EBADF), syscall: syscallName}
	}
	if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
		return &netErrorInfo{code: "ECONNRESET", errno: -int(syscall.ECONNRESET), syscall: syscallName}
	}
	return &netErrorInfo{code: "UNKNOWN", errno: -4094, syscall: syscallName, message: err.Error()}
}

func isTimeoutErr(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

func sockAddrValue(vmInst *vm.VM, addr net.Addr) vm.Value {
	if addr == nil {
		return vm.Undefined
	}
	if ua, ok := addr.(*net.UnixAddr); ok {
		o := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
		o.SetOwn("path", vm.NewString(ua.Name))
		return vm.NewValueFromPlainObject(o)
	}
	return addrObject(vmInst, addr)
}

func buildNetHandleObject(h *netHandle) *vm.PlainObject {
	vmInst := h.vmInst
	obj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	fn := func(name string, arity int, f func(args []vm.Value) (vm.Value, error)) {
		obj.SetOwn(name, vm.NewNativeFunction(arity, true, name, f))
	}
	arg := func(args []vm.Value, i int) vm.Value {
		if i < len(args) {
			return args[i]
		}
		return vm.Undefined
	}
	// A StreamBase in Node's terms: a consumer such as the HTTP parser may
	// take its onread over (parser.consume(handle)).
	obj.SetOwn("isStreamBase", vm.True)
	fn("readStart", 0, func(_ []vm.Value) (vm.Value, error) {
		h.mu.Lock()
		h.reading = true
		h.updateOpLocked()
		h.deliverLaterLocked()
		h.mu.Unlock()
		h.cond.Broadcast()
		return vm.Undefined, nil
	})
	fn("release", 0, func(_ []vm.Value) (vm.Value, error) {
		h.release()
		return vm.Undefined, nil
	})
	fn("readStop", 0, func(_ []vm.Value) (vm.Value, error) {
		h.mu.Lock()
		h.reading = false
		h.updateOpLocked()
		h.mu.Unlock()
		return vm.Undefined, nil
	})
	// write returns true when every byte went out synchronously (libuv's
	// try_write succeeding), in which case the callback is not called and
	// the caller completes the write itself, as Node's afterWriteDispatched
	// does for a request that is not async. Otherwise the rest is queued.
	fn("write", 2, func(args []vm.Value) (vm.Value, error) {
		src := valueToBytes(vmInst, arg(args, 0))
		h.mu.Lock()
		if !h.closed && h.ready && !h.writing && len(h.writeQ) == 0 && h.conn != nil && len(src) > 0 {
			n, werr, ok := tryWriteRaw(h.conn, src)
			if ok && werr == nil {
				h.bytesWritten.Add(int64(n))
				if n == len(src) {
					h.mu.Unlock()
					return vm.True, nil
				}
				src = src[n:]
			}
		}
		h.mu.Unlock()
		data := append([]byte(nil), src...)
		h.enqueue(netWriteReq{data: data, cb: arg(args, 1)})
		return vm.Undefined, nil
	})
	fn("shutdown", 1, func(args []vm.Value) (vm.Value, error) {
		h.enqueue(netWriteReq{shutdown: true, cb: arg(args, 0)})
		return vm.Undefined, nil
	})
	fn("close", 1, func(args []vm.Value) (vm.Value, error) {
		h.close(arg(args, 0))
		return vm.Undefined, nil
	})
	// reset closes with SO_LINGER 0 so the peer sees ECONNRESET.
	fn("reset", 1, func(args []vm.Value) (vm.Value, error) {
		if tc, ok := h.socketConn().(*net.TCPConn); ok {
			_ = tc.SetLinger(0)
		}
		h.close(arg(args, 0))
		return vm.Undefined, nil
	})
	fn("connect", 5, func(args []vm.Value) (vm.Value, error) {
		opts := arg(args, 0)
		cb := arg(args, 1)
		var o *vm.PlainObject
		if opts.Type() == vm.TypeObject {
			o = opts.AsPlainObject()
		}
		timeout := time.Duration(getIntOpt(o, "timeout", 0)) * time.Millisecond
		h := h.socket()
		if path := getStrOpt(o, "path", ""); path != "" {
			h.connect("unix", path, "", 0, timeout, cb)
			return vm.Undefined, nil
		}
		address := getStrOpt(o, "address", "127.0.0.1")
		port := getIntOpt(o, "port", 0)
		h.connect("tcp", net.JoinHostPort(address, strconv.Itoa(port)), getStrOpt(o, "localAddress", ""), getIntOpt(o, "localPort", 0), timeout, cb)
		return vm.Undefined, nil
	})
	fn("setNoDelay", 1, func(args []vm.Value) (vm.Value, error) {
		if tc, ok := h.socketConn().(*net.TCPConn); ok {
			_ = tc.SetNoDelay(arg(args, 0).IsTruthy())
		}
		return vm.Undefined, nil
	})
	fn("setKeepAlive", 2, func(args []vm.Value) (vm.Value, error) {
		if tc, ok := h.socketConn().(*net.TCPConn); ok {
			on := arg(args, 0).IsTruthy()
			_ = tc.SetKeepAlive(on)
			if d := arg(args, 1); on && d.IsNumber() && d.ToFloat() > 0 {
				_ = tc.SetKeepAlivePeriod(time.Duration(d.ToFloat()) * time.Second)
			}
		}
		return vm.Undefined, nil
	})
	fn("getsockname", 0, func(_ []vm.Value) (vm.Value, error) {
		conn := h.socketConn()
		if conn == nil {
			return vm.Undefined, nil
		}
		return sockAddrValue(vmInst, conn.LocalAddr()), nil
	})
	fn("getpeername", 0, func(_ []vm.Value) (vm.Value, error) {
		conn := h.socketConn()
		if conn == nil {
			return vm.Undefined, nil
		}
		return sockAddrValue(vmInst, conn.RemoteAddr()), nil
	})
	fn("bytesRead", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.NumberValue(float64(h.bytesRead.Load())), nil
	})
	fn("bytesWritten", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.NumberValue(float64(h.bytesWritten.Load())), nil
	})
	asyncID := netAsyncIDSeq.Add(1)
	fn("fileno", 0, func(_ []vm.Value) (vm.Value, error) {
		fd := -1
		if sc, ok := h.socketConn().(syscall.Conn); ok {
			if raw, err := sc.SyscallConn(); err == nil {
				_ = raw.Control(func(f uintptr) { fd = int(f) })
			}
		}
		return vm.NumberValue(float64(fd)), nil
	})
	fn("getAsyncId", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.NumberValue(float64(asyncID)), nil
	})
	fn("ref", 0, func(_ []vm.Value) (vm.Value, error) {
		h.setRef(true)
		return vm.Undefined, nil
	})
	fn("unref", 0, func(_ []vm.Value) (vm.Value, error) {
		h.setRef(false)
		return vm.Undefined, nil
	})
	fn("hasRef", 0, func(_ []vm.Value) (vm.Value, error) {
		h.mu.Lock()
		defer h.mu.Unlock()
		return vm.BooleanValue(h.refed), nil
	})
	return obj
}

// socketConn is the conn of the handle at the bottom, for socket options and
// addresses. It is nil before the handle is connected.
func (h *netHandle) socketConn() net.Conn {
	b := h.socket()
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.conn
}

// closeWrite ends the write side of a conn and of every conn under it: a TLS
// layer sends close_notify, then the socket a FIN, as Node's TLSWrap does.
func closeWrite(conn net.Conn) error {
	if tc, ok := conn.(*tls.Conn); ok {
		// As in Node it does not matter if the peer cannot get close_notify
		// any more, or if there was no handshake to end.
		_ = tc.CloseWrite()
		return closeWrite(tc.NetConn())
	}
	if t, ok := conn.(*tlsTransport); ok {
		return closeWrite(t.Conn)
	}
	if cw, ok := conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// ---- server handle ----

type netServerHandle struct {
	vmInst *vm.VM
	rt     runtime.AsyncRuntime
	obj    *vm.PlainObject

	mu      sync.Mutex
	ln      net.Listener
	closed  bool
	refed   bool
	opHeld  bool
	started bool
}

func (s *netServerHandle) updateOpLocked() {
	want := s.refed && !s.closed
	if want == s.opHeld {
		return
	}
	s.opHeld = want
	if want {
		s.rt.BeginExternalOp()
	} else {
		s.rt.EndExternalOp()
	}
}

func (s *netServerHandle) acceptLoop() {
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed || errors.Is(err, net.ErrClosed) {
				return
			}
			if isTimeoutErr(err) {
				continue
			}
			info := netErrInfo(err, "accept")
			scheduleNative(s.rt, func() {
				if fn, ok := s.obj.Get("onerror"); ok && fn.IsCallable() {
					callJSCallback(s.vmInst, fn, info.toValue(s.vmInst))
				}
			})
			time.Sleep(10 * time.Millisecond)
			continue
		}
		scheduleNative(s.rt, func() {
			s.mu.Lock()
			closed := s.closed
			s.mu.Unlock()
			if closed {
				_ = conn.Close()
				return
			}
			h := newNetHandle(s.vmInst)
			h.attach(conn)
			fn, ok := s.obj.Get("onconnection")
			if !ok || !fn.IsCallable() {
				h.close(vm.Undefined)
				return
			}
			if _, err := s.vmInst.Call(fn, vm.NewValueFromPlainObject(s.obj), []vm.Value{vm.NewValueFromPlainObject(h.obj)}); err != nil {
				reportUncaughtCallbackException(s.vmInst, err)
			}
		})
	}
}

// netListen binds synchronously (like uv_tcp_bind+uv_listen) and returns
// either a server handle or an error description.
func netListen(vmInst *vm.VM, o *vm.PlainObject) (vm.Value, *netErrorInfo) {
	var ln net.Listener
	var err error
	backlog := getIntOpt(o, "backlog", 0)
	if fd := getIntOpt(o, "fd", -1); fd >= 0 {
		// A socket that is bound may still have to be told to listen.
		if err := syscall.Listen(fd, cmp.Or(backlog, 511)); err != nil {
			return vm.Undefined, netErrInfo(err, "listen")
		}
		return adoptDescriptor(vmInst, fd, "server", "listen"), nil
	}
	if path := getStrOpt(o, "path", ""); path != "" {
		ln, err = net.Listen("unix", path)
	} else {
		host := getStrOpt(o, "address", "")
		network := "tcp"
		if getBoolOpt(o, "ipv6Only", false) {
			network = "tcp6"
		} else if ip := net.ParseIP(host); ip != nil && ip.To4() != nil {
			network = "tcp4"
		}
		ln, err = listenTCP(network, net.JoinHostPort(host, strconv.Itoa(getIntOpt(o, "port", 0))), getBoolOpt(o, "reusePort", false))
	}
	if err != nil {
		info := netErrInfo(err, "listen")
		if info.code == "UNKNOWN" && strings.Contains(err.Error(), "address already in use") {
			info = &netErrorInfo{code: "EADDRINUSE", errno: -int(syscall.EADDRINUSE), syscall: "listen"}
		}
		return vm.Undefined, info
	}
	if backlog > 0 {
		// Go listens with the system's maximum; say it again.
		_ = syscall.Listen(descriptorOf(ln), backlog)
	}
	return newNetServerHandle(vmInst, ln), nil
}

// newNetServerHandle is the handle object of a listening socket. It accepts
// nothing before start().
func newNetServerHandle(vmInst *vm.VM, ln net.Listener) vm.Value {
	s := &netServerHandle{vmInst: vmInst, rt: vmInst.GetAsyncRuntime(), ln: ln, refed: true}
	atThreadEnd(vmInst, s, func() { _ = ln.Close() })
	fd := descriptorOf(ln)
	s.mu.Lock()
	s.updateOpLocked()
	s.mu.Unlock()
	obj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	s.obj = obj
	netServerRegistry.Store(obj, s)
	fn := func(name string, arity int, f func(args []vm.Value) (vm.Value, error)) {
		obj.SetOwn(name, vm.NewNativeFunction(arity, true, name, f))
	}
	obj.SetOwn("fd", vm.NumberValue(float64(fd)))
	fn("start", 0, func(_ []vm.Value) (vm.Value, error) {
		s.mu.Lock()
		if !s.started && !s.closed {
			s.started = true
			go s.acceptLoop()
		}
		s.mu.Unlock()
		return vm.Undefined, nil
	})
	fn("close", 1, func(args []vm.Value) (vm.Value, error) {
		s.mu.Lock()
		was := s.closed
		s.closed = true
		s.mu.Unlock()
		if !was {
			_ = s.ln.Close()
			netServerRegistry.Delete(obj)
			forgetAtThreadEnd(vmInst, s)
		}
		// Like uv_close: the close completes in the I/O phase whether or
		// not there is a callback, keeping the loop alive for that turn.
		cb := argAt(args, 0)
		scheduleNative(s.rt, func() {
			if cb.IsCallable() {
				callJSCallback(vmInst, cb)
			}
		})
		s.mu.Lock()
		s.updateOpLocked()
		s.mu.Unlock()
		return vm.Undefined, nil
	})
	fn("getsockname", 0, func(_ []vm.Value) (vm.Value, error) {
		return sockAddrValue(vmInst, s.ln.Addr()), nil
	})
	fn("ref", 0, func(_ []vm.Value) (vm.Value, error) {
		s.mu.Lock()
		s.refed = true
		s.updateOpLocked()
		s.mu.Unlock()
		return vm.Undefined, nil
	})
	fn("unref", 0, func(_ []vm.Value) (vm.Value, error) {
		s.mu.Lock()
		s.refed = false
		s.updateOpLocked()
		s.mu.Unlock()
		return vm.Undefined, nil
	})
	fn("hasRef", 0, func(_ []vm.Value) (vm.Value, error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return vm.BooleanValue(s.refed), nil
	})
	return vm.NewValueFromPlainObject(obj)
}

// descriptorOf is the file descriptor of a socket or listener, -1 for one
// that has none.
func descriptorOf(socket any) int {
	fd := -1
	if sc, ok := socket.(syscall.Conn); ok {
		if raw, err := sc.SyscallConn(); err == nil {
			_ = raw.Control(func(n uintptr) { fd = int(n) })
		}
	}
	return fd
}

func listenTCP(network, address string, reusePort bool) (net.Listener, error) {
	lc := net.ListenConfig{}
	if reusePort {
		lc.Control = setReusePort
	}
	return lc.Listen(context.Background(), network, address)
}

// ---- shared helpers (also used by http/fs/zlib/child_process) ----

// valueToBytes accepts either a JS string or a Buffer/TypedArray and
// returns its bytes (a TypedArray's real backing bytes, no string round
// trip).
func valueToBytes(vmInst *vm.VM, v vm.Value) []byte {
	if ta := v.AsTypedArray(); ta != nil {
		if b := typedArrayBytes(ta); b != nil {
			return b
		}
		return nil
	}
	return []byte(v.ToString())
}

// valueToBytesWithEncoding is valueToBytes plus an explicit string
// encoding for the string branch (Writable.write(chunk, encoding)).
func valueToBytesWithEncoding(vmInst *vm.VM, v vm.Value, encoding string) []byte {
	if ta := v.AsTypedArray(); ta != nil {
		if b := typedArrayBytes(ta); b != nil {
			return b
		}
		return nil
	}
	if encoding == "" || normalizeBufferEncoding(encoding) == "utf8" {
		return []byte(v.ToString())
	}
	if b, err := decodeBufferString(v.ToString(), encoding); err == nil {
		return b
	}
	return []byte(v.ToString())
}

// parseWriteEncodingAndCallback pulls the optional encoding/callback pair
// out of a `write(chunk, [encoding], [callback])` argument list, starting
// at index `from`.
func parseWriteEncodingAndCallback(args []vm.Value, from int) (encoding string, cb vm.Value) {
	cb = vm.Undefined
	if len(args) > from {
		if args[from].IsCallable() {
			cb = args[from]
		} else if args[from].IsString() {
			encoding = args[from].ToString()
		}
	}
	if len(args) > from+1 && args[from+1].IsCallable() {
		cb = args[from+1]
	}
	return encoding, cb
}

// scheduleErrorEmit schedules an 'error' emit whose Error value is built
// only once the tick runs on the VM's own thread (constructing an Error
// off-thread races the VM).
func scheduleErrorEmit(vmInst *vm.VM, rt runtime.AsyncRuntime, obj *vm.PlainObject, goErr error) {
	rt.ScheduleNextTick(func() {
		emitOnObject(vmInst, obj, "error", errorValueFromGo(vmInst, goErr))
	})
}

func addrObject(vmInst *vm.VM, addr net.Addr) vm.Value {
	out := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	if addr == nil {
		return vm.NewValueFromPlainObject(out)
	}
	host, portStr, err := net.SplitHostPort(addr.String())
	family := "IPv4"
	if err == nil && strings.Contains(host, ":") {
		family = "IPv6"
	}
	if i := strings.IndexByte(host, '%'); i >= 0 && family == "IPv6" {
		host = host[:i]
	}
	out.SetOwn("address", vm.NewString(host))
	out.SetOwn("family", vm.NewString(family))
	if port, perr := strconv.Atoi(portStr); perr == nil {
		out.SetOwn("port", vm.NumberValue(float64(port)))
	}
	return vm.NewValueFromPlainObject(out)
}

func getStrOpt(opts *vm.PlainObject, key, def string) string {
	if opts == nil {
		return def
	}
	if v, ok := opts.GetOwn(key); ok && !v.IsUndefined() && v.Type() != vm.TypeNull {
		if s := v.ToString(); s != "" {
			return s
		}
	}
	return def
}

func getIntOpt(opts *vm.PlainObject, key string, def int) int {
	if opts == nil {
		return def
	}
	if v, ok := opts.GetOwn(key); ok && v.IsNumber() {
		return int(v.ToFloat())
	}
	return def
}

func getBoolOpt(opts *vm.PlainObject, key string, def bool) bool {
	if opts == nil {
		return def
	}
	if v, ok := opts.GetOwn(key); ok && !v.IsUndefined() && v.Type() != vm.TypeNull {
		return v.IsTruthy()
	}
	return def
}

func declareNet() {
	registerJSShim("net", netShim)
}

func installNetNatives(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok {
		return
	}
	g := gt.AsPlainObject()
	if g == nil {
		return
	}
	b := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	b.SetOwn("newHandle", vm.NewNativeFunction(0, false, "newHandle", func(_ []vm.Value) (vm.Value, error) {
		return vm.NewValueFromPlainObject(newNetHandle(vmInst).obj), nil
	}))
	b.SetOwn("listen", vm.NewNativeFunction(1, false, "listen", func(args []vm.Value) (vm.Value, error) {
		var o *vm.PlainObject
		if len(args) > 0 && args[0].Type() == vm.TypeObject {
			o = args[0].AsPlainObject()
		}
		h, info := netListen(vmInst, o)
		if info != nil {
			return info.toValue(vmInst), nil
		}
		return h, nil
	}))
	// openFd(fd): the handle of an open descriptor, an error description, or
	// undefined if it is of a type that a socket cannot be.
	b.SetOwn("openFd", vm.NewNativeFunction(1, false, "openFd", func(args []vm.Value) (vm.Value, error) {
		return adoptDescriptor(vmInst, int(argAt(args, 0).ToFloat()), "", "open"), nil
	}))
	b.SetOwn("isListener", vm.NewNativeFunction(1, false, "isListener", func(args []vm.Value) (vm.Value, error) {
		_, kind := passableSocket(argAt(args, 0))
		return vm.BooleanValue(kind == "server"), nil
	}))
	b.SetOwn("isIP", vm.NewNativeFunction(1, false, "isIP", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return vm.NumberValue(0), nil
		}
		return vm.NumberValue(float64(isIPString(args[0].ToString()))), nil
	}))
	b.SetOwn("errname", vm.NewNativeFunction(1, false, "errname", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return vm.Undefined, nil
		}
		code := args[0].ToString()
		if e, ok := sysErrno[code]; ok {
			return vm.NewString(errnoMessage(e)), nil
		}
		return vm.Undefined, nil
	}))
	g.SetOwn("__noderatiNetBinding", vm.NewValueFromPlainObject(b))
	installDgramBinding(vmInst, g)
}

// isIPString mirrors node's isIP: 4, 6 or 0. Zone ids are allowed on v6.
func isIPString(s string) int {
	if strings.Contains(s, ":") {
		host := s
		if i := strings.IndexByte(s, '%'); i >= 0 {
			host = s[:i]
			if i == len(s)-1 {
				return 0
			}
		}
		if ip := net.ParseIP(host); ip != nil {
			return 6
		}
		return 0
	}
	if ip := net.ParseIP(s); ip != nil && ip.To4() != nil {
		// net.ParseIP accepts leading zeros on Go < 1.17 only; node rejects them.
		for _, part := range strings.Split(s, ".") {
			if len(part) > 1 && part[0] == '0' {
				return 0
			}
		}
		return 4
	}
	return 0
}
