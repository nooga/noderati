// Real vite@5 dev server: createServer, listen on an ephemeral port, serve
// one transformed module to its own request, close (compatboard probe).
import { createServer } from "vite";
import { request } from "./probes/_http.mjs";

console.log("creating vite server...");
const server = await createServer({
  configFile: false,
  root: new URL("./probes/vite-root/", import.meta.url).pathname,
  server: { port: 0, host: "127.0.0.1" },
  logLevel: "silent",
});
await server.listen();
const { port } = server.httpServer.address();
console.log("listening:", typeof port === "number" && port > 0);
const r = await request(port, "/main.js");
console.log("GET /main.js ->", r.status, r.type);
console.log(r.body.replace(/\?t=\d+/g, "?t=T").replace(/\/\/# sourceMappingURL=.*$/m, "").trim());
await server.close();
console.log("closed");
