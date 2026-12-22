package host

import (
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func ptyName(t *testing.T, fd int) string {
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		t.Skip("cannot unlock the pseudo-terminal:", err)
	}
	n, err := unix.IoctlGetInt(fd, unix.TIOCGPTN)
	if err != nil {
		t.Skip("cannot name the pseudo-terminal:", err)
	}
	return "/dev/pts/" + strconv.Itoa(n)
}
