package main

import (
	"os"
	"testing"
)

// testdata/net/busy-reader.out is what Node (v26) prints for the script.
func TestNetBusyReaderMatchesNode(t *testing.T) {
	want, err := os.ReadFile("testdata/net/busy-reader.out")
	if err != nil {
		t.Fatal(err)
	}
	if got, code := runCLI(t, "testdata/net/busy-reader.js"); got != string(want) || code != 0 {
		t.Errorf("exit status %d, printed\n%s\nwant\n%s", code, got, want)
	}
}
