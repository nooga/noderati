//go:build !windows

package host

import (
	"errors"
	"net"
	"syscall"
)

// tryWriteRaw is libuv's uv_try_write: one non-blocking write(2) on the
// socket. It returns how many bytes went out (0 when the socket would
// block) and a hard error, if any. Only plain TCP and Unix sockets and
// adopted descriptors (a pipe or terminal) qualify; a TLS connection's
// bytes must go through crypto/tls.
func tryWriteRaw(conn net.Conn, data []byte) (int, error, bool) {
	switch conn.(type) {
	case *net.TCPConn, *net.UnixConn, descriptorConn:
	default:
		return 0, nil, false
	}
	sc, ok := conn.(syscall.Conn)
	if !ok {
		return 0, nil, false
	}
	rc, err := sc.SyscallConn()
	if err != nil {
		return 0, nil, false
	}
	var n int
	var werr error
	if err := rc.Write(func(fd uintptr) bool {
		n, werr = syscall.Write(int(fd), data)
		return true
	}); err != nil {
		return 0, nil, false
	}
	if werr != nil {
		if errors.Is(werr, syscall.EAGAIN) || errors.Is(werr, syscall.EINTR) {
			return 0, nil, true
		}
		return 0, werr, true
	}
	if n < 0 {
		n = 0
	}
	return n, nil, true
}

// readFD is read(2).
func readFD(fd uintptr, buf []byte) (int, error) { return syscall.Read(int(fd), buf) }
