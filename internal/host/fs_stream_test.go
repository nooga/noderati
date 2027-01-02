package host

import "testing"

// The scripts of these tests print the same under real Node v26.

// fs.ReadStream and fs.WriteStream: their argument checks, open() replaced
// as graceful-fs replaces it, short and refused writes, flush, patched fs
// functions and FileHandle input.
func TestFSStreamsMatchNode(t *testing.T) {
	got := runScriptString(t, `import fs from "node:fs";
import path from "node:path";
import os from "node:os";
const dir = fs.mkdtempSync(path.join(os.tmpdir(), "st-"));
const f = path.join(dir, "f"), w = path.join(dir, "w");
fs.writeFileSync(f, "hello world");
const out = [];
const closed = (s) => new Promise((r) => s.on("close", r));
const events = (s) => {
  const seen = [];
  for (const ev of ["open", "ready", "data", "end", "finish", "error", "close"]) {
    s.on(ev, (x) => seen.push(ev === "data" ? String(x) : ev === "error" ? "error:" + x.code : ev));
  }
  return seen;
};
const code = (fn) => { try { fn(); return "ok"; } catch (e) { return e.code; } };

// Constructor checks, called with and without new.
for (const C of ["ReadStream", "WriteStream"]) {
  out.push([
    code(() => fs[C](f, "nope")), code(() => fs[C](f, { encoding: "nope" })), code(() => new fs[C](f, 5)),
    code(() => new fs[C](5)), code(() => new fs[C](null, { fd: "1" })), code(() => new fs[C](null, { fd: -1 })),
    code(() => new fs[C](f, { fs: {} })), code(() => new fs[C](f, { fs: { open() {}, read() {}, write() {}, close: 1 } })),
    code(() => new fs[C](f, { fs: { open() {}, write() {}, writev: "x", close() {} } })),
    code(() => fs[C].prototype.autoClose),
  ]);
}

// A subclass made the old way, as graceful-fs makes them: its open() is used.
function Old(p) { if (!(this instanceof Old)) return new Old(p); fs.ReadStream.call(this, p); this.tag = 1; }
Object.setPrototypeOf(Old.prototype, fs.ReadStream.prototype);
Old.prototype.open = function () {
  fs.open(this.path, this.flags, this.mode, (err, fd) => { this.fd = fd; this.emit("open", fd); this.read(); });
};
let s = Old(f);
let seen = events(s);
await closed(s);
out.push([s instanceof fs.ReadStream, s.tag, seen]);
s = fs.createReadStream(f);
s.open = function () { this.emit("error", Object.assign(new Error("x"), { code: "EOPEN" })); };
seen = events(s);
await closed(s);
out.push(seen);

// Short writes go on; EAGAIN and empty writes are retried, but not for ever.
const calls = [];
s = fs.createWriteStream(w, { fs: { open: fs.open, close: fs.close, write(fd, b, o, l, p, cb) { calls.push(l); fs.write(fd, b, o, Math.min(l, 3), p, cb); } } });
seen = events(s);
s.write("abcdefgh");
s.end("12345");
await closed(s);
out.push([calls, fs.readFileSync(w, "utf8"), s.bytesWritten, seen]);
let n = 0;
s = fs.createWriteStream(w, { fs: { open: fs.open, close: fs.close, write(fd, b, o, l, p, cb) { n++; cb(Object.assign(new Error("again"), { code: "EAGAIN" }), 0, b); } } });
seen = events(s);
s.end("x");
await closed(s);
out.push([n, seen]);

// Functions patched onto fs after the stream is made are the ones used.
const write = fs.write;
s = fs.createWriteStream(w);
fs.write = (...a) => process.nextTick(a[a.length - 1], Object.assign(new Error("BAM"), { code: "EBAM" }));
seen = events(s);
s.write("x", (e) => seen.push("cb:" + e.code));
await closed(s);
fs.write = write;
out.push([seen, s.fd]);

// flush syncs after 'finish', before the close.
const order = [];
s = fs.createWriteStream(w, { flush: true, fs: { open: fs.open, write: fs.write, fsync(fd, cb) { order.push("fsync"); cb(); }, close(fd, cb) { order.push("close()"); fs.close(fd, cb); } } });
s.on("finish", () => order.push("finish"));
s.end("y");
await closed(s);
out.push([...order]);

// Streams on a FileHandle use its methods and hold it until they close.
let h = await fs.promises.open(f);
h.on("close", () => order.push("handle"));
const read = h.read;
let reads = 0;
h.read = function (...a) { reads++; return read.apply(this, a); };
order.length = 0;
s = h.createReadStream();
seen = events(s);
await closed(s);
out.push([seen, reads, h.fd, order, code(() => h.createReadStream())]);
h = await fs.promises.open(f);
out.push(code(() => fs.createReadStream(null, { fd: h, fs })));
s = h.createReadStream();
seen = events(s);
const closing = h.close();
await closing;
await new Promise((r) => setTimeout(r, 20));
out.push([seen, h.fd, s.destroyed]);
const result = JSON.stringify(out);
result;
`)
	want := `[["ERR_INVALID_ARG_VALUE","ERR_INVALID_ARG_VALUE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_OUT_OF_RANGE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_THIS"],["ERR_INVALID_ARG_VALUE","ERR_INVALID_ARG_VALUE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_OUT_OF_RANGE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_THIS"],[true,1,["open","hello world","end","close"]],["error:EOPEN","close"],[[8,5,2,5,2],"abcdefgh12345",13,["open","ready","finish","close"]],[6,["open","ready","error:ERR_SYSTEM_ERROR","close"]],[["open","ready","cb:EBAM","error:EBAM","close"],null],["finish","fsync","close()"],[["hello world","end","close"],2,-1,["handle"],"ERR_OUT_OF_RANGE"],"ERR_METHOD_NOT_IMPLEMENTED",[["close"],-1,true]]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// fs.Dir's checks of this and of concurrent operations, and fs.read's of
// its arguments.
func TestFSDirAndReadChecksMatchNode(t *testing.T) {
	got := runScriptString(t, `import fs from "node:fs";
import path from "node:path";
import os from "node:os";
const dir = fs.mkdtempSync(path.join(os.tmpdir(), "dr-"));
fs.writeFileSync(path.join(dir, "a"), "1");
const out = [];
const code = (fn) => { try { fn(); return "ok"; } catch (e) { return e.code; } };
out.push([code(() => new fs.Dir()), code(() => fs.Dir.prototype.path)]);
let d = fs.opendirSync(dir);
out.push([d.path === dir, code(() => d.constructor.prototype.path), code(() => d.read("x")), code(() => d.close("x"))]);
const p = d.read();
out.push([code(() => d.readSync()), code(() => d.closeSync())]);
out.push((await p).name);
out.push(code(() => d.closeSync()));
out.push([code(() => d.read(() => {})), await d.read().catch((e) => e.code), await d.close().catch((e) => e.code)]);
out.push(await new Promise((r) => d.close((e) => r(e.code))));
// FileHandle reads check their position, and fs.read wants its callback.
const h = await fs.promises.open(path.join(dir, "a"));
out.push([code(() => fs.read(h.fd, Buffer.alloc(1), 0, 1, 0)), code(() => fs.read(h.fd, { buffer: null }, () => {}))]);
await h.close();
const result = JSON.stringify(out);
result;
`)
	want := `[["ERR_MISSING_ARGS","ERR_INVALID_THIS"],[true,"ERR_INVALID_THIS","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE"],["ERR_DIR_CONCURRENT_OPERATION","ERR_DIR_CONCURRENT_OPERATION"],"a","ok",["ERR_DIR_CLOSED","ERR_DIR_CLOSED","ERR_DIR_CLOSED"],"ERR_DIR_CLOSED",["ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE"]]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Ranges of open's flags and FileHandle.read's position, and paths that are
// relative to a working directory that changes or is removed.
func TestFSArgumentRangesAndRelativePaths(t *testing.T) {
	got := runScriptString(t, `import fs from "node:fs";
import path from "node:path";
import os from "node:os";
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "ar-")));
const f = path.join(base, "f");
fs.writeFileSync(f, "hello");
const out = [];
const code = (fn) => { try { fn(); return "ok"; } catch (e) { return e.code; } };
const rejects = (p) => p.then(() => "ok", (e) => e.code);
out.push([4294967296, 1.5].map((v) => [code(() => fs.openSync(f, v)), code(() => fs.openSync(f, "r", v))]));
out.push([await rejects(fs.promises.open(f, 4294967296)), await rejects(fs.promises.open(f, 0, 4294967296))]);
const h = await fs.promises.open(f);
const empty = Buffer.alloc(0), buf = Buffer.alloc(4);
out.push([await rejects(h.read(empty, 0, 0, { not: 1 })), await rejects(h.read({ buffer: empty, length: 0, position: "1" }))]);
for (const position of [2n ** 63n, NaN, -2, true]) out.push(await rejects(h.read(buf, 0, 4, position)));
await h.close();
const cwd = process.cwd();
try {
  process.chdir(base);
  out.push([fs.mkdirSync("r/s", { recursive: true }), fs.mkdirSync("r/s", { recursive: true })]);
  const a = fs.mkdtempDisposableSync("a."), b = await fs.promises.mkdtempDisposable("b.");
  process.chdir("r");
  a.remove();
  await b.remove();
  out.push([fs.existsSync(path.join(base, a.path)), fs.existsSync(path.join(base, b.path))]);
  const gone = path.join(base, "gone");
  fs.mkdirSync(gone);
  process.chdir(gone);
  fs.rmdirSync(gone);
  out.push([code(() => fs.mkdirSync("X", { recursive: true })), code(() => fs.mkdirSync("", { recursive: true }))]);
} finally {
  process.chdir(cwd);
}
const result = JSON.stringify(out);
result;
`)
	want := `[[["ERR_OUT_OF_RANGE","ERR_OUT_OF_RANGE"],["ERR_OUT_OF_RANGE","ERR_OUT_OF_RANGE"]],["ERR_OUT_OF_RANGE","ERR_OUT_OF_RANGE"],["ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE"],"ERR_OUT_OF_RANGE","ERR_OUT_OF_RANGE","ERR_OUT_OF_RANGE","ERR_INVALID_ARG_TYPE",["r",null],[false,false],["ENOENT","ENOENT"]]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// realpath follows paths and reports failures as Node does, and the functions
// that return names take an encoding.
func TestFSRealpathAndNameEncodings(t *testing.T) {
	got := runScriptString(t, `import fs from "node:fs";
import path from "node:path";
import os from "node:os";
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "rp-")));
const cwd = process.cwd();
const out = [];
const short = (v) => Buffer.isBuffer(v) ? "Buffer:" + v.toString().replace(base, "B") : String(v).replace(base, "B");
const fail = (e) => [e.code, e.syscall, String(e.path).replace(base, "B")].join(" ");
const t = (fn) => { try { return short(fn()); } catch (e) { return fail(e); } };
try {
  process.chdir(base);
  fs.mkdirSync("a/b", { recursive: true });
  fs.writeFileSync("a/b/f", "x");
  fs.symlinkSync("a/b", "l");
  fs.symlinkSync("c2", "c1");
  fs.symlinkSync("c1", "c2");
  fs.symlinkSync("nothing", "dangling");
  for (const fn of [fs.realpathSync, fs.realpathSync.native]) {
    out.push(["l/f", "l/../b", "./l/", "..", "a/b/f/x", "missing", "dangling", "c1/x"].map((p) => t(() => fn(p)).replace(path.dirname(base), "P")));
    out.push(t(() => fn("l", "buffer")), t(() => fn("l", { encoding: "hex" })).slice(-6));
  }
  for (const realpath of [fs.realpath, fs.realpath.native]) {
    for (const p of ["l/f", "c1"]) {
      out.push(await new Promise((r) => realpath(p, (e, v) => r(e ? fail(e) : short(v)))));
    }
  }
  out.push(await fs.promises.realpath("l/f").then(short), await fs.promises.realpath("c1").catch(fail));
  out.push(fs.readlinkSync("l", "buffer").toString("hex"), fs.readlinkSync("l", "hex"), await fs.promises.readlink("l", "base64"));
  out.push(await new Promise((r) => fs.readlink("l", { encoding: "hex" }, (e, v) => r(v))));
  out.push(fs.readdirSync("a", "hex"), fs.readdirSync("a/b", "buffer").map((b) => b.toString("hex")));
  out.push(fs.readdirSync("a", { encoding: "hex", withFileTypes: true }).map((d) => [d.name, d.isDirectory()]));
  out.push(await fs.promises.readdir("a", "hex"), await new Promise((r) => fs.readdir("a", "base64", (e, v) => r(v))));
  out.push(Buffer.isBuffer(fs.mkdtempSync("p", "buffer")), fs.mkdtempSync("p", "hex").length, (await fs.promises.mkdtemp("p", "hex")).length);
} finally {
  process.chdir(cwd);
}
const result = JSON.stringify(out);
result;
`)
	want := `[["B/a/b/f","ENOENT lstat B/b","B/a/b","P","ENOTDIR lstat B/a/b/f/x","ENOENT lstat B/missing","ENOENT stat B/dangling","ELOOP stat B/c1"],"Buffer:B/a/b","612f62",["B/a/b/f","B/a/b","B/a/b","P","ENOTDIR realpath a/b/f/x","ENOENT realpath missing","ENOENT realpath dangling","ELOOP realpath c1/x"],"Buffer:B/a/b","612f62","B/a/b/f","ELOOP stat B/c1","B/a/b/f","ELOOP realpath c1","B/a/b/f","ELOOP realpath c1","612f62","612f62","YS9i","612f62",["62"],["66"],[["62",true]],["62"],["Yg=="],true,14,14]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// A receiver or option that is not an object throws or is ignored. Both used
