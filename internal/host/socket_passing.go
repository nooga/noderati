package host

import (
	"errors"
	"net"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
	"golang.org/x/term"

	"github.com/nooga/paserati/pkg/vm"
)

// socket_passing.go turns the handle objects of net and dgram into the
// sockets under them and back, for handles that go from one process to
// another and for descriptors a program names by number.

var (
	netServerRegistry sync.Map // *vm.PlainObject -> *netServerHandle
	dgramRegistry     sync.Map // *vm.PlainObject -> *dgramHandle
)

// passableSocket is the socket of a handle object and what kind it is
// ("connection", "server" or "udp"); "" if there is none to be sent.
func passableSocket(v vm.Value) (syscall.Conn, string) {
	if v.Type() != vm.TypeObject {
		return nil, ""
	}
	obj := v.AsPlainObject()
	if h := netHandleFromValue(v); h != nil {
		h.mu.Lock()
		defer h.mu.Unlock()
		if sc, ok := h.conn.(syscall.Conn); ok && h.ready && !h.closed {
			return sc, "connection"
		}
		return nil, ""
	}
	if s, ok := netServerRegistry.Load(obj); ok {
		if sc, ok := s.(*netServerHandle).ln.(syscall.Conn); ok {
			return sc, "server"
		}
		return nil, ""
	}
	if d, ok := dgramRegistry.Load(obj); ok {
		h := d.(*dgramHandle)
		h.mu.Lock()
		defer h.mu.Unlock()
		if h.conn != nil && !h.closed {
			return h.conn, "udp"
		}
	}
	return nil, ""
}

// descriptorConn is a connection over something that is not a socket: a
// pipe or a terminal.
type descriptorConn struct{ *os.File }

func (descriptorConn) LocalAddr() net.Addr  { return &net.UnixAddr{Net: "unix"} }
func (descriptorConn) RemoteAddr() net.Addr { return &net.UnixAddr{Net: "unix"} }

var errDescriptorType = errors.New("unsupported fd type")

// socketKind is what a descriptor is, if its sender did not say.
func socketKind(fd int) (string, error) {
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return "", err
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFSOCK:
	case unix.S_IFIFO:
		return "pipe", nil
	case unix.S_IFCHR:
		if term.IsTerminal(fd) {
			return "pipe", nil
		}
		return "", errDescriptorType
	default:
		return "", errDescriptorType
	}
	typ, err := unix.GetsockoptInt(fd, unix.SOL_SOCKET, unix.SO_TYPE)
	if err != nil {
		return "", err
	}
	if typ == unix.SOCK_DGRAM {
		return "udp", nil
	}
	// macOS cannot be asked whether a socket listens; one without a peer is
	// taken to. (A connection whose peer has gone looks the same, so whoever
	// knows better says so.)
	if _, err := unix.Getpeername(fd); err == unix.ENOTCONN {
		return "server", nil
	}
	return "connection", nil
}

// adoptSocket makes a handle object over a copy of fd. The caller still owns
// fd itself.
func adoptSocket(vmInst *vm.VM, fd int, kind string) (vm.Value, error) {
	if kind == "" {
		var err error
		if kind, err = socketKind(fd); err != nil {
			return vm.Undefined, err
		}
	}
	syscall.ForkLock.RLock()
	copied, err := syscall.Dup(fd)
	if err == nil {
		syscall.CloseOnExec(copied)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return vm.Undefined, err
	}
	_ = syscall.SetNonblock(copied, true)
	file := os.NewFile(uintptr(copied), "socket")
	if kind == "pipe" {
		h := newNetHandle(vmInst)
		h.attach(descriptorConn{file})
		return vm.NewValueFromPlainObject(h.obj), nil
	}
	defer file.Close() // the net package makes its own copy
	switch kind {
	case "server":
		ln, err := net.FileListener(file)
		if err != nil {
			return vm.Undefined, err
		}
		return newNetServerHandle(vmInst, ln), nil
	case "udp":
		pc, err := net.FilePacketConn(file)
		if err != nil {
			return vm.Undefined, err
		}
		conn, ok := pc.(*net.UDPConn)
		if !ok {
			_ = pc.Close()
			return vm.Undefined, syscall.EINVAL
		}
		addr, _ := conn.LocalAddr().(*net.UDPAddr)
		h := newDgramHandle(vmInst, addr != nil && addr.IP.To4() == nil)
		h.adopt(conn)
		return vm.NewValueFromPlainObject(h.obj), nil
	}
	conn, err := net.FileConn(file)
	if err != nil {
		return vm.Undefined, err
	}
	h := newNetHandle(vmInst)
	h.attach(conn)
	return vm.NewValueFromPlainObject(h.obj), nil
}

// adoptDescriptor is adoptSocket for a descriptor the program gave by number:
// the handle takes it over, except for the standard ones.
func adoptDescriptor(vmInst *vm.VM, fd int, kind string, syscallName string) vm.Value {
	h, err := adoptSocket(vmInst, fd, kind)
	if err != nil {
		if errors.Is(err, errDescriptorType) {
			return vm.Undefined
		}
		var errno syscall.Errno
		if !errors.As(err, &errno) {
			err = syscall.EINVAL
		}
		return netErrInfo(err, syscallName).toValue(vmInst)
	}
	if _, isFile := fsFile(int64(fd)); fd > 2 && !isFile && !belongsToHandle(fd) {
		_ = syscall.Close(fd)
	}
	return h
}

// belongsToHandle says whether fd is what some handle of this process has
// open, and will close.
func belongsToHandle(fd int) (found bool) {
	look := func(sc syscall.Conn) bool {
		found = sc != nil && descriptorOf(sc) == fd
		return !found
	}
	for _, registry := range []*sync.Map{&netHandleRegistry, &netServerRegistry, &dgramRegistry} {
		registry.Range(func(obj, _ any) bool {
			sc, _ := passableSocket(vm.NewValueFromPlainObject(obj.(*vm.PlainObject)))
			return look(sc)
		})
		if found {
			return true
		}
	}
	return false
}
