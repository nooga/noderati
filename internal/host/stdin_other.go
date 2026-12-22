//go:build !unix

package host

import (
	"os"

	"golang.org/x/term"
)

func makeRaw(fd int) (*term.State, error) { return term.MakeRaw(fd) }

// stdinWaiter has no way to interrupt a read here.
func stdinWaiter(_ int) (wait func() error, cancel func(), release func()) {
	return nil, nil, func() {}
}

func readStdin(_ int, _ func() error, buf []byte) (int, error) {
	return os.Stdin.Read(buf)
}
