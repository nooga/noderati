// How TLS connections end: which events each side gets, and that the server's
// close() calls back afterwards. want.txt is the output under Node.
import tls from "node:tls";
import net from "node:net";
import https from "node:https";
import fs from "node:fs";
import { Duplex } from "node:stream";
const dir = process.env.TLS_TEST_DIR + "/";
const key = fs.readFileSync(dir + "key.pem"), cert = fs.readFileSync(dir + "cert.pem");
const out = [];
const co = { rejectUnauthorized: false };
function rec(log, name, s) {
for (const e of ['end', 'finish', 'close', 'error']) s.on(e, (a) => log.push(name + ' ' + e + (e === 'close' ? ' ' + !!a : e === 'error' ? ' ' + a.code : '')));
}
function scenario(name, serverOpts, onServer, onClient, clientOpts = {}) {
return new Promise((resolve) => {
  const log = [];
  const s = tls.createServer({ key, cert, ...serverOpts }, (c) => { rec(log, 'S', c); onServer(c, log); });
  s.on('tlsClientError', (e) => log.push('S tlsClientError ' + e.code));
  s.listen(0, '127.0.0.1', () => {
    const c = tls.connect({ port: s.address().port, host: '127.0.0.1', ...co, ...clientOpts });
    rec(log, 'C', c);
    c.on('secureConnect', () => onClient(c, log));
    const t = setTimeout(() => { log.push('STUCK conns=' + s._connections); finish(); }, 5000);
    c.on('close', () => s.close(() => { log.push('server closed'); clearTimeout(t); setTimeout(finish, 20); }));
    let fin = false;
    function finish() {
      if (fin) return; fin = true;
      out.push('== ' + name);
      out.push(' S: ' + log.filter((l) => l[0] === 'S' && l[1] === ' ').join(', '));
      out.push(' C: ' + log.filter((l) => l[0] === 'C').join(', '));
      out.push(' ' + log.filter((l) => !/^[SC] /.test(l)).join(', '));
      resolve();
    }
  });
});
}
const nop = () => {};
await scenario('client end, server idle', {}, nop, (c) => c.end());
await scenario('client end, server flowing', {}, (c) => c.resume(), (c) => c.end());
await scenario('server end, client idle', {}, (c) => c.end(), nop);
await scenario('server end, client flowing', {}, (c) => c.end(), (c) => c.resume());
await scenario('client destroy', { maxVersion: 'TLSv1.2' }, nop, (c) => setTimeout(() => c.destroy(), 30));
await scenario('server destroy', {}, (c) => c.destroy(), (c) => c.resume());
await scenario('client end with data, server echo', {}, (c) => c.pipe(c), (c, log) => { c.on('data', (d) => log.push('C data ' + d)); c.end('hi'); });
await scenario('server allowHalfOpen, answers after end', { allowHalfOpen: true }, (c) => { c.resume(); c.on('end', () => setTimeout(() => c.end('late'), 30)); },
  (c, log) => { c.on('data', (d) => log.push('C data ' + d)); c.end(); }, { allowHalfOpen: true });
