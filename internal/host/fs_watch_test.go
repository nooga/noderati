package host

import (
	"runtime"
	"testing"
)

// The scripts of these tests print the same under real Node v26 (on macOS).

// fs.watch with its ignore and encoding options and new directories, and the
// StatWatcher of fs.watchFile.
func TestFSWatchAndWatchFile(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("expected output is macOS's: its events and case-insensitive globs")
	}
	got := runScriptString(t, `import fs from "node:fs";
import path from "node:path";
import os from "node:os";
const dir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "wt-")));
const wait = (ms) => new Promise((r) => setTimeout(r, ms));
async function seen(ignore, names, opts = {}) {
  const sub = fs.mkdtempSync(path.join(dir, "d-"));
  fs.mkdirSync(path.join(sub, "nm"));
  const got = new Set();
  const w = fs.watch(sub, { ignore, ...opts }, (type, name) => got.add(String(name)));
  await wait(100);
  for (const n of names) fs.writeFileSync(path.join(sub, n), "x");
  await wait(300);
  w.close();
  // macOS also reports the directory itself and what was made just before.
  return [...got].filter((n) => n !== path.basename(sub) && n !== "nm").sort();
}
const names = [".h", "a.log", "B.LOG", "t.tmp", "keep.txt"];
const out = [];
out.push(await seen(undefined, names));
out.push(await seen(null, names));
out.push(await seen("*.log", names));
out.push(await seen([/\.tmp$/, (n) => n.startsWith("."), "@(keep|zz).*"], names));
out.push(await seen("!(keep).*", names));
out.push(await seen(["**/nm/**", "**/nm"], ["nm/p.json", "top"], { recursive: true }));
out.push(await seen("p.*", ["nm/p.json", "top"], { recursive: true }));
out.push((await seen(undefined, ["ab"], { encoding: "hex" })).includes("6162"));
// A directory made while watching recursively, with a file put in at once.
{
  const sub = fs.mkdtempSync(path.join(dir, "r-"));
  const got = new Set();
  const w = fs.watch(sub, { recursive: true }, (type, name) => got.add(name));
  await wait(100);
  fs.mkdirSync(path.join(sub, "n1/n2"), { recursive: true });
  fs.writeFileSync(path.join(sub, "n1/n2/f"), "x");
  await wait(300);
  w.close();
  out.push([...got].filter((n) => n !== path.basename(sub)).sort());
}
// close() and its event.
{
  const w = fs.watch(dir);
  const order = [];
  w.on("close", () => order.push("close"));
  order.push(w.ref() === w, w.unref() === w);
  w.close();
  w.close();
  order.push("after");
  await wait(20);
  out.push([w.constructor.name, order]);
}
// watchFile: one StatWatcher for each path, which stop() and unwatchFile end.
{
  const f = path.join(dir, "f");
  fs.writeFileSync(f, "a");
  const log = [];
  const l1 = () => log.push("l1");
  const l2 = (c, p) => log.push([c.size, p.size]);
  const a = fs.watchFile(f, { interval: 10 }, l1);
  const b = fs.watchFile(f, { interval: 10 }, l2);
  log.push(a === b, a.constructor.name, typeof a.start, typeof a.stop);
  fs.unwatchFile(f, l1);
  await wait(60);
  fs.writeFileSync(f, "abc");
  await wait(60);
  a.on("stop", () => log.push("stop"));
  a.stop();
  log.push("stopped", a.listenerCount("change"));
  await wait(30);
  fs.unwatchFile(f);
  fs.unwatchFile(f);
  await wait(30);
  const c = fs.watchFile(f, { interval: 10, bigint: true }, l2);
  await wait(60);
  fs.writeFileSync(f, "abcd");
  await wait(60);
  fs.unwatchFile(f);
  log.push(c === a);
  out.push(log.map((x) => (Array.isArray(x) ? x.map(String) : x)));
  const missing = [];
  fs.watchFile(path.join(dir, "gone"), { interval: 10 }, (c, p) => missing.push([c.size, c.mtimeMs, c.nlink, p.ino]));
  await wait(80);
  fs.unwatchFile(path.join(dir, "gone"));
  out.push(missing);
}
const result = JSON.stringify(out);
result
`)
	want := `[[".h","B.LOG","a.log","keep.txt","t.tmp"],[".h","B.LOG","a.log","keep.txt","t.tmp"],[".h","keep.txt","t.tmp"],["B.LOG","a.log"],[".h","keep.txt"],["top"],["top"],true,["n1","n1/n2","n1/n2/f"],["FSWatcher",[true,true,"after","close"]],[true,"StatWatcher","function","function",["3","1"],"stopped",1,"stop",["4","3"],false],[[0,0,0,0]]]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// fs/promises watch checks its options, queues events and ends with the signal.
func TestFSPromisesWatch(t *testing.T) {
	got := runScriptString(t, `import fs from "node:fs";