// to panic in the VM.
func TestFSNonObjectReceiversAndOptions(t *testing.T) {
	got := runScriptString(t, `
		import fs from "node:fs";
		const out = [];
		for (const v of ["x", 1, undefined, null]) {
			try { out.push(fs.Stats.prototype.isFile.call(v)); } catch (e) { out.push(e.name); }
			try { out.push(fs.Dirent.prototype.isFile.call(v)); } catch (e) { out.push(e.name); }
		}
		out.push(await new Promise((r) => fs.readdir(".", "hex", (e) => r(e))));
		const result = JSON.stringify(out);
		result;
	`)
	want := `["TypeError",false,"TypeError",false,"TypeError","TypeError","TypeError","TypeError",null]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// The options of the stat family, fs.constants, and the times utimes takes.
func TestFSStatOptionsAndTimestamps(t *testing.T) {
	got := runScriptString(t, `import fs from "node:fs";
import path from "node:path";
import os from "node:os";
const base = fs.mkdtempSync(path.join(os.tmpdir(), "st-"));
const f = path.join(base, "f"), none = path.join(base, "none");
fs.writeFileSync(f, "x");
const fd = fs.openSync(f);
const out = [];
const code = (e) => e ? e.code : null;
const cb = (fn, ...args) => new Promise((r) => fn(...args, (e, v) => r([code(e), typeof v])));
const p = (promise) => promise.then((v) => typeof v, (e) => e.code);
const signal = AbortSignal.abort();
out.push(await cb(fs.stat, f, { signal }), await cb(fs.lstat, f, { signal }), await p(fs.promises.stat(f, { signal })));
try { fs.stat(f, { signal: 1 }, () => {}); } catch (e) { out.push(e.code); }
const quiet = { throwIfNoEntry: false };
out.push(typeof fs.statSync(none, quiet), typeof fs.lstatSync(none, quiet), await cb(fs.stat, none, quiet), await cb(fs.lstat, none, quiet));
out.push(await p(fs.promises.stat(none, quiet)), await p(fs.promises.lstat(none, quiet)));
const big = new Proxy({ bigint: true }, {});
out.push(typeof fs.fstatSync(fd, big).dev, typeof fs.statSync(f, big).dev);
out.push(Object.getPrototypeOf(fs.constants), Object.getPrototypeOf(fs.promises.constants));
for (const t of [1, "-1", "", 1.5, new Date(5000)]) out.push(fs._toUnixTimestamp(t));
out.push(fs._toUnixTimestamp(-1) > 1e9);
for (const t of ["x", NaN, null, {}]) { try { fs._toUnixTimestamp(t); } catch (e) { out.push(e.message); } }
for (const t of ["", "-1", new Date(-2000), 7]) { fs.utimesSync(f, t, t); out.push(fs.statSync(f).mtimeMs); }
fs.futimesSync(fd, "3", "4");
out.push(fs.statSync(f).atimeMs, fs.statSync(f).mtimeMs);
fs.closeSync(fd);
const result = JSON.stringify(out);
result;
`)
	want := `[["ABORT_ERR","undefined"],[null,"object"],"object","ERR_INVALID_ARG_TYPE","undefined","undefined",[null,"undefined"],["ENOENT","undefined"],"undefined","ENOENT","bigint","bigint",null,null,1,-1,0,1.5,5,true,"The \"time\" argument must be an instance of Date or an Time in seconds. Received type string ('x')","The \"time\" argument must be an instance of Date or an Time in seconds. Received type number (NaN)","The \"time\" argument must be an instance of Date or an Time in seconds. Received null","The \"time\" argument must be an instance of Date or an Time in seconds. Received an instance of Object",0,-1000,-2000,7000,3000,4000]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// fs/promises rejects the arguments fs throws on.
func TestFSPromisesArgumentChecks(t *testing.T) {
	got := runScriptString(t, `import fs from "node:fs";
import * as p from "node:fs/promises";
import os from "node:os";
const dir = fs.mkdtempSync(os.tmpdir() + "/pr-");
const f = dir + "/f";
fs.writeFileSync(f, "hello");
const h = await p.open(f);
const buf = Buffer.alloc(4);
const calls = [
  () => p.access(f, 8), () => p.access(1), () => p.mkdir(dir + "/m", "x"), () => p.mkdir(dir + "/m", { recursive: 1 }),
  () => p.rmdir(dir + "/none", "x"), () => p.rm(dir + "/none", { force: "x" }), () => p.readdir(1), () => p.readdir(dir, "nope"),
  () => p.unlink(1), () => p.stat(1), () => p.lstat({}), () => p.realpath(1), () => p.realpath(f, "nope"), () => p.readFile(true),
  () => h.read(0, 0, 0, 0), () => h.read("x"), () => h.read(buf, -1), () => h.read(buf, 9), () => h.read({ buffer: 1 }),
];
const out = [];
for (const call of calls) out.push(await call().then(() => "ok", (e) => e.code));
out.push(await h.read(null).then((r) => r.bytesRead), await p.readFile(h, "utf8").then((s) => s.length));
await h.close();
try { fs.rmdirSync(dir + "/none", "x"); } catch (e) { out.push(e.code); }
const result = JSON.stringify(out);
result;
`)
	want := `["ERR_OUT_OF_RANGE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_VALUE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_VALUE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_VALUE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_INVALID_ARG_TYPE","ERR_OUT_OF_RANGE","ERR_OUT_OF_RANGE","ERR_INVALID_ARG_TYPE",5,0,"ERR_INVALID_ARG_TYPE"]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
