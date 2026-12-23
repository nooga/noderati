package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// The test binary doubles as noderati: with NODERATI_AS_CLI set it runs
// main() on its arguments, so process.exit and exit statuses are real.
func init() {
	if os.Getenv("NODERATI_AS_CLI") == "1" {
		// A child of the program has only the arguments it was given.
		if len(os.Args) > 1 && os.Args[1] == "-test.run=^$" {
			os.Args = append(os.Args[:1], os.Args[2:]...)
		}
		main()
	}
}

func runCLI(t *testing.T, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(os.Args[0], append([]string{"-test.run=^$"}, args...)...)
	cmd.Env = append(os.Environ(), "NODERATI_AS_CLI=1")
	out, err := cmd.Output()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("run: %v", err)
	}
	return string(out), code
}

// Expected stdout and status captured from real Node (v26).
func TestProcessExitEvents(t *testing.T) {
	script := filepath.Join(t.TempDir(), "exit.js")
	src := `let n = 0;
process.on('beforeExit', (code) => { console.log('beforeExit', code, n); if (n++ < 2) setTimeout(() => console.log('more work', n), 1); });
process.on('exit', (code) => console.log('exit fired', code, process.exitCode));
const mode = process.argv[2];
if (mode === 'code') process.exitCode = 7;
if (mode === 'exit') { setTimeout(() => process.exit(3), 1); }
if (mode === 'throw') { setTimeout(() => { throw new Error('boom'); }, 1); }
console.log('main done');
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		mode string
		out  string
		code int
	}{
		{"plain", "main done\nbeforeExit 0 0\nmore work 1\nbeforeExit 0 1\nmore work 2\nbeforeExit 0 2\nexit fired 0 undefined\n", 0},
		{"code", "main done\nbeforeExit 7 0\nmore work 1\nbeforeExit 7 1\nmore work 2\nbeforeExit 7 2\nexit fired 7 7\n", 7},
		{"exit", "main done\nexit fired 3 3\n", 3},
		{"throw", "main done\nexit fired 1 1\n", 1},
	}
	for _, c := range cases {
		out, code := runCLI(t, script, c.mode)
		if out != c.out || code != c.code {
			t.Errorf("%s: got %q (status %d), want %q (status %d)", c.mode, out, code, c.out, c.code)
		}
	}
}

// An exception thrown by an 'uncaughtException' handler is fatal with
// status 7, as in Node; it must not go back to the handler (a handler that
// overflows the stack used to loop forever). A handler that throws on a
// later tick is still called again. Statuses and stdout from Node v26.
func TestUncaughtExceptionHandlerThatThrows(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		src  string
		out  string
		code int
	}{
		{`process.on("uncaughtException", () => { throw new Error("inner"); }); throw new Error("X");`, "", 7},
		{`function f() { f(); } process.on("uncaughtException", f); throw new Error("X");`, "", 7},
		{`let n = 0; process.on("uncaughtException", (e) => { console.log("caught", e.message); if (++n < 3) setTimeout(() => { throw new Error("again" + n); }, 1); }); throw new Error("X");`, "caught X\ncaught again1\ncaught again2\n", 0},
	}
	for i, c := range cases {
		script := filepath.Join(dir, "u"+string(rune('0'+i))+".js")
		if err := os.WriteFile(script, []byte(c.src), 0o644); err != nil {
			t.Fatal(err)
		}
		out, code := runCLI(t, script)
		if out != c.out || code != c.code {
			t.Errorf("case %d: got %q (status %d), want %q (status %d)", i, out, code, c.out, c.code)
		}
	}
}

// Unhandled promise rejections in each --unhandled-rejections mode. The
// stdout and statuses were captured from Node v26 running the same script.
func TestUnhandledRejectionModes(t *testing.T) {
	script := filepath.Join(t.TempDir(), "rj.js")
	src := `const mode = process.argv[2];
process.on('exit', (c) => console.log('exit', c));
if (mode === 'listener') {
  process.on('unhandledRejection', (r, p) => console.log('unhandledRejection', r.message, p instanceof Promise));
}
if (mode === 'uncaught' || mode === 'strict') {
  process.on('uncaughtException', (e, origin) => console.log('uncaughtException', e.name, e.code, origin));
}
if (mode === 'strict') {
  process.on('unhandledRejection', (r) => console.log('unhandledRejection', String(r)));
}
if (mode === 'late') {
  const p = Promise.reject(new Error('late'));
  queueMicrotask(() => p.catch(() => console.log('caught late')));
} else if (mode === 'uncaught' || mode === 'strict') {
  Promise.reject(42);
} else {
  (async () => { throw new Error('boom'); })().then(() => console.log('never'));
}
console.log('main done');
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		flag, mode, out string
		code            int
	}{
		{"", "plain", "main done\nexit 1\n", 1},
		{"", "listener", "main done\nunhandledRejection boom true\nexit 0\n", 0},
		{"", "uncaught", "main done\nuncaughtException UnhandledPromiseRejection ERR_UNHANDLED_REJECTION unhandledRejection\nexit 0\n", 0},
		{"", "late", "main done\ncaught late\nexit 0\n", 0},
		{"--unhandled-rejections=strict", "strict", "main done\nuncaughtException UnhandledPromiseRejection ERR_UNHANDLED_REJECTION unhandledRejection\nunhandledRejection 42\nexit 0\n", 0},
		{"--unhandled-rejections=warn-with-error-code", "plain", "main done\nexit 1\n", 1},
		{"--unhandled-rejections=none", "plain", "main done\nexit 0\n", 0},
		{"--unhandled-rejections=warn", "plain", "main done\nexit 0\n", 0},
	}
	for _, c := range cases {
		args := []string{script, c.mode}
		if c.flag != "" {
			args = append([]string{c.flag}, args...)
		}
		out, code := runCLI(t, args...)
		if out != c.out || code != c.code {
			t.Errorf("%s %s: got %q (status %d), want %q (status %d)", c.flag, c.mode, out, code, c.out, c.code)
		}
	}
}

