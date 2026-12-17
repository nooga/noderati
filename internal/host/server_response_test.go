package host

import "testing"

// http.ServerResponse is a real class: framework test helpers (fastify's
// light-my-request) call ServerResponse.call(this, req) on an object whose
// prototype inherits from it, hand it a socket of their own, and read what
// it wrote. Expected output from real Node v26.3.0.
func TestStandaloneServerResponse(t *testing.T) {
	got := runScriptString(t, `
		import http from "node:http";
		import util from "node:util";
		import { Writable } from "node:stream";
		const chunks = [];
		const sock = new Writable({ write(c, e, cb) { chunks.push(String(c)); cb(); } });
		function Res(req) { http.ServerResponse.call(this, req); this.assignSocket(sock); }
		util.inherits(Res, http.ServerResponse);
		const res = new Res({ method: "GET", httpVersionMajor: 1, httpVersionMinor: 1, headers: {} });
		res.sendDate = false;
		const out = [res instanceof http.ServerResponse, res.statusCode, res.headersSent];
		res.setHeader("X-A", "1");
		res.writeHead(201, { "Content-Type": "text/plain" });
		out.push(res.headersSent, res.statusMessage, JSON.stringify(res.getHeaders()));
		res.write("ab");
		res.end("cd");
		out.push(res.writableEnded, JSON.stringify(chunks.join("")));
		const head = new http.ServerResponse({ method: "HEAD", httpVersionMajor: 1, httpVersionMinor: 1, headers: {} });
		head.sendDate = false;
		const hc = []; head.assignSocket(new Writable({ write(c, e, cb) { hc.push(String(c)); cb(); } }));
		head.end("body");
		out.push(JSON.stringify(hc.join("")));
		try { res.setHeader("Late", "1"); out.push("no throw"); } catch (e) { out.push(e.code); }
		JSON.stringify(out)
	`)
	want := `[true,200,false,true,"Created","{\"x-a\":\"1\",\"content-type\":\"text/plain\"}",true,"\"HTTP/1.1 201 Created\\r\\nX-A: 1\\r\\nContent-Type: text/plain\\r\\nConnection: keep-alive\\r\\nTransfer-Encoding: chunked\\r\\n\\r\\n2\\r\\nab\\r\\n2\\r\\ncd\\r\\n0\\r\\n\\r\\n\"","\"HTTP/1.1 200 OK\\r\\nConnection: keep-alive\\r\\n\\r\\n\"","ERR_HTTP_HEADERS_SENT"]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// Assigning process.env.TZ moves the zone Date uses, as it does in Node.
func TestProcessEnvTZIsLive(t *testing.T) {
	t.Cleanup(func() { applyTimeZone("") })
	got := runScriptString(t, `
		const out = [];
		process.env.TZ = "UTC";
		out.push(new Date(Date.UTC(2026, 5, 1, 12)).getHours());
		process.env.TZ = "Asia/Tokyo";
		out.push(new Date(Date.UTC(2026, 5, 1, 12)).getHours(), process.env.TZ);
		process.env.TZ = "America/New_York";
		out.push(new Date(Date.UTC(2026, 5, 1, 12)).getHours(), Object.keys(process.env).includes("TZ"));
		JSON.stringify(out)
	`)
	want := `[12,21,"Asia/Tokyo",8,true]`
	if got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}
