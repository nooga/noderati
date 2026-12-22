package main

import (
	"os"
	"testing"
)

// import() starts loading in a job of its own, so the program goes on before
// the module runs, whatever kind of module it is. The .out files in
// testdata/import-order are what Node (v26) prints.
func TestImportOrderMatchesNode(t *testing.T) {
	for _, name := range []string{"main.mjs", "main.cjs"} {
		t.Run(name, func(t *testing.T) {
			path := "testdata/import-order/" + name
			want, err := os.ReadFile(path + ".out")
			if err != nil {
				t.Fatal(err)
			}
			if got, code := runCLI(t, path); got != string(want) || code != 0 {
				t.Errorf("exit %d\n--- got\n%s\n--- want\n%s", code, got, want)
			}
		})
	}
}
