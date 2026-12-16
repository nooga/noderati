package host

import (
	"os"
	"strings"
	"testing"
)

// Buffer, events, timers, process.nextTick, util, v8, os, dgram and
// diagnostics_channel reject bad arguments with Node's errors:
// testdata/modvalidate/cases.mjs prints name|code|message per case and
// want.txt is its output under real Node (v26.3.0).
func TestModuleValidationMatchesNode(t *testing.T) {
	compareWithNodeOutput(t, "testdata/modvalidate")
}

// child_process spawn/spawnSync/exec*/fork and ChildProcess#spawn
// options are checked as in Node, in Node's order.
func TestChildProcessValidationMatchesNode(t *testing.T) {
	compareWithNodeOutput(t, "testdata/cpvalidate")
}

// http: ClientRequest and Agent options, a path set later, and the
// server response's header, status and body methods.
func TestHTTPValidationMatchesNode(t *testing.T) {
	compareWithNodeOutput(t, "testdata/httpvalidate")
}

// compareWithNodeOutput runs dir/cases.mjs and compares its completion
// value line by line with dir/want.txt, the script's output under Node.
func compareWithNodeOutput(t *testing.T, dir string) {
	t.Helper()
	cases, err := os.ReadFile(dir + "/cases.mjs")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(dir + "/want.txt")
	if err != nil {
		t.Fatal(err)
	}
	got := strings.Split(runScriptString(t, string(cases)), "\n")
	wantLines := strings.Split(strings.TrimRight(string(want), "\n"), "\n")
	for i := 0; i < len(got) || i < len(wantLines); i++ {
		var g, w string
		if i < len(got) {
			g = got[i]
		}
		if i < len(wantLines) {
			w = wantLines[i]
		}
		if g != w {
			t.Errorf("line %d:\n got  %s\n want %s", i+1, g, w)
		}
	}
}
