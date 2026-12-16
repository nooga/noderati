package host

import "testing"

// A child's stdio are real streams (Readable/Writable, 'close' after
// 'end', finished() resolves), 'spawn' fires before 'exit', and stdin is
// destroyed when the child exits - what execa waits on. Expected output
// from real Node v26.3.0.
func TestChildProcessStdioAreStreamsAndSpawnFires(t *testing.T) {
	got := runScriptString(t, `import { spawn } from "node:child_process";
import { Readable, Writable } from "node:stream";
import { finished } from "node:stream/promises";
import { once } from "node:events";
const out = [];
const cp = spawn("cat");
out.push(cp.stdout instanceof Readable, cp.stdin instanceof Writable, cp.stdio[1] === cp.stdout);
const evs = [];
cp.on("spawn", () => evs.push("spawn"));
cp.on("exit", () => evs.push("exit"));
cp.stdout.on("close", () => evs.push("stdout-close"));
let data = "";
cp.stdout.setEncoding("utf8");
cp.stdout.on("data", (d) => (data += d));
cp.stdin.end("hello");
await finished(cp.stdout);
await once(cp, "close");
out.push(data, evs.includes("spawn") && evs.indexOf("spawn") < evs.indexOf("exit"), evs.includes("stdout-close"), cp.stdin.destroyed, cp.stdout.readableEnded);
const cp2 = spawn("true");
await once(cp2, "spawn");
const [code] = await once(cp2, "exit");
out.push(code, cp2.stdin.destroyed);
JSON.stringify(out)
`)
	if want := `[true,true,true,"hello",true,true,true,true,0,true]`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
