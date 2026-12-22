//go:build !windows

package main

import (
	"os"
	"testing"
)

// testdata/ipc/stdio.out is what Node (v26) prints for the script.
func TestSpawnIPCMatchesNode(t *testing.T) {
	want, err := os.ReadFile("testdata/ipc/stdio.out")
	if err != nil {
		t.Fatal(err)
	}
	if got, code := runCLI(t, "testdata/ipc/stdio.js"); got != string(want) || code != 0 {
		t.Errorf("exit %d\n--- got\n%s\n--- want\n%s", code, got, want)
	}
}
