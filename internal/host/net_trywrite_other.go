//go:build windows

package host

import (
	"net"
	"syscall"
)

// tryWriteRaw: no synchronous write path here; every write is queued.
func tryWriteRaw(conn net.Conn, data []byte) (int, error, bool) {
	return 0, nil, false
}

// readFD is not supported here.
func readFD(fd uintptr, buf []byte) (int, error) { return 0, syscall.EWINDOWS }
