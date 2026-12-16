package host

import (
	"io"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/nooga/paserati/pkg/vm"
)

// HTTP/1.1 upgrade (WebSocket and friends). The http client and server
// are Go's net/http, so neither side has a JS socket of its own; once a
// connection is upgraded it leaves net/http (Hijack on the server, the
// 101 response's ReadWriteCloser body on the client) and becomes a real
// net.Socket over a netHandle, as Node hands its socket to 'upgrade'.

// isUpgradeRequest reports a request asking to switch protocols
// (Connection: upgrade plus an Upgrade header), as Node's parser does.
func isUpgradeRequest(r *http.Request) bool {
	if r.Header.Get("Upgrade") == "" {
		return false
	}
	for _, v := range r.Header.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

// wrapConnAsSocket attaches conn to a fresh netHandle and returns a
// net.Socket for it. VM thread only.
func wrapConnAsSocket(vmInst *vm.VM, conn net.Conn) vm.Value {
	h := newNetHandle(vmInst)
	h.attach(conn)
	fn := jsNetInternal(vmInst, "wrapHandle")
	if !fn.IsCallable() {
		h.close(vm.Undefined)
		return vm.Undefined
	}
	sock, err := vmInst.Call(fn, vm.Undefined, []vm.Value{vm.NewValueFromPlainObject(h.obj)})
	if err != nil {
		reportUncaughtCallbackException(vmInst, err)
		h.close(vm.Undefined)
		return vm.Undefined
	}
	return sock
}

// rwcConn adapts the client side's 101 body (an io.ReadWriteCloser over
// the transport's conn) to net.Conn.
type rwcConn struct {
	io.ReadWriteCloser
	local, remote net.Addr
}

func (c *rwcConn) LocalAddr() net.Addr                { return c.local }
func (c *rwcConn) RemoteAddr() net.Addr               { return c.remote }
func (c *rwcConn) SetDeadline(t time.Time) error      { return nil }
func (c *rwcConn) SetReadDeadline(t time.Time) error  { return nil }
func (c *rwcConn) SetWriteDeadline(t time.Time) error { return nil }

func addrOrZero(a net.Addr) net.Addr {
	if a == nil {
		return &net.TCPAddr{}
	}
	return a
}
