// The callback and promise forms of fs: they do not block, and
// report what Node does.
const fs = require("fs"), fsp = fs.promises, os = require("os"), path = require("path");
const { execFileSync, spawn } = require("child_process");
const { AsyncLocalStorage } = require("async_hooks");
const dir = fs.mkdtempSync(path.join(os.tmpdir(), "fs-async-"));
const at = (name) => path.join(dir, name);
const cb = (fn, ...args) => new Promise((resolve) => fn(...args, (err, ...r) => resolve(err ? [err.code, err.syscall, err.name] : r)));
const settle = (p) => p.then((v) => ["ok", v], (e) => [e.name, e.code, e.syscall]);
const log = (...a) => console.log(...a);

async function main() {
  // A pipe nobody has written to yet does not hold up timers.
  for (const [name, read] of Object.entries({
    readFile: (f) => cb(fs.readFile, f, "utf8"),
    promise: (f) => fsp.readFile(f, "utf8"),
    handle: async (f) => { const h = await fsp.open(f); try { return await h.readFile("utf8"); } finally { await h.close(); } },
    stream: async (f) => { let s = ""; for await (const c of fs.createReadStream(f, "utf8")) s += c; return s; },
  })) {
    const pipe = at("pipe-" + name);
    execFileSync("mkfifo", [pipe]);
    let ticks = 0;
    const timer = setInterval(() => { if (++ticks === 3) spawn("sh", ["-c", 'echo hi > "$0"', pipe]); }, 5);
    log(name, await read(pipe), ticks >= 3);
    clearInterval(timer);
  }

  // FileHandle.close() waits for what is going on.
  const h = await fsp.open(at("handle"), "w+");
  const w = [h.write("one "), h.write(Buffer.from("two ")), h.writev([Buffer.from("three"), Buffer.from("!")])];
  await h.close();
  log("handle", (await Promise.all(w)).map((r) => r.bytesWritten), fs.readFileSync(at("handle"), "utf8"), h.fd);
  log("closed", await settle(h.read()));

  // Errors, options and empty files.
  log(await cb(fs.readFile, at("none")), await settle(fsp.readFile(at("none"))), await settle(fsp.open(at("none"))));
  log(await cb(fs.readFile, dir), await settle(fsp.readFile(dir)), await settle(fsp.writeFile(dir, "x")));
  log(await cb(fs.read, 9999, Buffer.alloc(1), 0, 1, 0), await cb(fs.writeFile, at("no/dir"), "x"));
  fs.writeFileSync(at("empty"), "");
  log(await cb(fs.readFile, at("empty")), await cb(fs.readFile, at("empty"), "utf8"), await cb(fs.readFile, at("handle"), "base64"));
  await fsp.writeFile(at("w"), "a", { flag: "a" }); await fsp.appendFile(at("w"), Buffer.from("b")); await cb(fs.writeFile, at("w"), "c", { flag: "a", mode: 0o600, flush: true });
  log(fs.readFileSync(at("w"), "utf8"));
  const early = AbortSignal.abort();
  log(await settle(fsp.readFile(at("w"), { signal: early })), await cb(fs.readFile, at("w"), { signal: early }), await settle(fsp.writeFile(at("w2"), "x", { signal: early })), fs.existsSync(at("w2")));
  const late = new AbortController();
  const p = settle(fsp.readFile(at("w"), { signal: late.signal }));
  process.nextTick(() => late.abort());
  log(await p);

  // The callback runs in the caller's async context, after the current turn.
  const store = new AsyncLocalStorage();
  const seen = [];
  await Promise.all([1, 2, 3].map((id) => store.run(id, async () => {
    await new Promise((r) => fs.readFile(at("w"), () => { seen[id - 1] = [store.getStore()]; r(); }));
    await fsp.readFile(at("w"));
    seen[id - 1].push(store.getStore());
  })));
  log(seen);
  const order = [];
  await new Promise((r) => { fs.stat(at("w"), () => {}); fs.readFile(at("w"), () => { order.push("read"); r(); }); process.nextTick(() => order.push("tick")); Promise.resolve().then(() => order.push("micro")); order.push("sync"); });
  log(order);

  // More files at once than there are threads to read them.
  for (let i = 0; i < 300; i++) fs.writeFileSync(at("m" + i), String(i));
  const all = await Promise.all(Array.from({ length: 300 }, (_, i) => fsp.readFile(at("m" + i), "utf8")));
  log(all.every((s, i) => s === String(i)));
}
main().finally(() => fs.rmSync(dir, { recursive: true }));
