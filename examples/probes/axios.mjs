// Real axios@1 (its node:http adapter) against a local node:http server:
// GET with params, POST JSON, custom headers, an error status, an
// interceptor and a timeout (compatboard probe).
import http from "node:http";
import axios from "axios";

const server = http.createServer((req, res) => {
  let body = "";
  req.on("data", (c) => (body += c));
  req.on("end", () => {
    if (req.url.startsWith("/slow")) return setTimeout(() => res.end("late"), 2000);
    if (req.url.startsWith("/missing")) {
      res.writeHead(404, { "content-type": "application/json" });
      return res.end(JSON.stringify({ error: "nope" }));
    }
    res.writeHead(200, { "content-type": "application/json", "x-probe": "yes" });
    res.end(JSON.stringify({ method: req.method, url: req.url, body: body ? JSON.parse(body) : null, h: req.headers["x-custom"] ?? null }));
  });
});

await new Promise((r) => server.listen(0, "127.0.0.1", r));
const client = axios.create({ baseURL: `http://127.0.0.1:${server.address().port}` });
client.interceptors.request.use((cfg) => {
  cfg.headers["x-custom"] = "intercepted";
  return cfg;
});

const g = await client.get("/items", { params: { q: "a b", n: 3 } });
console.log("GET", g.status, g.headers["x-probe"], JSON.stringify(g.data));
const p = await client.post("/items", { name: "widget", tags: ["x", "y"] });
console.log("POST", p.status, JSON.stringify(p.data));
try {
  await client.get("/missing");
} catch (e) {
  console.log("404:", e.name, e.response.status, JSON.stringify(e.response.data), axios.isAxiosError(e));
}
try {
  await client.get("/slow", { timeout: 200 });
} catch (e) {
  console.log("timeout:", e.code, e.message);
}
server.closeAllConnections?.();
server.close(() => console.log("closed"));
