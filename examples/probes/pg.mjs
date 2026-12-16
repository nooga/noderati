// Real pg (node-postgres) against a minimal in-process server speaking the
// PostgreSQL v3 wire protocol (node:net): startup, simple queries, the
// extended protocol for parameterized queries, type parsing (int4, text,
// bool, json, numeric) and an ErrorResponse, without a live database
// (compatboard probe).
import net from "node:net";
import pg from "pg";

function msg(type, ...parts) {
  const body = Buffer.concat(parts.map((p) => (Buffer.isBuffer(p) ? p : Buffer.from(p))));
  const head = Buffer.alloc(5);
  head.write(type, 0, "latin1");
  head.writeInt32BE(body.length + 4, 1);
  return Buffer.concat([head, body]);
}
const i16 = (n) => { const b = Buffer.alloc(2); b.writeInt16BE(n); return b; };
const i32 = (n) => { const b = Buffer.alloc(4); b.writeInt32BE(n); return b; };
const cstr = (s) => Buffer.from(s + "\0");
const OID = { int4: 23, text: 25, bool: 16, json: 114, numeric: 1700 };

function rowDescription(cols) {
  return msg("T", i16(cols.length), ...cols.flatMap(([name, type]) => [cstr(name), i32(0), i16(0), i32(OID[type]), i16(-1), i32(-1), i16(0)]));
}
function dataRow(vals) {
  return msg("D", i16(vals.length), ...vals.flatMap((v) => (v === null ? [i32(-1)] : [i32(Buffer.byteLength(v)), Buffer.from(v)])));
}
const ready = () => msg("Z", "I");
function result(sql, params) {
  if (/from users/i.test(sql)) {
    const rows = [["1", "ada", "t", '{"langs":["en","fr"]}', "12.50"], ["2", "linus", "f", "null", null]];
    const sel = params.length ? rows.filter((r) => r[0] === params[0]) : rows;
    return { cols: [["id", "int4"], ["name", "text"], ["active", "bool"], ["meta", "json"], ["balance", "numeric"]], rows: sel, tag: `SELECT ${sel.length}` };
  }
  if (/^select \$1::text/i.test(sql)) return { cols: [["echo", "text"]], rows: [[params[0]]], tag: "SELECT 1" };
  if (/^insert/i.test(sql)) return { cols: null, rows: [], tag: "INSERT 0 1" };
  return { error: `relation "${(sql.match(/from (\w+)/i) || [, "?"])[1]}" does not exist` };
}
function errorResponse(text) {
  return msg("E", "SERROR\0", "C42P01\0", `M${text}\0`, "\0");
}

const server = net.createServer((sock) => {
  let buf = Buffer.alloc(0);
  let started = false;
  let pending = { sql: "", params: [] };
  sock.on("data", (chunk) => {
    buf = Buffer.concat([buf, chunk]);
    for (;;) {
      if (!started) {
        if (buf.length < 4 || buf.length < buf.readInt32BE(0)) return;
        buf = buf.subarray(buf.readInt32BE(0));
        started = true;
        sock.write(Buffer.concat([msg("R", i32(0)), msg("S", cstr("client_encoding"), cstr("UTF8")), msg("S", cstr("server_version"), cstr("16.0")), msg("K", i32(1234), i32(5678)), ready()]));
        continue;
      }
      if (buf.length < 5) return;
      const len = buf.readInt32BE(1);
      if (buf.length < len + 1) return;
      const type = String.fromCharCode(buf[0]);
      const body = buf.subarray(5, len + 1);
      buf = buf.subarray(len + 1);
      if (type === "X") return sock.end();
      if (type === "Q") {
        const sql = body.toString("utf8", 0, body.length - 1);
        const r = result(sql, []);
        if (r.error) sock.write(Buffer.concat([errorResponse(r.error), ready()]));
        else sock.write(Buffer.concat([...(r.cols ? [rowDescription(r.cols)] : []), ...r.rows.map(dataRow), msg("C", cstr(r.tag)), ready()]));
      } else if (type === "P") {
        const nameEnd = body.indexOf(0);
        const sqlEnd = body.indexOf(0, nameEnd + 1);
        pending = { sql: body.toString("utf8", nameEnd + 1, sqlEnd), params: [] };
        sock.write(msg("1"));
      } else if (type === "B") {
        let p = body.indexOf(0) + 1;
        p = body.indexOf(0, p) + 1;
        const nfmt = body.readInt16BE(p); p += 2 + 2 * nfmt;
        const n = body.readInt16BE(p); p += 2;
        for (let i = 0; i < n; i++) {
          const l = body.readInt32BE(p); p += 4;
          pending.params.push(l < 0 ? null : body.toString("utf8", p, p + l)); p += Math.max(l, 0);
        }
        sock.write(msg("2"));
      } else if (type === "D") {
        const r = result(pending.sql, pending.params);
        sock.write(r.error ? Buffer.alloc(0) : r.cols ? rowDescription(r.cols) : msg("n"));
      } else if (type === "E") {
        const r = result(pending.sql, pending.params);
        sock.write(r.error ? errorResponse(r.error) : Buffer.concat([...r.rows.map(dataRow), msg("C", cstr(r.tag))]));
      } else if (type === "S") {
        sock.write(ready());
      }
    }
  });
});
await new Promise((r) => server.listen(0, "127.0.0.1", r));

const client = new pg.Client({ host: "127.0.0.1", port: server.address().port, user: "probe", database: "probe" });
await client.connect();
const all = await client.query("SELECT * FROM users");
console.log("simple:", all.command, all.rowCount, JSON.stringify(all.fields.map((f) => [f.name, f.dataTypeID])));
console.log("rows:", JSON.stringify(all.rows));
const one = await client.query("SELECT * FROM users WHERE id = $1", [2]);
console.log("param:", one.rowCount, JSON.stringify(one.rows));
const echo = await client.query("select $1::text as echo", ["it's ünïcode"]);
console.log("echo:", JSON.stringify(echo.rows[0]));
const arr = await client.query({ text: "SELECT * FROM users", rowMode: "array" });
console.log("rowMode array:", JSON.stringify(arr.rows[0]));
const ins = await client.query("INSERT INTO users VALUES (3)");
console.log("insert:", ins.command, ins.rowCount);
try {
  await client.query("SELECT * FROM nowhere");
} catch (e) {
  console.log("error:", e.severity, e.code, e.message);
}
await client.end();
server.close(() => console.log("closed"));