// An exception thrown by an 'exit' listener makes the program fail, unless a
// status was set. Expected stdout and status captured from real Node (v26).
func TestExitListenerThrows(t *testing.T) {
	const throws = `process.on("exit", (code) => { console.log(code); throw new Error("x"); });`
	for _, c := range []struct {
		name, src, out string
		code           int
	}{
		{"by itself", throws, "0\n", 1},
		{"module", throws + "export {}", "0\n", 1},
		{"later listeners", throws + `process.on("exit", () => console.log("not reached"));`, "0\n", 1},
		{"process.exit(0)", throws + `process.exit(0);`, "0\n", 0},
		{"exitCode", throws + `process.exitCode = 3;`, "3\n", 3},
		{"exitCode in the listener", `process.on("exit", () => { process.exitCode = 9; throw 1; });`, "", 9},
		{"after an exception", throws + `throw new Error("first");`, "1\n", 1},
		{"after a rejection", throws + `Promise.reject(new Error("first"));`, "1\n", 1},
		{"after a handler threw", throws + `process.on("uncaughtException", () => { throw new Error("y"); }); throw 1;`, "", 7},
		{"handled", throws + `process.on("uncaughtException", () => console.log("handled"));`, "0\nhandled\n", 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			ext := ".cjs"
			if c.name == "module" {
				ext = ".mjs"
			}
			script := filepath.Join(t.TempDir(), "exit"+ext)
			if err := os.WriteFile(script, []byte(c.src), 0o644); err != nil {
				t.Fatal(err)
			}
			if out, code := runCLI(t, script); out != c.out || code != c.code {
				t.Errorf("got %q, status %d; want %q, status %d", out, code, c.out, c.code)
			}
		})
	}
}
