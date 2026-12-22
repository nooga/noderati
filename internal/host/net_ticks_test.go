package host

import "testing"

// After a socket's callback the process.nextTick queue is emptied, with what
// is added to it on the way, before any promise job runs. An http agent
// depends on it to have a socket back before the next request asks for one.
// Expected output from real Node v26.3.0.
func TestTicksOfASocketCallbackComeBeforePromises(t *testing.T) {
	got := runScriptString(t, `import net from "node:net";
import http from "node:http";
const out = [];
const s = net.createServer((c) => {
  c.on("data", () => {
    Promise.resolve().then(() => out.push("promise"));
    process.nextTick(() => {
      out.push("tick");
      Promise.resolve().then(() => out.push("promise of tick"));
      process.nextTick(() => out.push("tick of tick"));
    });
  });
  c.on("end", () => { c.end(); s.close(); });
});
await new Promise((r) => s.listen(0, "127.0.0.1", r));
net.connect(s.address().port, "127.0.0.1").end("x");
await new Promise((r) => s.on("close", r));

const sockets = new Set();
const h = http.createServer((req, res) => { sockets.add(req.socket); res.end("x"); });
await new Promise((r) => h.listen(0, "127.0.0.1", r));
const agent = new http.Agent({ keepAlive: true });
for (let i = 0; i < 5; i++) {
  await new Promise((r) => http.get({ port: h.address().port, host: "127.0.0.1", agent }, (res) => res.resume().on("end", r)));
}
agent.destroy();
h.close();
out.push(sockets.size + " socket");
out.join(", ")
`)
	if want := "tick, tick of tick, promise, promise of tick, 1 socket"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