import path from "node:path";
import os from "node:os";
import { watch } from "node:fs/promises";
const dir = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "wp-")));
const out = [];
const shape = (e) => [e.name, e.code, e.message.split(dir).join("D")];
for (const o of ["utf8", { overflow: "x" }, { maxQueue: "x" }, { persistent: 1 }, { recursive: 1 }, { encoding: "buffer" }, { signal: 1 }, { ignore: 5 }, { ignore: "" }]) {
  try { await watch(dir, o).next(); out.push("ok"); } catch (e) { out.push(shape(e)); }
}
try { await watch(path.join(dir, "zz")).next(); } catch (e) { out.push([e.code, e.syscall, e.filename === e.path, e.message.split(dir).join("D")]); }
try { await watch(dir, { signal: AbortSignal.abort("why") }).next(); } catch (e) { out.push([e.name, e.code, e.message, e.cause]); }
{
  // Events wait for next() in a queue of maxQueue.
  const it = watch(dir, { maxQueue: 1, overflow: "error" });
  const first = it.next();
  await new Promise((r) => setTimeout(r, 100));
  for (let i = 0; i < 5; i++) fs.writeFileSync(path.join(dir, "q" + i), "");
  const { value } = await first;
  out.push([Object.keys(value), Object.getPrototypeOf(value), typeof value.filename]);
  await new Promise((r) => setTimeout(r, 300));
  try { await it.next(); out.push("no error"); } catch (e) { out.push(shape(e)); }
}
{
  const ac = new AbortController();
  setTimeout(() => ac.abort(new Error("stop it")), 100);
  try { for await (const e of watch(dir, { signal: ac.signal })) out.push(e); } catch (e) { out.push([e.name, e.cause.message]); }
}
for (const [f, o] of [[1, () => {}], [path.join(dir, "f"), 5]]) {
  try { fs.watchFile(f, o); } catch (e) { out.push([e.code, e.message.split(dir).join("D")]); }
}
const result = JSON.stringify(out);
result
`)
	want := `[["TypeError","ERR_INVALID_ARG_TYPE","The \"options\" argument must be of type object. Received type string ('utf8')"],["TypeError","ERR_INVALID_ARG_VALUE","The property 'options.overflow' must be one of: 'ignore', 'error'. Received 'x'"],["TypeError","ERR_INVALID_ARG_TYPE","The \"options.maxQueue\" property must be of type number. Received type string ('x')"],["TypeError","ERR_INVALID_ARG_TYPE","The \"options.persistent\" property must be of type boolean. Received type number (1)"],["TypeError","ERR_INVALID_ARG_TYPE","The \"options.recursive\" property must be of type boolean. Received type number (1)"],["TypeError","ERR_INVALID_ARG_VALUE","The argument 'encoding' is invalid encoding. Received 'buffer'"],["TypeError","ERR_INVALID_ARG_TYPE","The \"options.signal\" property must be an instance of AbortSignal. Received type number (1)"],["TypeError","ERR_INVALID_ARG_TYPE","The \"options.ignore\" property must be one of type string or function or an instance of RegExp. Received type number (5)"],["TypeError","ERR_INVALID_ARG_VALUE","The property 'options.ignore' must be a non-empty string. Received ''"],["ENOENT","watch",true,"ENOENT: no such file or directory, watch 'D/zz'"],["AbortError","ABORT_ERR","The operation was aborted","why"],[["eventType","filename"],null,"string"],["Error","ERR_FS_WATCH_QUEUE_OVERFLOW","fs.watch() queued more than 1 events"],["AbortError","stop it"],["ERR_INVALID_ARG_TYPE","The \"path\" argument must be of type string or an instance of Buffer or URL. Received type number (1)"],["ERR_INVALID_ARG_TYPE","The \"listener\" argument must be of type function. Received type number (5)"]]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// path.matchesGlob, as minimatch: extglobs, [:classes:], ranges and case.
func TestMatchesGlobExtglobs(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("expected output is macOS's: its events and case-insensitive globs")
	}
	got := runScriptString(t, `import path from "node:path";
const cases = [["keep.txt", "@(keep|a).*"], ["a.log", "+(a).log"], ["aa.log", "+(a).log"], ["b.log", "!(a).log"], ["a.log", "!(a).log"], ["ab.log", "!(a).log"], ["x.log", "?(x).log"], ["x", "*(x)"], ["A.LOG", "*.log"], ["a", "a/**"], ["a/", "a/**"], ["x.js", "**/*.js"], ["a1", "a[[:digit:]]"], ["ab", "a[[:digit:]]"], ["{a}", "{a}"], ["a3", "a{1..4}"], ["a5", "a{1..4}"], ["c", "{a..c}"], ["..", ".*"], [".x", ".*"], ["file/", "file"], ["file", "file/"], ["a|b", "a|b"], ["a)", "a)"]];
const result = JSON.stringify(cases.map(([p, g]) => path.matchesGlob(p, g) ? 1 : 0));
result
`)
	want := `[1,1,1,1,0,1,1,1,1,0,1,1,1,0,1,1,0,1,0,1,1,0,1,1]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
