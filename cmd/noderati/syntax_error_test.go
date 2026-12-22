//go:build !windows

package main

import (
	"os"
	"testing"
)

// testdata/syntax/errors.out is what Node (v26) prints for the script.
func TestSyntaxErrorsMatchNode(t *testing.T) {
	want, err := os.ReadFile("testdata/syntax/errors.out")
	if err != nil {
		t.Fatal(err)
	}
	if got, code := runCLI(t, "testdata/syntax/errors.js"); got != string(want) || code != 0 {
		t.Errorf("exit %d\n--- got\n%s\n--- want\n%s", code, got, want)
	}
}
