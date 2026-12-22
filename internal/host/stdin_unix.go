//go:build unix

package host

import (
	"errors"
	"io"
	"os"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// stdinWaiter prepares a cancellable wait for input on fd 0. wait is nil,
// and so is cancel, when reading cannot block for long (a file or a
// device) or cannot be interrupted.
func stdinWaiter(fd int) (wait func() error, cancel func(), release func()) {
	release = func() {}
	var st unix.Stat_t
	if unix.Fstat(fd, &st) != nil {
		return nil, nil, release
	}
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFIFO, unix.S_IFSOCK:
	case unix.S_IFCHR:
		if !term.IsTerminal(fd) {
			return nil, nil, release
		}
	default:
		return nil, nil, release
	}
	// macOS cannot poll some devices (/dev/tty among them).
	probe := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	if _, err := unix.Poll(probe, 0); err == nil && probe[0].Revents&unix.POLLNVAL != 0 {
		return nil, nil, release
	}
	wakeR, wakeW, err := os.Pipe()
	if err != nil {
		return nil, nil, release
	}
	wakeFd := int32(wakeR.Fd())
	wait = func() error {
		for {
			fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}, {Fd: wakeFd, Events: unix.POLLIN}}
			if _, err := unix.Poll(fds, -1); err != nil {
				if errors.Is(err, unix.EINTR) {
					continue
				}
				return err
			}
			if fds[1].Revents != 0 {
				return errStdinCancelled
			}
			if fds[0].Revents != 0 {
				return nil
			}
		}
	}
	cancel = func() { _, _ = wakeW.Write([]byte{0}) }
	release = func() {
		_ = wakeR.Close()
		_ = wakeW.Close()
	}
	return wait, cancel, release
}

// readStdin reads one chunk, waiting with wait first if there is one.
func readStdin(fd int, wait func() error, buf []byte) (int, error) {
	for {
		if wait != nil {
			if err := wait(); err != nil {
				return 0, err
			}
		}
		n, err := unix.Read(fd, buf)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case errors.Is(err, unix.EAGAIN):
			// Somebody else left the descriptor non-blocking.
			if wait == nil {
				_, _ = unix.Poll([]unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, -1)
			}
			continue
		case err != nil:
			return 0, err
		case n == 0:
			return 0, io.EOF
		}
		return n, nil
	}
}
