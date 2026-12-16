// Real Koa (npm `koa`), unmodified, running on noderati's
// http.createServer. Koa's own `app.listen(...)` (lib/application.js) is
// `http.createServer(this.callback()).listen(...)` - real Koa middleware
// composition (koa-compose), ctx.body assignment, and its own
// respond()/headersSent handling all run for real here. It listens on an
// ephemeral port, requests two routes itself and closes (compatboard probe).
import Koa from "koa";
import { request, show } from "../probes/_http.mjs";

const app = new Koa();

app.use(async (ctx, next) => {
  await next();
  console.log(`[koa] ${ctx.method} ${ctx.url} -> ${ctx.status}`);
});

app.use(async (ctx) => {
  if (ctx.path === "/hello") {
    ctx.body = "Hello from Koa on noderati!\n";
    return;
  }
  if (ctx.path === "/json") {
    ctx.body = { ok: true, list: [1, 2, 3] };
    return;
  }
  ctx.status = 404;
  ctx.body = "not found\n";
});

const server = app.listen(0, "127.0.0.1", async () => {
  const { port } = server.address();
  console.log("Koa app listening");
  show("GET /hello", await request(port, "/hello"));
  show("GET /json", await request(port, "/json"));
  show("GET /nope", await request(port, "/nope"));
  server.close(() => console.log("closed"));
});
