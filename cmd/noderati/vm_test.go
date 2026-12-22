package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The scripts in testdata/vm print what node:vm does; the .out files are what
// Node (v26) prints for them.
func TestVMMatchesNode(t *testing.T) {
	scripts, err := filepath.Glob("testdata/vm/*.js")
	if err != nil || len(scripts) == 0 {
		t.Fatal("no scripts", err)
	}
	for _, script := range scripts {
		t.Run(filepath.Base(script), func(t *testing.T) {
			t.Parallel()
			want, err := os.ReadFile(strings.TrimSuffix(script, ".js") + ".out")
			if err != nil {
				t.Fatal(err)
			}
			got, code := runCLI(t, "--no-warnings", "--experimental-vm-modules", script)
			if got != string(want) || code != 0 {
				t.Errorf("exit status %d, printed\n%s\nwant\n%s", code, got, want)
			}
		})
	}
}
