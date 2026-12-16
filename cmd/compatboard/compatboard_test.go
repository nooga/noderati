package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestModuleBucket(t *testing.T) {
	for name, want := range map[string]string{
		"test-fs-readfile.js":              "fs",
		"test-child-process-exec-env.js":   "child-process",
		"test-http2-client.js":             "http2",
		"test-esm-loader.mjs":              "esm",
		"test-string-decoder.js":           "string-decoder",
		"test-buffer.js":                   "buffer",
		"test-diagnostics-channel-sync.js": "diagnostics-channel",
	} {
		if got := moduleBucket(name); got != want {
			t.Errorf("moduleBucket(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestExtractError(t *testing.T) {
	cases := []struct{ out, want string }{
		{
			"PS4001 [ERROR]: {message: \"Expected values to be strictly equal:\n\nundefined !== 'esm'\n\", stack: \"    at x.js:10:19\", generatedMessage: true, name: \"AssertionError\", code: \"ERR_ASSERTION\"}\n",
			"AssertionError: Expected values to be strictly equal: undefined !== 'esm'",
		},
		{
			"PS4001 [ERROR]: {message: \"Expected values to be strictly deep-equal:\n+ actual - expected\n\n  Comparison {\n+   message: 'a'\n-   message: 'b'\n  }\n\", stack: \"\", name: \"AssertionError\"}",
			"AssertionError: Expected values to be strictly deep-equal: + message: 'a' / - message: 'b'",
		},
		{
			"PS4001 [ERROR]: {message: \"Cannot find module 'cluster'\", stack: \"    at <anonymous> (/x/test/common/index.js:140:23)\"}",
			"Cannot find module 'cluster'",
		},
		{
			"ok\nUncaught exception: TypeError: Cannot convert object to primitive value\n    at emit (x:1)\n",
			"TypeError: Cannot convert object to primitive value",
		},
		{"node:assert:1\nTypeError [ERR_INVALID_ARG_TYPE]: The \"path\" argument\n", "TypeError [ERR_INVALID_ARG_TYPE]: The \"path\" argument"},
		{"", "exit code 3, no error message"},
	}
	for _, c := range cases {
		if got := extractError(c.out, 3); got != c.want {
			t.Errorf("extractError(%q)\n got %q\nwant %q", c.out, got, c.want)
		}
	}
}

func TestNormaliseError(t *testing.T) {
	for in, want := range map[string]string{
		"ENOENT: no such file or directory, open '/tmp/x/a.txt'":    "ENOENT: no such file or directory, open '<path>'",
		"Cannot find module 'path/posix'":                           "Cannot find module 'path/posix'",
		"Expected values to be strictly equal: 1 !== 2":             "Expected values to be strictly equal: N !== N",
		"at file:///Users/a/b.mjs:3:4 failed":                       "at <path> failed",
		"Cannot read properties of undefined (reading 'inspector')": "Cannot read properties of undefined (reading 'inspector')",
	} {
		if got := normaliseError(in); got != want {
			t.Errorf("normaliseError(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestDiscoverAndSkip(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "test", "parallel")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"test-a.js":  "'use strict';\nrequire('../common');\n",
		"test-b.js":  "// Flags: --expose-internals --no-warnings\nrequire('internal/x');\n",
		"test-c.mjs": "// Flags: --no-warnings\nimport '../common/index.mjs';\n",
		"test-d.js":  "const { internalBinding } = x; internalBinding('fs');\n",
		"helper.js":  "",
		"test-e.txt": "",
	}
	for n, s := range files {
		if err := os.WriteFile(filepath.Join(dir, n), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	tests, err := discoverNodeTests(root, []string{"parallel"}, "")
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]nodeTest{}
	for _, tt := range tests {
		got[tt.ID] = tt
	}
	if len(got) != 4 {
		t.Fatalf("found %d tests, want 4: %v", len(got), got)
	}
	if s := got["node/parallel/test-b.js"].Skip; s != "needs --expose-internals" {
		t.Errorf("test-b skip = %q", s)
	}
	if s := got["node/parallel/test-d.js"].Skip; s != "uses internalBinding" {
		t.Errorf("test-d skip = %q", s)
	}
	if f := got["node/parallel/test-c.mjs"].Flags; len(f) != 1 || f[0] != "--no-warnings" {
		t.Errorf("test-c flags = %v", f)
	}
	if got["node/parallel/test-a.js"].Skip != "" {
		t.Errorf("test-a skipped: %q", got["node/parallel/test-a.js"].Skip)
	}
}

func TestExtractErrorUncaughtAssertion(t *testing.T) {
	out := "Uncaught exception: AssertionError [ERR_ASSERTION]: Expected values to be strictly equal:\n\n'a' !== 'b'\n\n    at x (/t.js:1:2)\n"
	want := "AssertionError [ERR_ASSERTION]: Expected values to be strictly equal: 'a' !== 'b'"
	if got := extractError(out, 1); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	out = "Uncaught exception: TypeError: x is not a function\n    at f (/t.js:1:2)\n"
	if got := extractError(out, 1); got != "TypeError: x is not a function" {
		t.Errorf("got %q", got)
	}
}
