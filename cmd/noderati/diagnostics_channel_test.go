package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Node's built-in diagnostics_channel channels: http client and server,
// net sockets and net.server.listen, udp.socket, worker_threads (and
// process 'worker'), child_process and child_process.spawn (including a
// failed spawn's ENOENT error). The script prints the sorted set of
// channel publishes it saw; the expected set was captured from Node v26.
func TestBuiltinDiagnosticsChannels(t *testing.T) {
	script := filepath.Join(t.TempDir(), "dc.js")
	src := `const dc = require('diagnostics_channel');
const http = require('http');
const net = require('net');
const dgram = require('dgram');
const { spawn } = require('child_process');
const { Worker } = require('worker_threads');
const seen = new Set();
const names = ['http.client.request.created', 'http.client.request.start', 'http.client.response.finish',
  'http.server.request.start', 'http.server.response.created', 'http.server.response.finish',
  'net.client.socket', 'net.server.socket', 'udp.socket', 'worker_threads', 'child_process'];
for (const n of names) dc.subscribe(n, (m) => seen.add(n + ':' + Object.keys(m).sort().join(',')));
for (const k of ['start', 'end', 'error', 'asyncStart', 'asyncEnd']) {
  dc.subscribe('tracing:net.server.listen:' + k, () => seen.add('net.server.listen:' + k));
  dc.subscribe('tracing:child_process.spawn:' + k, (m) => seen.add('child_process.spawn:' + k + (m.error ? ':' + m.error.code : '')));
}
process.on('worker', () => seen.add('process worker event'));
process.on('exit', () => console.log([...seen].sort().join('\n')));
dgram.createSocket('udp4').close();
new Worker('0', { eval: true });
spawn('does-not-exist-noderati').on('error', () => {});
spawn(process.execPath, ['-e', '0']);
const ns = net.createServer((sock) => { sock.destroy(); ns.close(); });
ns.listen(0, () => net.connect(ns.address().port).on('error', () => {}));
const server = http.createServer((req, res) => res.end('ok'));
server.listen(0, () => {
  http.get({ port: server.address().port }, (res) => {
    res.resume();
    res.on('end', () => server.close());
  });
});
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := `child_process.spawn:end
child_process.spawn:error:ENOENT
child_process.spawn:start
child_process:process
http.client.request.created:request
http.client.request.start:request
http.client.response.finish:request,response
http.server.request.start:request,response,server,socket
http.server.response.created:request,response
http.server.response.finish:request,response,server,socket
net.client.socket:socket
net.server.listen:asyncEnd
net.server.listen:asyncStart
net.server.socket:socket
process worker event
udp.socket:socket
worker_threads:worker
`
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}

// A spawn that cannot start reports Node's ErrnoException: "spawn <file>
// <CODE>" with code, errno, syscall, path and spawnargs; a command not
// found on PATH is ENOENT. Captured from Node v26.
func TestSpawnErrorShape(t *testing.T) {
	script := filepath.Join(t.TempDir(), "ce.js")
	src := `require("child_process").spawn("does-not-exist-noderati", ["a"]).on("error", e => console.log(JSON.stringify([e.message, e.code, e.errno, e.syscall, e.path, e.spawnargs])));`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := "[\"spawn does-not-exist-noderati ENOENT\",\"ENOENT\",-2,\"spawn does-not-exist-noderati\",\"does-not-exist-noderati\",[\"a\"]]\n"
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}
