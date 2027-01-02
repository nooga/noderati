//go:build !windows

package host

import (
	"fmt"
	"io"
	"os"
	"syscall"
	"testing"
)

// A socket over a pipe's descriptor writes at once while the pipe has room,
// as Node's does, so nothing is lost if the program then exits.
func TestNetSocketOverPipeWritesSynchronously(t *testing.T) {
	var fds [2]int
	if err := syscall.Pipe(fds[:]); err != nil {
		t.Fatal(err)
	}
	// The socket takes the write end over and closes it.
	r := os.NewFile(uintptr(fds[0]), "pipe")
	defer r.Close()
	got := runScriptString(t, fmt.Sprintf(`
import net from "net";
const s = new net.Socket({ fd: %d, readable: false, writable: true });
const returned = [s.write("a"), s.write("b"), s.write("c")];
const result = JSON.stringify([returned, s.bytesWritten, s.writableLength]);
s.destroy();
result;
`, fds[1]))
	if want := `[[true,true,true],3,0]`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	data, err := io.ReadAll(r)
	if err != nil || string(data) != "abc" {
		t.Errorf("read %q, %v", data, err)
	}
}