await scenario('client allowHalfOpen', {}, (c) => c.end('bye'), (c, log) => { c.on('data', (d) => log.push('C data ' + d)); c.on('end', () => setTimeout(() => c.end(), 30)); }, { allowHalfOpen: true });
await scenario('server paused with unread data', {}, (c) => { c.pause(); setTimeout(() => c.resume(), 60); }, (c) => c.end('x'.repeat(10)));
await scenario('destroySoon', {}, (c, log) => { c.on('data', (d) => log.push('S data ' + d.length)); }, (c) => { c.write('abc'); c.destroySoon(); });
// the peer goes away without close_notify
for (const how of ['end', 'destroy', 'resetAndDestroy']) {
  await new Promise((resolve) => {
    const log = [];
    const s = tls.createServer({ key, cert }, (c) => { rec(log, 'S', c); c.resume(); });
    s.listen(0, '127.0.0.1', () => {
      const raw = net.connect(s.address().port, '127.0.0.1');
      const c = tls.connect({ socket: raw, ...co }, () => setTimeout(() => raw[how](), 30));
      rec(log, 'C', c); rec(log, 'R', raw);
      const t = setTimeout(() => { out.push('STUCK ' + s._connections + ' ' + log); s.close(); c.destroy(); }, 5000);
      s.on('close', () => setTimeout(() => { clearTimeout(t); out.push('== raw ' + how + ' without close_notify'); for (const w of 'SCR') out.push(' ' + w + ': ' + log.filter((l) => l[0] === w).join(', ')); resolve(); }, 20));
      c.on('close', () => s.close());
    });
  });
}
// over a Duplex
await new Promise((resolve) => {
  const log = [];
  let A, B;
  const mk = (peer) => new Duplex({ read() {}, write(d, e, cb) { setImmediate(() => { peer().push(d); cb(); }); }, final(cb) { peer().push(null); cb(); } });
  A = mk(() => B); B = mk(() => A);
  const srv = new tls.TLSSocket(A, { isServer: true, key, cert });
  const cli = tls.connect({ socket: B, ...co }, () => { cli.end('over duplex'); });
  rec(log, 'S', srv); rec(log, 'C', cli); rec(log, 'A', A); rec(log, 'B', B);
  srv.on('data', (d) => log.push('S data ' + d));
  setTimeout(() => { out.push('== duplex'); for (const w of 'SCAB') out.push(' ' + w + ': ' + log.filter((l) => l[0] === w).join(', ')); resolve(); }, 300);
});
// https: a kept socket stays open until the agent lets go of it
for (const keepAlive of [false, true]) {
  const agent = new https.Agent({ keepAlive, ca: cert });
  let opened = 0, closed = 0;
  const s = https.createServer({ key, cert }, (req, res) => res.end("hello " + req.url));
  s.on("secureConnection", (c) => { opened++; c.on("close", () => closed++); });
  await new Promise((r) => s.listen(0, "127.0.0.1", r));
  const got = [];
  for (let i = 0; i < 3; i++) {
    got.push(await new Promise((resolve, reject) => {
      https.get({ port: s.address().port, host: "127.0.0.1", path: "/" + i, agent }, (res) => {
        let b = "";
        res.on("data", (d) => b += d).on("end", () => setTimeout(resolve, 20, b));
      }).on("error", reject);
    }));
  }
  const before = opened + " opened, " + closed + " closed";
  agent.destroy();
  await new Promise((r) => s.close(r));
  await new Promise((r) => setTimeout(r, 20));
  out.push("== https keepAlive " + keepAlive, " " + got.join(", "), " " + before, " then " + closed + " closed");
}
// a bad certificate is still refused, whatever the version
for (const maxVersion of ["TLSv1.2", "TLSv1.3"]) {
  for (const [what, o] of [["unknown issuer", {}], ["wrong name", { ca: cert, servername: "example.org" }], ["checkServerIdentity", { ca: cert, checkServerIdentity: () => new Error("no") }]]) {
    const log = [];
    const s = tls.createServer({ key, cert, maxVersion }, (c) => { log.push("S secure"); c.resume(); c.on("error", () => {}); });
    s.on("tlsClientError", (e) => log.push("S tlsClientError " + e.code));
    await new Promise((r) => s.listen(0, "127.0.0.1", r));
    const c = tls.connect({ port: s.address().port, host: "127.0.0.1", ...o }, () => log.push("C secureConnect"));
    c.on("error", (e) => log.push("C error " + (e.code || e.message) + " " + c.authorized));
    await new Promise((r) => c.on("close", r));
    await new Promise((r) => s.close(r));
    await new Promise((r) => setTimeout(r, 20));
    out.push("== " + maxVersion + " " + what, " " + log.sort().join(", "));
  }
}

out.join("\n");
