package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Timeout objects as Node's listOnTimeout runs them: the callback,
// _repeat and _idleTimeout are read from the object when it fires, a
// refresh() keeps a timeout alive (even one that already fired), and a
// duration outside 1..2^31-1 becomes 1 with Node's warnings. The expected
// output was captured from Node v26 running the same script.
func TestTimeoutFieldsAndDurationWarnings(t *testing.T) {
	script := filepath.Join(t.TempDir(), "tm.js")
	src := `const log = [];
process.on('warning', (w) => log.push(w.name + ': ' + w.message.split('\n')[0]));
let n = 0;
const a = setTimeout(() => { log.push('a' + n); if (n++ === 0) a.refresh(); }, 1);
let m = 0;
const b = setTimeout(() => { log.push('b' + m); if (m++ > 0) clearInterval(b); b._repeat = 1; }, 1);
let k = 0;
const c = setInterval(() => { log.push('c' + k++); c._idleTimeout = -1; }, 1);
let dn = 0;
const d = setTimeout(() => {
  log.push('d' + dn);
  if (dn++ === 0) setTimeout(() => d.refresh(), 1);
}, 1);
clearTimeout(setTimeout(() => {}, 2 ** 31));
clearTimeout(setTimeout(() => {}, -5));
clearTimeout(setTimeout(() => {}, -6));
clearTimeout(setTimeout(() => {}, NaN));
clearTimeout(setTimeout(() => {}, undefined));
process.on('exit', () => console.log(log.join('\n')));
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := `TimeoutOverflowWarning: 2147483648 does not fit into a 32-bit signed integer.
TimeoutNegativeWarning: -5 is a negative number.
TimeoutNaNWarning: NaN is not a number.
a0
b0
c0
d0
a1
b1
d1
`
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}

// A sync Utf8Stream opens its file at once but emits 'ready' on the next
// tick, as Node's does, so a listener attached after construction sees
// it. Output captured from Node v26.
func TestUtf8StreamSyncReady(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "u8.js")
	src := `const { Utf8Stream } = require('fs');
const path = require('path');
for (const sync of [false, true]) {
  const dest = path.join(__dirname, 'out-' + sync);
  const s = new Utf8Stream({ dest, sync });
  s.on('ready', () => { console.log('ready', sync); s.write('hi\n'); s.end(); });
  s.on('finish', () => console.log('finish', sync, require('fs').readFileSync(dest, 'utf8').length));
}
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := "ready true\nready false\nfinish true 3\nfinish false 3\n"
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}

// An fs callback runs in the I/O phase, after the nextTick and microtask
// queues, and closing a server keeps the loop alive for the close's I/O
// turn, so a 'beforeExit' listener that listened and closed gets another
// 'beforeExit'. Output captured from Node v26.
func TestIOCallbackOrderAndCloseKeepsLoopAlive(t *testing.T) {
	script := filepath.Join(t.TempDir(), "ord.js")
	src := `const fs = require('fs');
const net = require('net');
const log = [];
fs.stat(__filename, () => log.push('stat cb'));
process.nextTick(() => log.push('tick'));
Promise.resolve().then(() => log.push('microtask'));
let n = 0;
process.on('beforeExit', () => {
  log.push('beforeExit ' + ++n);
  if (n === 1) net.createServer().listen(0, '127.0.0.1').on('listening', function() { log.push('listening'); this.close(); });
});
process.on('exit', () => console.log(log.join('\n')));
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := `tick
microtask
stat cb
beforeExit 1
listening
beforeExit 2
`
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}

// A monkey-patched ReadStream/WriteStream.prototype.open is called to open
// the file, and its 'open' event lets the stream proceed (Node's
// _construct backwards compatibility). Output captured from Node v26.
func TestFsStreamPatchedOpen(t *testing.T) {
	script := filepath.Join(t.TempDir(), "po.js")
	src := `const fs = require('fs');
const path = require('path');
const orig = Object.getOwnPropertyDescriptor(fs.WriteStream.prototype, 'open');
console.log('own open', orig === undefined);
fs.WriteStream.prototype.open = function() {
  console.log('patched open', path.basename(this.path));
  this.fd = fs.openSync(this.path, 'w');
  this.emit('open', this.fd);
};
const out = path.join(__dirname, 'po.out');
const w = fs.createWriteStream(out);
w.on('open', (fd) => console.log('open event', typeof fd));
w.end('hello', () => console.log('written', fs.readFileSync(out, 'utf8')));
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := `own open true
patched open po.out
open event number
written hello
`
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}

