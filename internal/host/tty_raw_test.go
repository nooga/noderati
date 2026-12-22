//go:build darwin || linux

package host

import (
	"os"
	"testing"

	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

// openTerminal returns both ends of a new pseudo-terminal.
func openTerminal(t *testing.T) (control, terminal *os.File) {
	t.Helper()
	control, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skip("no pseudo-terminals:", err)
	}
	t.Cleanup(func() { control.Close() })
	name := ptyName(t, int(control.Fd()))
	terminal, err = os.OpenFile(name, os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skip("cannot open the pseudo-terminal:", err)
	}
	t.Cleanup(func() { terminal.Close() })
	return control, terminal
}

// Raw mode must leave "\n" returning to the left edge, or several lines of
// output come out as a staircase.
func TestRawModeKeepsNewlines(t *testing.T) {
	control, terminal := openTerminal(t)
	fd := int(terminal.Fd())
	before, err := term.GetState(fd)
	if err != nil {
		t.Fatal(err)
	}
	state, err := makeRaw(fd)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := terminal.WriteString("one\ntwo\n"); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64)
	n, err := control.Read(buf)
	if err != nil || string(buf[:n]) != "one\r\ntwo\r\n" {
		t.Errorf("the terminal got %q, %v", buf[:n], err)
	}
	raw, err := unix.IoctlGetTermios(fd, ioctlGetTermios)
	if err != nil || raw.Lflag&(unix.ICANON|unix.ECHO|unix.ISIG) != 0 {
		t.Errorf("not raw: %+v, %v", raw, err)
	}
	if err := term.Restore(fd, state); err != nil {
		t.Fatal(err)
	}
	if after, err := term.GetState(fd); err != nil || *after != *before {
		t.Errorf("restored %+v, want %+v (%v)", after, before, err)
	}
}
