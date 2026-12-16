package host

import "testing"

// Node's legacy constructors work without new (net.Server(), http.Agent(),
// zlib.Gzip(), fs.ReadStream(), readline.Interface(), ...), from a
// util.inherits subclass (EventEmitter.call(this), net.Server.call(this)),
// and as a class's base; util.inherits links a class's prototype.
// Expected output from real Node v26.3.0.
func TestLegacyConstructorsCallableWithoutNew(t *testing.T) {
	got := runScriptString(t, `import net from "node:net"; import http from "node:http"; import https from "node:https"; import tls from "node:tls";
import zlib from "node:zlib"; import fs from "node:fs"; import EventEmitter from "node:events"; import util from "node:util";
import readline from "node:readline"; import { PassThrough } from "node:stream";
const out = [];
const s = net.Server(); out.push(s instanceof net.Server, s.constructor === net.Server, Object.getPrototypeOf(net.Server) === EventEmitter, net.Server.name, net.Server.length);
out.push(http.Server() instanceof http.Server, http.Agent({ keepAlive: true }).keepAlive, https.Agent() instanceof http.Agent, tls.Server() instanceof net.Server, net.Socket() instanceof net.Socket);
out.push(zlib.Gzip() instanceof zlib.Gzip, zlib.Deflate().constructor === zlib.Deflate);
const rs = fs.ReadStream("/dev/null"); out.push(rs instanceof fs.ReadStream); rs.destroy();
const rl = readline.Interface({ input: new PassThrough() }); out.push(rl instanceof readline.Interface); rl.close();
function Legacy() { EventEmitter.call(this); this.tag = 1; }
util.inherits(Legacy, EventEmitter);
const l = new Legacy(); let got = 0; l.on("x", (v) => got = v); l.emit("x", 7); out.push(got, l.tag, typeof l.setMaxListeners, l instanceof EventEmitter);
class Base { constructor() { this.b = 1; } hi() { return "hi"; } }
function Sub() { this.s = 2; } util.inherits(Sub, Base); out.push(new Sub().hi(), Sub.super_ === Base);
function MyServer() { net.Server.call(this); } util.inherits(MyServer, net.Server);
const ms = new MyServer(); out.push(ms instanceof net.Server, typeof ms.listen);
class Agent2 extends http.Agent {} out.push(new Agent2() instanceof http.Agent, http.Agent.defaultMaxSockets);
JSON.stringify(out)
`)
	want := `[true,true,true,"Server",2,true,true,true,true,true,true,true,true,true,7,1,"function",true,"hi",true,true,"function",true,null]`
	if got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// A callable constructor builds its instance with new, not
// Reflect.construct, so Number()/String() in the class body still return
// primitives (nooga/paserati#765); http.get(url) depended on it.
func TestCallableClassBodySeesPrimitiveConversions(t *testing.T) {
	got := runScriptString(t, `
		import { callableClass } from "noderati-internal:legacy";
		class C { constructor(s) { this.n = Number(s); this.s = String(s); } }
		const X = callableClass(C);
		class Y extends X { constructor(s) { super(s); this.y = true; } }
		const a = new X("5"), b = X("6"), c = new Y("7");
		JSON.stringify([typeof a.n, typeof a.s, typeof b.n, typeof c.n, c instanceof Y, c instanceof X, c.y])
	`)
	if got != `["number","string","number","number",true,true,true]` {
		t.Errorf("got %s", got)
	}
}
