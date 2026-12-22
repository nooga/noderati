//go:build unix

package main

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Piped stdin, run through the real binary. Expected output is real Node's
// (v26.3.0).
func TestPipedStdin(t *testing.T) {
	bin := buildNoderati(t)
	dir := t.TempDir()
	const input = "alpha\nbeta\ngamma\n"
	inputFile := filepath.Join(dir, "input.txt")
	if err := os.WriteFile(inputFile, []byte(input), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(t *testing.T, stdin io.Reader, script string) string {
		t.Helper()
		path := filepath.Join(dir, strings.ReplaceAll(t.Name(), "/", "_")+".mjs")
		if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, path)
		cmd.Stdin = stdin
		var out bytes.Buffer
		cmd.Stdout, cmd.Stderr = &out, &out
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v (timed out: %v)\n%s", err, ctx.Err() != nil, out.String())
		}
		return out.String()
	}

	cases := []struct{ name, script, want string }{
		{"forAwait", `let s = [];
for await (const c of process.stdin) s.push(c);
console.log(s.every(Buffer.isBuffer), JSON.stringify(Buffer.concat(s).toString()));`,
			`true "alpha\nbeta\ngamma\n"` + "\n"},
		{"dataEnd", `const c = [];
process.stdin.on("data", (d) => c.push(d));
process.stdin.on("end", () => console.log(JSON.stringify(Buffer.concat(c).toString())));`,
			`"alpha\nbeta\ngamma\n"` + "\n"},
		{"readable", `let s = "";
process.stdin.on("readable", () => { let c; while ((c = process.stdin.read()) !== null) s += c; });
process.stdin.on("end", () => console.log(s.length));`, "17\n"},
		{"pipe", `process.stdin.pipe(process.stdout);`, input},
		{"setEncoding", `process.stdin.setEncoding("utf8");
let n = 0;
process.stdin.on("data", (d) => (n += typeof d === "string" ? d.length : NaN));
process.stdin.on("end", () => console.log(n));`, "17\n"},
		{"pauseResume", `let n = 0;
process.stdin.on("data", (d) => {
  n += d.length;
  process.stdin.pause();
  setTimeout(() => process.stdin.resume(), 5);
});
process.stdin.on("end", () => console.log(n));`, "17\n"},
		{"readFileSync", `import { readFileSync } from "node:fs";
console.log(readFileSync(0).length);`, "17\n"},
		{"readline", `import readline from "node:readline";
const rl = readline.createInterface({ input: process.stdin });
const lines = [];
for await (const l of rl) lines.push(l);
console.log(lines.join(","));`, "alpha,beta,gamma\n"},
		{"namedImport", `import { stdin } from "node:process";
console.log(stdin === process.stdin, stdin.fd);`, "true 0\n"},
		{"unused", `console.log(typeof process.stdin.on);`, "function\n"},
		// Chunks do not depend on the global Buffer.
		{"globalBufferReplaced", `globalThis.Buffer = undefined;
let n = 0, views = true;
process.stdin.on("data", (d) => { n += d.length; views &&= d instanceof Uint8Array; });
process.stdin.on("end", () => console.log(n, views));`, "17 true\n"},
	}

	sources := []struct {
		name string
		open func(t *testing.T) (io.Reader, string)
	}{
		{"pipe", func(*testing.T) (io.Reader, string) { return strings.NewReader(input), input }},
		{"file", func(t *testing.T) (io.Reader, string) {
			f, err := os.Open(inputFile)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { f.Close() })
			return f, input
		}},
		{"slowPipe", func(*testing.T) (io.Reader, string) {
			r, w := io.Pipe()
			go func() {
				for _, part := range []string{"alpha\nbe", "ta\n", "gamma\n"} {
					time.Sleep(60 * time.Millisecond)
					_, _ = io.WriteString(w, part)
				}
				w.Close()
			}()
			return r, input
		}},
	}

	for _, source := range sources {
		for _, c := range cases {
			t.Run(source.name+"/"+c.name, func(t *testing.T) {
				stdin, _ := source.open(t)
				if got := run(t, stdin, c.script); got != c.want {
					t.Errorf("got  %q\nwant %q", got, c.want)
				}
			})
		}
	}

	t.Run("devNull", func(t *testing.T) {
		// A nil Stdin is the null device.
		if got := run(t, nil, cases[0].script); got != "true \"\"\n" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("closed", func(t *testing.T) {
		sh, err := exec.LookPath("sh")
		if err != nil {
			t.Skip("no sh")
		}
		script := filepath.Join(dir, "closed.mjs")
		if err := os.WriteFile(script, []byte(cases[1].script), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		out, err := exec.CommandContext(ctx, sh, "-c", `"$0" "$1" <&-`, bin, script).CombinedOutput()
		if err != nil || string(out) != "\"\"\n" {
			t.Errorf("got %q, %v", out, err)
		}
	})

	// Input nobody consumes must not keep the process alive.
	t.Run("unusedOpenPipe", func(t *testing.T) {
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		defer w.Close()
		if got := run(t, r, `process.stdin.setEncoding("utf8"); console.log("done");`); got != "done\n" {
			t.Errorf("got %q", got)
		}
	})

	// A paused stdin does not keep the process alive on a pipe that stays
	// open, as in Node, whether the pause comes in the same turn as resume()
	// or once the reader is waiting for input.
	for _, c := range []struct{ name, script string }{
		{"pausedSameTurn", `process.stdin.resume(); process.stdin.pause(); console.log("done");`},
		{"pausedWhileWaiting", `process.stdin.resume();
setTimeout(() => { process.stdin.pause(); console.log("done"); }, 50);`},
		// Node stops here too, though the listener asks for input.
		{"pausedThenReadableListener", `process.stdin.resume();
setTimeout(() => {
  process.stdin.pause();
  process.stdin.on("readable", () => {});
  console.log("done");
}, 50);`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, w, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			defer w.Close()
			if got := run(t, r, c.script); got != "done\n" {
				t.Errorf("got %q", got)
			}
		})
	}

	// read() after a pause starts the reader again, as in Node, for input
	// that arrives only after the pause.
	t.Run("readAfterPause", func(t *testing.T) {
		path := filepath.Join(dir, "readAfterPause.mjs")
		script := `process.stdin.resume();
await new Promise((r) => setTimeout(r, 50));
process.stdin.pause();
await new Promise((r) => setTimeout(r, 20));
console.log("paused");
let c;
while ((c = process.stdin.read()) === null) await new Promise((r) => setTimeout(r, 10));
console.log(String(c));`
		if err := os.WriteFile(path, []byte(script), 0o644); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, path)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		out := bufio.NewReader(stdout)
		if line, err := out.ReadString('\n'); line != "paused\n" {
			t.Fatalf("got %q, %v\n%s", line, err, stderr.String())
		}
		_, _ = io.WriteString(stdin, "hi")
		_ = stdin.Close()
		rest, _ := io.ReadAll(out)
		if err := cmd.Wait(); err != nil || string(rest) != "hi\n" {
			t.Errorf("got %q, %v (timed out: %v)\n%s", rest, err, ctx.Err() != nil, stderr.String())
		}
	})

	t.Run("large", func(t *testing.T) {
		const size = 40 << 20
		got := run(t, io.LimitReader(zeros{}, size), `let n = 0, max = 0;
for await (const c of process.stdin) {
  n += c.length;
  max = Math.max(max, process.memoryUsage().rss);
}
console.log(n, max < 300e6 || max);`)
		if got != "41943040 true\n" {
			t.Errorf("got %q", got)
		}
	})

	t.Run("eval", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, "-e", `process.stdin.on("data", (d) => console.log(String(d).trim()))`)
		cmd.Stdin = strings.NewReader("hi\n")
		out, err := cmd.CombinedOutput()
		if err != nil || string(out) != "hi\n" {
			t.Errorf("got %q, %v", out, err)
		}
	})
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}
