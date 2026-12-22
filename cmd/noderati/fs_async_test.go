package main

import (
	"os"
	"strings"
	"testing"
)

// testdata/fs/async.out is what Node (v26) prints for the script.
func TestFSAsyncMatchesNode(t *testing.T) {
	t.Parallel()
	want, err := os.ReadFile("testdata/fs/async.out")
	if err != nil {
		t.Fatal(err)
	}
	if got, code := runCLI(t, "testdata/fs/async.js"); got != string(want) || code != 0 {
		t.Errorf("exit status %d, printed\n%s\nwant\n%s", code, got, want)
	}
}

func TestFSAsyncKeepsOrder(t *testing.T) {
	t.Parallel()
	got, code := runCLI(t, "testdata/fs-order.js")
	if code != 0 || strings.TrimSpace(got) != "append true\nwrite true\nread true" {
		t.Errorf("exit status %d, printed\n%s", code, got)
	}
}
