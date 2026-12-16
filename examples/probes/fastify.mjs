// Real fastify@5: routes, JSON schema validation and serialization,
// hooks, plugins with encapsulation, error handler, inject() (no socket)
// and one real request over a listening socket (compatboard probe).
import Fastify from "fastify";
import { request, show } from "./_http.mjs";

const app = Fastify({ logger: false });
app.addHook("onRequest", async (req) => {
  req.seen = "hooked";
});
app.get("/", async () => ({ hello: "world" }));
app.get("/users/:id", {
  schema: {
    params: { type: "object", properties: { id: { type: "integer" } } },
    response: { 200: { type: "object", properties: { id: { type: "integer" }, seen: { type: "string" } } } },
  },
}, async (req) => ({ id: req.params.id, seen: req.seen, secret: "dropped by serializer" }));
app.post("/sum", {
  schema: { body: { type: "object", required: ["a", "b"], properties: { a: { type: "number" }, b: { type: "number" } } } },
}, async (req) => ({ sum: req.body.a + req.body.b }));
app.register(async (child) => {
  child.decorate("greeting", "from plugin");
  child.get("/plugin", async function () {
    return { msg: this.greeting };
  });
}, { prefix: "/p" });
app.get("/boom", async () => {
  throw new Error("kaboom");
});
app.setErrorHandler((err, req, reply) => {
  reply.code(err.statusCode ?? 500).send({ handled: err.message });
});

const inj = async (opts) => {
  const r = await app.inject(opts);
  console.log(`inject ${opts.method ?? "GET"} ${opts.url} -> ${r.statusCode} ${r.body}`);
};
await inj({ url: "/" });
await inj({ url: "/users/7" });
await inj({ url: "/users/abc" });
await inj({ method: "POST", url: "/sum", payload: { a: 2, b: 40 } });
await inj({ method: "POST", url: "/sum", payload: { a: 2 } });
await inj({ url: "/p/plugin" });
await inj({ url: "/boom" });
await inj({ url: "/nowhere" });
console.log("has decorator outside plugin:", app.hasDecorator("greeting"));

await app.listen({ port: 0, host: "127.0.0.1" });
show("socket GET /users/9", await request(app.server.address().port, "/users/9"));
await app.close();
console.log("closed");
