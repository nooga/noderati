package host

import (
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/nooga/paserati/pkg/vm"
)

// jsStreamConn is a net.Conn whose bytes come from and go to a JS stream, so
// that TLS can run over any Duplex (Node's JSStreamSocket). The JS half
// (wrapStream in tls.js) feeds what the stream reads into feed and feedEnd,
// and does the writing:
//
//	handle.onwrite(buf, done)   - stream.write
//	handle.onshutdown(done)     - stream.end
//	handle.onflow(on)           - stream.resume or pause
type jsStreamConn struct {
	h *netHandle

	mu           sync.Mutex
	cond         *sync.Cond
	in           [][]byte
	size         int
	inErr        error
	paused       bool
	interrupted  bool // by a past read deadline
	closed       bool
	readBlocked  bool // a goroutine waits for the stream to read
	writeBlocked bool // a goroutine waits for the stream to write
	asking       bool // a goroutine waits for a JS callback of the TLS layer
	users        []*netHandle
}

// jsStreamReadAhead is when the stream is paused.
const jsStreamReadAhead = 256 << 10

func newJSStreamHandle(vmInst *vm.VM) *netHandle {
	h := newNetHandle(vmInst)
	c := &jsStreamConn{h: h, users: []*netHandle{h}}
	c.cond = sync.NewCond(&c.mu)
	h.js = c
	h.conn = c
	h.ready = true
	fn := func(name string, f func(args []vm.Value)) {
		h.obj.SetOwn(name, vm.NewNativeFunction(1, false, name, func(args []vm.Value) (vm.Value, error) {
			f(args)
			return vm.Undefined, nil
		}))
	}
	fn("feed", func(args []vm.Value) {
		b := append([]byte(nil), valueToBytes(vmInst, argAt(args, 0))...)
		c.mu.Lock()
		c.in = append(c.in, b)
		c.size += len(b)
		pause := c.size >= jsStreamReadAhead && !c.paused
		c.paused = c.paused || pause
		c.readBlocked = false
		c.mu.Unlock()
		c.changed()
		if pause {
			h.callJS("onflow", vm.False)
		}
	})
	fn("feedEnd", func([]vm.Value) { c.end(nil) })
	return h
}

// blocked reports which side waits for the stream; for a nil conn, none.
func (c *jsStreamConn) blocked() (read, write bool) {
	if c == nil {
		return false, false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.readBlocked || c.asking, c.writeBlocked
}

func (c *jsStreamConn) setAsking(on bool) {
	c.mu.Lock()
	c.asking = on
	c.mu.Unlock()
	c.changed()
}

// addUser adds a handle whose hold on the event loop depends on blocked.
func (c *jsStreamConn) addUser(h *netHandle) {
	c.mu.Lock()
	c.users = append(c.users, h)
	c.mu.Unlock()
}

// changed wakes the goroutines and lets the handles look at blocked again.
// It must be called without c.mu.
func (c *jsStreamConn) changed() {
	c.cond.Broadcast()
	c.mu.Lock()
	users := c.users
	c.mu.Unlock()
	for _, h := range users {
		h.mu.Lock()
		h.updateOpLocked()
		h.mu.Unlock()
	}
}

func (c *jsStreamConn) end(closeErr error) {
	c.mu.Lock()
	if closeErr != nil {
		c.closed = true
		c.writeBlocked = false
	}
	if c.inErr == nil {
		c.inErr = io.EOF
		if closeErr != nil {
			c.inErr = closeErr
		}
	}
	c.readBlocked = false
	c.mu.Unlock()
	c.changed()
}

func (c *jsStreamConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	for {
		switch {
		case c.closed:
			c.mu.Unlock()
			return 0, net.ErrClosed
		case len(c.in) > 0:
			n := copy(p, c.in[0])
			if c.in[0] = c.in[0][n:]; len(c.in[0]) == 0 {
				c.in = c.in[1:]
			}
			c.size -= n
			resume := c.paused && c.size < jsStreamReadAhead/2
			if resume {
				c.paused = false
				c.h.schedule(func() { c.h.callJS("onflow", vm.True) })
			}
			c.mu.Unlock()
			return n, nil
		case c.inErr != nil:
			defer c.mu.Unlock()
			return 0, c.inErr
		case c.interrupted:
			c.mu.Unlock()
			return 0, os.ErrDeadlineExceeded
		}
		c.readBlocked = true
		c.mu.Unlock()
		c.changed()
		c.mu.Lock()
		for c.readBlocked {
			c.cond.Wait()
		}
	}
}

// ask runs a JS callback of the handle that takes a done(err) and waits.
func (c *jsStreamConn) ask(name string, args ...func() vm.Value) error {
	var err error
	finished := false
	c.h.schedule(func() {
		argv := make([]vm.Value, 0, 2)
		for _, a := range args {
			argv = append(argv, a())
		}
		argv = append(argv, vm.NewNativeFunction(1, false, "done", func(args []vm.Value) (vm.Value, error) {
			c.mu.Lock()
			if !finished {
				finished = true
				c.writeBlocked = false
				if argAt(args, 0).IsTruthy() {
					err = net.ErrClosed
				}
			}
			c.mu.Unlock()
			c.changed()
			return vm.Undefined, nil
		}))
		c.h.callJS(name, argv...)
	})
	c.mu.Lock()
	c.writeBlocked = !finished && !c.closed
	c.mu.Unlock()
	c.changed()
	c.mu.Lock()
	defer c.mu.Unlock()
	for !finished && !c.closed {
		c.cond.Wait()
	}
	if !finished {
		return net.ErrClosed
	}
	return err
}

func (c *jsStreamConn) Write(p []byte) (int, error) {
	data := append([]byte(nil), p...)
	if err := c.ask("onwrite", func() vm.Value { return wrapBuffer(c.h.vmInst, data) }); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (c *jsStreamConn) CloseWrite() error { return c.ask("onshutdown") }

func (c *jsStreamConn) Close() error {
	c.end(net.ErrClosed)
	return nil
}

func (c *jsStreamConn) LocalAddr() net.Addr  { return nil }
func (c *jsStreamConn) RemoteAddr() net.Addr { return nil }

func (c *jsStreamConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	c.interrupted = !t.IsZero() && t.Before(time.Now())
	if c.interrupted {
		c.readBlocked = false
	}
	c.mu.Unlock()
	c.changed()
	return nil
}

func (c *jsStreamConn) SetDeadline(t time.Time) error    { return c.SetReadDeadline(t) }
func (c *jsStreamConn) SetWriteDeadline(time.Time) error { return nil }
