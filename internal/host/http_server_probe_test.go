package host

import "testing"

// A chunked request body reaches the handler with its Transfer-Encoding
// header (net/http lifts it out of the header map; body parsers such as
// express.json() look for it), and a response the handler gave no
// Content-Type goes out without one (net/http would sniff one). Expected
// output from real Node v26.3.0.
func TestHTTPServerChunkedRequestAndNoSniffedType(t *testing.T) {
	got := runScriptString(t, `import http from "node:http";
const done = new Promise((resolve) => {
  const srv = http.createServer((req, res) => {
    let body = "";
    req.on("data", (c) => (body += c));
    req.on("end", () => {
      res.statusCode = req.url === "/plain" ? 404 : 200;
      res.end(`+"`"+`${req.headers["transfer-encoding"]}|${req.headers["content-length"]}|${body}`+"`"+`);
    });
  });
  srv.listen(0, "127.0.0.1", () => {
    const port = srv.address().port;
    const out = [];
    const r = http.request({ host: "127.0.0.1", port, path: "/plain", method: "POST" }, (res) => {
      let d = ""; res.on("data", (c) => (d += c));
      res.on("end", () => { out.push(res.statusCode, res.headers["content-type"] ?? "none", d); srv.close(() => resolve(JSON.stringify(out))); });
    });
    r.write("part1"); r.write("part2"); r.end();
  });
});
const result = await done;
result
`)
	if want := `[404,"none","chunked|undefined|part1part2"]`; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}
