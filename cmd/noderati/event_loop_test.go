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