// end() on a net.Socket that never connected finishes at once (its
// _final has no handle to shut down) instead of waiting for a 'connect'
// that never comes. Output captured from Node v26.
func TestNetSocketEndWithoutConnect(t *testing.T) {
	script := filepath.Join(t.TempDir(), "ne.js")
	src := `const net = require("net");
const s = new net.Socket();
s.end(() => console.log("end cb", s.writable));
s.on("finish", () => console.log("finish"));
s.on("close", () => console.log("close"));
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := "end cb false\nfinish\n"
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}

// ServerResponse.write after end() calls back with
// ERR_STREAM_WRITE_AFTER_END. Captured from Node v26 (stable over runs).
func TestServerResponseWriteAfterEnd(t *testing.T) {
	script := filepath.Join(t.TempDir(), "wae.js")
	src := `const http = require('http');
const server = http.createServer((req, res) => {
  res.write('hello');
  res.end();
  setImmediate(() => {
    res.write('more', (err) => { console.log('write cb', err.code, err.message); server.close(); });
  });
});
server.listen(0, () => http.get({ port: server.address().port }, (r) => r.resume()));
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := "write cb ERR_STREAM_WRITE_AFTER_END write after end\n"
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}

// Readable map/filter/toArray keep working after their async generator
// has finished: the operator's promise callbacks run later (a paserati
// generator-closure bug, nooga/paserati#755, used to make them throw
// "maybeResume is not defined"). Output captured from Node v26.
func TestStreamOperatorsAfterGeneratorEnds(t *testing.T) {
	script := filepath.Join(t.TempDir(), "smap.js")
	src := `const { Readable } = require('stream');
process.on('unhandledRejection', (e) => console.log('unhandled', e.message));
(async () => {
  console.log(await Readable.from([1, 2, 3, 4]).filter((x) => x % 2 === 0).toArray());
  console.log(await Readable.from([1, 2, 3]).map(async (x) => x * 10, { concurrency: 2 }).toArray());
  for await (const v of Readable.from([1, 2, 3]).map((x) => x)) { console.log('first', v); break; }
  await new Promise((r) => setTimeout(r, 10));
  console.log('done');
})();
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := `[ 2, 4 ]
[ 10, 20, 30 ]
first 1
done
`
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}

// A non-numeric mode to copyFile or access throws (or rejects) with
// ERR_INVALID_ARG_TYPE, as Node's getValidMode. Captured from Node v26.
func TestFsModeValidation(t *testing.T) {
	script := filepath.Join(t.TempDir(), "cf.js")
	src := `const fs = require('fs');
const os = require('os');
const path = require('path');
const p = __filename;
const dest = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'cf-')), 'x');
for (const f of [() => fs.copyFileSync(p, dest, 'r'), () => fs.accessSync(p, 'r'), () => fs.access(p, 'r', () => {})]) {
  try { f(); console.log('no throw'); } catch (e) { console.log(e.name, e.code, e.message); }
}
fs.promises.copyFile(p, dest, 'r').catch((e) => console.log('copyFile rejects', e.code));
fs.promises.access(p, 'r').catch((e) => console.log('access rejects', e.code));
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := `TypeError ERR_INVALID_ARG_TYPE mode must be int32 or null/undefined
TypeError ERR_INVALID_ARG_TYPE mode must be int32 or null/undefined
TypeError ERR_INVALID_ARG_TYPE mode must be int32 or null/undefined
copyFile rejects ERR_INVALID_ARG_TYPE
access rejects ERR_INVALID_ARG_TYPE
`
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}
