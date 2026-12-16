// Real ioredis against a minimal in-process RESP server (node:net), so the
// client's protocol code, command queue, pipelining, transactions and error
// replies run without a live Redis (compatboard probe).
import net from "node:net";
import Redis from "ioredis";

const store = new Map();
function reply(v) {
  if (v === null) return "$-1\r\n";
  if (typeof v === "number") return `:${v}\r\n`;
  if (Array.isArray(v)) return `*${v.length}\r\n` + v.map(reply).join("");
  if (v instanceof Error) return `-${v.message}\r\n`;
  if (v && v.status) return `+${v.status}\r\n`;
  return `$${Buffer.byteLength(v)}\r\n${v}\r\n`;
}
const OK = { status: "OK" };
let queued = null;
function exec(cmd, args) {
  switch (cmd) {
    case "info": return "# Server\r\nredis_version:7.2.0\r\nloading:0\r\n";
    case "client": case "select": return OK;
    case "ping": return { status: "PONG" };
    case "set": store.set(args[0], args[1]); return OK;
    case "get": return store.has(args[0]) ? store.get(args[0]) : null;
    case "incr": { const n = Number(store.get(args[0]) ?? 0) + 1; store.set(args[0], String(n)); return n; }
    case "del": return args.filter((k) => store.delete(k)).length;
    case "rpush": { const l = store.get(args[0]) ?? []; l.push(...args.slice(1)); store.set(args[0], l); return l.length; }
    case "lrange": { const l = store.get(args[0]) ?? []; const e = Number(args[2]); return l.slice(Number(args[1]), e < 0 ? l.length + e + 1 : e + 1); }
    case "hset": { const h = store.get(args[0]) ?? {}; for (let i = 1; i < args.length; i += 2) h[args[i]] = args[i + 1]; store.set(args[0], h); return (args.length - 1) / 2; }
    case "hgetall": return Object.entries(store.get(args[0]) ?? {}).flat();
    case "quit": return OK;
    default: return new Error(`ERR unknown command '${cmd}'`);
  }
}
const server = net.createServer((sock) => {
  let buf = Buffer.alloc(0);
  sock.on("data", (chunk) => {
    buf = Buffer.concat([buf, chunk]);
    for (;;) {
      // Parse one "*N\r\n($len\r\narg\r\n)*N" command, or wait for more.
      let s = buf.toString("latin1");
      if (!s.startsWith("*")) return;
      let p = s.indexOf("\r\n");
      if (p < 0) return;
      const n = Number(s.slice(1, p));
      let pos = p + 2;
      const parts = [];
      for (let i = 0; i < n; i++) {
        const e = s.indexOf("\r\n", pos);
        if (e < 0) return;
        const len = Number(s.slice(pos + 1, e));
        if (s.length < e + 2 + len + 2) return;
        parts.push(buf.subarray(e + 2, e + 2 + len).toString("utf8"));
        pos = e + 2 + len + 2;
      }
      buf = buf.subarray(pos);
      const [c, ...args] = parts;
      const cmd = c.toLowerCase();
      let out;
      if (cmd === "multi") { queued = []; out = OK; }
      else if (cmd === "exec") { out = queued.map(([qc, qa]) => exec(qc, qa)); queued = null; }
      else if (queued) { queued.push([cmd, args]); out = { status: "QUEUED" }; }
      else out = exec(cmd, args);
      sock.write(reply(out));
      if (cmd === "quit") sock.end();
    }
  });
});
await new Promise((r) => server.listen(0, "127.0.0.1", r));

const redis = new Redis({ host: "127.0.0.1", port: server.address().port, lazyConnect: true, maxRetriesPerRequest: 0, retryStrategy: () => null });
await redis.connect();
console.log("status:", redis.status);
console.log("set:", await redis.set("greeting", "héllo"));
console.log("get:", await redis.get("greeting"));
console.log("get missing:", await redis.get("missing"));
console.log("incr x3:", await redis.incr("n"), await redis.incr("n"), await redis.incr("n"));
console.log("rpush:", await redis.rpush("list", "a", "b", "c"), JSON.stringify(await redis.lrange("list", 0, -1)));
await redis.hset("h", { f1: "v1", f2: "v2" });
console.log("hgetall:", JSON.stringify(await redis.hgetall("h")));
const piped = await redis.pipeline().set("p", "1").incr("p").get("p").exec();
console.log("pipeline:", JSON.stringify(piped));
const tx = await redis.multi().set("t", "x").get("t").exec();
console.log("multi:", JSON.stringify(tx));
try {
  await redis.call("bogus", "arg");
} catch (e) {
  console.log("error reply:", e.name, e.message);
}
console.log("quit:", await redis.quit());
server.close(() => console.log("closed"));
