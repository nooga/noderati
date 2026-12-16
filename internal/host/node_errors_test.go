package host

import (
	"os"
	"strings"
	"testing"
)

// The shared validators and errors match real Node byte for byte:
// testdata/validators/cases.js runs every validator over a spread of
// values (and the message builders over their edge cases); want.txt is
// that script's output under `node --expose-internals` (v26.3.0), with
// internal/validators and internal/errors standing in for the two
// noderati-internal modules. Regenerate want.txt the same way when Node
// changes.
func TestValidatorsMatchNode(t *testing.T) {
	cases, err := os.ReadFile("testdata/validators/cases.js")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/validators/want.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := runScriptString(t, `import * as V from "noderati-internal:validators";
import { codes } from "noderati-internal:errors";
import { Buffer } from "node:buffer";
`+string(cases))
	gotLines := strings.Split(got, "\n")
	wantLines := strings.Split(strings.TrimRight(string(want), "\n"), "\n")
	for i := 0; i < len(gotLines) || i < len(wantLines); i++ {
		var g, w string
		if i < len(gotLines) {
			g = gotLines[i]
		}
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if g != w {
			t.Errorf("line %d:\n got  %s\n want %s", i+1, g, w)
		}
	}
}
