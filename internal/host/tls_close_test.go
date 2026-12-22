package host

import (
	"fmt"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestTLSClosingMatchesNode: every way a TLS connection can end, from either
// side, with the events each side gets, and the server's close() calling back.
func TestTLSClosingMatchesNode(t *testing.T) {
	t.Setenv("TLS_TEST_DIR", writeTestCertPEM(t))
	compareWithNodeOutput(t, "testdata/tlsclose")
}

// TestTLSServerKeepsNothingOfFinishedConnections: a server that has handled
// many connections in sequence has none open, and their goroutines are gone.
func TestTLSServerKeepsNothingOfFinishedConnections(t *testing.T) {
	dir := writeTestCertPEM(t)
	before := runtime.NumGoroutine()
	const n = 300
	got := runScriptString(t, strings.NewReplacer("__DIR__", dir, "__N__", fmt.Sprint(n)).Replace(`import tls from "node:tls";
import fs from "node:fs";
const key = fs.readFileSync("__DIR__/key.pem"), cert = fs.readFileSync("__DIR__/cert.pem");
let handled = 0;
// nobody reads the server's sockets
const s = tls.createServer({ key, cert }, (c) => { handled++; if (c.servername === "end.test") c.end("bye"); });
s.on("tlsClientError", () => handled++); // the client was gone already
await new Promise((r) => s.listen(0, "127.0.0.1", r));
for (let i = 0; i < __N__; i++) {
  await new Promise((resolve, reject) => {
    const c = tls.connect({ port: s.address().port, host: "127.0.0.1", ca: cert, checkServerIdentity() {}, servername: i % 3 === 2 ? "end.test" : "other.test" }, () => { if (i % 3 === 2) c.resume(); else if (i % 3) c.end(); else c.destroy(); });
    c.on("error", reject).on("close", resolve);
  });
}
await new Promise((r) => setTimeout(r, 50));
const open = s._connections;
await new Promise((r) => s.close(r));
handled + " handled, " + open + " open"
`))
	if want := fmt.Sprintf("%d handled, 0 open", n); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	// the ones of the runtime itself stay
	const allowed = 20
	for i := 0; runtime.NumGoroutine() > before+allowed && i < 50; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	if after := runtime.NumGoroutine(); after > before+allowed {
		t.Errorf("%d goroutines before, %d after", before, after)
	}
}
