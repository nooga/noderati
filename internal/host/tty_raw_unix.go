//go:build unix

package host

import (
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// makeRaw puts the terminal in the raw mode of setRawMode(true), and returns
// the state to restore. Unlike term.MakeRaw it leaves output processing on,
// as libuv does: programs go on ending lines with a bare "\n", which would
// otherwise move down without returning to the left edge.
func makeRaw(fd int) (*term.State, error) {
	state, err := term.MakeRaw(fd)
	if err != nil {
		return nil, err
	}
	raw, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err == nil {
		raw.Oflag |= unix.OPOST | unix.ONLCR
		err = unix.IoctlSetTermios(fd, ioctlSetTermios, raw)
	}
	if err != nil {
		_ = term.Restore(fd, state)
		return nil, err
	}
	return state, nil
}
