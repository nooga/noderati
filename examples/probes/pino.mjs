// Real pino@10 (a fastify dependency): structured JSON logs to a stream,
// child loggers, serializers, redaction, levels and the transport-free
// destination path (compatboard probe).
import pino from "pino";
import { Writable } from "node:stream";

const lines = [];
const dest = new Writable({
  write(chunk, _enc, cb) {
    lines.push(chunk.toString());
    cb();
  },
});

const log = pino(
  {
    level: "debug",
    base: { app: "probe" },
    timestamp: false,
    redact: ["user.password", "headers.authorization"],
    serializers: { err: pino.stdSerializers.err },
    formatters: { level: (label) => ({ level: label }) },
  },
  dest,
);

log.info("hello");
log.debug({ a: 1, nested: { b: [1, 2] } }, "with object %s", "and format");
log.trace("dropped");
log.warn({ user: { name: "ada", password: "hunter2" }, headers: { authorization: "Bearer x" } });
const child = log.child({ req: 42 });
child.error({ err: new RangeError("boom") }, "failed");
child.level = "error";
child.info("hidden");
child.fatal("seen");
console.log("levels:", pino.levels.labels[30], log.levelVal, child.level, log.isLevelEnabled("trace"));

await new Promise((r) => setImmediate(r));
for (const l of lines) {
  const o = JSON.parse(l);
  if (o.err) o.err.stack = o.err.stack.split("\n")[0];
  console.log(JSON.stringify(o));
}
