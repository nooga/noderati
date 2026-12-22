package host

import (
	"bytes"
	"testing"
	"unsafe"

	"golang.org/x/sys/unix"
)

func ptyName(t *testing.T, fd int) string {
	name := make([]byte, 128)
	for _, call := range []struct{ request, arg uintptr }{
		{unix.TIOCPTYGRANT, 0}, {unix.TIOCPTYUNLK, 0}, {unix.TIOCPTYGNAME, uintptr(unsafe.Pointer(&name[0]))},
	} {
		if _, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(fd), call.request, call.arg); errno != 0 {
			t.Skip("cannot set up a pseudo-terminal:", errno)
		}
	}
	return string(name[:bytes.IndexByte(name, 0)])
}
