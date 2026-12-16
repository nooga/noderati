import fs from "node:fs";
const out = [];
const t = (f) => { try { f(); out.push("ok"); } catch (e) { out.push(`${e.name}|${e.code}|${e.message}`); } };
const cb = () => {};
for (const b of [undefined, 1, {}, "a\u0000b", Symbol("s")]) {
  t(() => fs.statSync(b)); t(() => fs.stat(b, cb)); t(() => fs.renameSync(b, "x")); t(() => fs.readFileSync(b === 1 ? true : b));
  t(() => fs.mkdtempSync(b)); t(() => fs.linkSync(b, "x")); t(() => fs.symlinkSync(b, "x")); t(() => fs.createReadStream(b));
}
for (const fd of [undefined, "1", -1, 1.5, 2 ** 31]) {
  t(() => fs.fstatSync(fd)); t(() => fs.closeSync(fd)); t(() => fs.fchmodSync(fd, 0o644)); t(() => fs.readSync(fd, Buffer.alloc(1)));
}
t(() => fs.stat("x")); t(() => fs.readFile("x", {}, 1)); t(() => fs.chmodSync("x", "z")); t(() => fs.chmodSync("x", {}));
t(() => fs.chownSync("x", "1", 1)); t(() => fs.chownSync("x", 1, -2)); t(() => fs.mkdirSync("x", { recursive: 1 }));
t(() => fs.openSync("x", "q")); t(() => fs.openSync("x", "r", "z")); t(() => fs.readFileSync("x", "bogus"));
t(() => fs.readSync(1000, "x")); t(() => fs.readSync(1000, Buffer.alloc(4), -1)); t(() => fs.readSync(1000, Buffer.alloc(4), 0, 10));
t(() => fs.readSync(1000, Buffer.alloc(4), 0, 1, "x")); t(() => fs.writeSync(1000, 5)); t(() => fs.writeSync(1000, Buffer.alloc(1), 0, 9));
t(() => fs.writeFileSync("x", 5)); t(() => fs.readvSync(1000, [1])); t(() => fs.writevSync(1000, "x"));
t(() => fs.symlinkSync("a", "b", "bogus")); t(() => fs.accessSync("x", "x")); t(() => fs.accessSync("x", 99));
t(() => fs.copyFileSync("a", "b", 99)); t(() => fs.futimesSync(1000, "x", 1)); t(() => fs.utimesSync("x", {}, 1));
t(() => fs.createReadStream("x", { start: "x" })); t(() => fs.createReadStream("x", { start: 5, end: 1 }));
t(() => fs.createReadStream("x", { highWaterMark: "x" })); t(() => fs.createWriteStream("x", { fs: { open: 1 } }));
t(() => fs.cpSync("a", "b", 1)); t(() => fs.cpSync("a", "b", { mode: -1 })); t(() => fs.cpSync("a", "b", { filter: 1 }));
t(() => fs.rmSync("x", { maxRetries: -1 })); t(() => fs.opendirSync("x", { bufferSize: 0 })); t(() => fs.watchFile("x"));
t(() => fs.truncate("x", "1", cb)); t(() => fs.ftruncateSync(1000, 1.5)); t(() => fs.rmdirSync("x", { recursive: true }));
t(() => fs.existsSync(1)); out.push(typeof fs.realpathSync.native, fs.readFileSync.name, fs.readFileSync.length);
JSON.stringify(out)
