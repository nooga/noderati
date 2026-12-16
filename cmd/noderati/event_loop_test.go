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
