package host

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// fs validates its arguments as Node does: path, fd, mode, flags,
// encoding, callback and option checks, in Node's order, with Node's
// messages. want.json is testdata/fsvalidate/cases.js's output under
// real Node v26.3.0 (run as an ES module, with the last line printed).
func TestFSValidationMatchesNode(t *testing.T) {
	cases, err := os.ReadFile("testdata/fsvalidate/cases.js")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/fsvalidate/want.json")
	if err != nil {
		t.Fatal(err)
	}
	got := runScriptString(t, string(cases))
	if got != strings.TrimSpace(string(want)) {
		var g, w []string
		_ = json.Unmarshal([]byte(got), &g)
		_ = json.Unmarshal(want, &w)
		for i := range w {
			if i >= len(g) || g[i] != w[i] {
				gi := "<missing>"
				if i < len(g) {
					gi = g[i]
				}
				t.Errorf("case %d:\n got  %s\n want %s", i, gi, w[i])
			}
		}
		if len(g) != len(w) {
			t.Errorf("got %d results, want %d: %s", len(g), len(w), got)
		}
	}
}
