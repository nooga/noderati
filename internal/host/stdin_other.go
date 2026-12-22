//go:build !unix

package host

import "os"

// stdinWaiter has no way to interrupt a read here.
func stdinWaiter() (wait func() error, cancel func(), release func()) {
	return nil, nil, func() {}
}

func readStdin(_ func() error, buf []byte) (int, error) {
	return os.Stdin.Read(buf)
}
