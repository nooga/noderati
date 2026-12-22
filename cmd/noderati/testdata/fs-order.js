// Calls on one file happen in the order they were made, waited for or not.
// This is noderati's own promise: Node mixes them up.
const fs = require("fs"), os = require("os"), path = require("path");
const dir = fs.mkdtempSync(path.join(os.tmpdir(), "fs-order-"));
const at = (name) => path.join(dir, name);
const cb = (fn, ...args) => new Promise((resolve, reject) => fn(...args, (err, ...r) => (err ? reject(err) : resolve(r))));
const N = 200, expected = Array.from({ length: N }, (_, i) => i + ",").join("");
(async () => {
  await Promise.all(Array.from({ length: N }, (_, i) => cb(fs.appendFile, at("log"), i + ",")));
  console.log("append", fs.readFileSync(at("log"), "utf8") === expected);
  const w = fs.openSync(at("fd"), "w");
  const writes = Array.from({ length: N }, (_, i) => cb(fs.write, w, i + ","));
  await Promise.all([...writes, cb(fs.fsync, w), cb(fs.close, w)]);
  console.log("write", fs.readFileSync(at("fd"), "utf8") === expected);
  const r = fs.openSync(at("fd"), "r");
  const reads = await Promise.all(Array.from({ length: N }, () => cb(fs.read, r, Buffer.alloc(3), 0, 3, null)));
  fs.closeSync(r);
  console.log("read", reads.map(([n, b]) => b.toString("latin1", 0, n)).join("") === expected.slice(0, 3 * N));
})().finally(() => fs.rmSync(dir, { recursive: true }));
