//go:build windows

package host

import "net"

// tryWriteRaw: no synchronous write path here; every write is queued.
func tryWriteRaw(conn net.Conn, data []byte) (int, error, bool) {
	return 0, nil, false
}
