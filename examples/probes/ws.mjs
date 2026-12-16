// Real ws@8: a WebSocketServer and a client in one process, over a real
// HTTP upgrade: text and binary messages, ping/pong, JSON round trips,
// broadcast, close codes and reasons (compatboard probe).
import { WebSocketServer, WebSocket } from "ws";

const wss = new WebSocketServer({ port: 0, host: "127.0.0.1" });
await new Promise((r) => wss.on("listening", r));
const url = `ws://127.0.0.1:${wss.address().port}/path?x=1`;
const log = (...a) => console.log(...a);

wss.on("connection", (sock, req) => {
  log("server: connection", req.url, req.headers["sec-websocket-protocol"] ?? "");
  sock.on("message", (data, isBinary) => {
    if (isBinary) {
      log("server: binary", Buffer.from(data).toString("hex"));
      sock.send(Buffer.from(data).reverse(), { binary: true });
      return;
    }
    const text = data.toString();
    log("server: text", text);
    if (text === "bye") return sock.close(4000, "server says bye");
    const parsed = (() => { try { return JSON.parse(text); } catch { return null; } })();
    sock.send(parsed ? JSON.stringify({ echo: parsed, n: wss.clients.size }) : text.toUpperCase());
  });
  sock.on("ping", (d) => log("server: ping", d.toString()));
});

const ws = new WebSocket(url, "probe-proto");
const inbox = [];
let wake;
ws.on("message", (data, isBinary) => {
  inbox.push(isBinary ? "bin:" + Buffer.from(data).toString("hex") : "txt:" + data.toString());
  wake?.();
});
const next = () => (inbox.length ? Promise.resolve(inbox.shift()) : new Promise((r) => (wake = () => { wake = null; r(inbox.shift()); })));
await new Promise((r) => ws.on("open", r));
log("client: open", ws.protocol, ws.readyState === WebSocket.OPEN);
ws.send("hello");
log("client got", await next());
ws.send(JSON.stringify({ a: [1, 2, { b: null }] }));
log("client got", await next());
ws.send(Buffer.from([1, 2, 3, 255]));
log("client got", await next());
const pong = new Promise((r) => ws.once("pong", (d) => r(d.toString())));
ws.ping("are you there");
log("client: pong", await pong);
const big = "x".repeat(70000);
ws.send(big);
log("client got big echo length", (await next()).length);
const closed = new Promise((r) => ws.on("close", (code, reason) => r([code, reason.toString()])));
ws.send("bye");
log("client: close", JSON.stringify(await closed));
wss.close(() => log("server closed"));
