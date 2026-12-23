// Which sessions are resumed, and that a resumed session gets nobody in who
// would be refused without one. want.txt is the output under Node.
import tls from "node:tls";
import fs from "node:fs";
import crypto from "node:crypto";
const f = (n) => fs.readFileSync(process.env.TLS_TEST_DIR + "/" + n);
const pair = (n) => ({ key: f(n + "-key.pem"), cert: f(n + "-cert.pem") });
const ca = f("ca-cert.pem");
const out = [];
const good = pair("good"), client = pair("client"), other = pair("other"), self = pair("self");
const ticketKeys = Buffer.alloc(48, 7);
const wait = (ms) => new Promise((r) => setTimeout(r, ms));

const listen = (options) => new Promise((resolve) => {
  const s = tls.createServer({ ticketKeys, ...options }, (c) => {
    s.seen.push(`${c.isSessionReused()} ${c.authorized} ${c.authorizationError} ${c.getPeerCertificate().subject?.CN}`);
    c.on("error", () => {});
    c.on("end", () => c.end());
    c.write("x");
    c.resume();
  });
  s.seen = [];
  s.on("tlsClientError", (e) => s.seen.push(e.code));
  s.listen(0, "127.0.0.1", () => resolve(s));
});

// connect returns the session the client gets, if any.
function connect(s, options) {
  return new Promise((resolve) => {
    const r = { events: 0 };
    s.seen.length = 0;
    const c = tls.connect({ port: s.address().port, host: "127.0.0.1", servername: "localhost", ca, ...options }, () => {
      r.reused = c.isSessionReused();
      r.authorized = c.authorized;
      // Node has no certificate to show for a resumed session; noderati has.
      if (!r.reused) r.cn = c.getPeerCertificate().subject.CN;
      r.first = c.getSession();
    });
    c.on("session", (x) => { r.events++; r.session = x; r.ticket = c.getTLSTicket(); });
    // A TLS 1.3 session has come by the time there is data.
    c.on("data", () => {
      r.last = c.getSession();
      c.end();
    });
    c.on("error", (e) => { r.error = e.code; });
    c.on("close", async () => {
      for (let i = 0; i < 1000 && !s.seen.length; i++) await wait(5);
      r.line = `client ${r.error ?? `${r.reused} ${r.authorized} ${r.cn}`} | server ${s.seen.join()}`;
      resolve(r);
    });
  });
}
const log = (label, r) => out.push(`${label}: ${r.line}`);

for (const maxVersion of ["TLSv1.2", "TLSv1.3"]) {
  const opts = { maxVersion };
  const plain = await listen({ ...good });
  const v = (label) => `${maxVersion} ${label}`;

  const one = await connect(plain, opts);
  log(v("first"), one);
  out.push(v(`session is a Buffer ${Buffer.isBuffer(one.session)}, ticket ${Buffer.isBuffer(one.ticket)}, ` +
    `in the session ${one.session.includes(one.ticket)}, at once ${one.session.equals(one.first)}`));
  const two = await connect(plain, { ...opts, session: one.session });
  log(v("resumed"), two);
  out.push(v(`new sessions ${two.events}, getSession the same ${two.last.equals(one.session)}`));
  log(v("resumed again"), await connect(plain, { ...opts, session: one.session }));
  try { tls.connect({ session: one.session.toString("latin1") }); } catch (e) { out.push(v(`session as a string: ${e.message}`)); }
  log(v("no name"), await connect(plain, { ...opts, servername: "", checkServerIdentity() {}, session: one.session }));
  log(v("garbage"), await connect(plain, { ...opts, session: Buffer.from("garbage") }));
  log(v("cut short"), await connect(plain, { ...opts, session: one.session.subarray(0, 40) }));
  if (maxVersion === "TLSv1.3") log(v("session from before the ticket"), await connect(plain, { ...opts, session: one.first }));
  log(v("in the other version"), await connect(plain, { maxVersion: maxVersion === "TLSv1.3" ? "TLSv1.2" : "TLSv1.3", session: one.session }));

  // The server's side of it.
  const sameKeys = await listen({ ...good });
  log(v("other server, same keys"), await connect(sameKeys, { ...opts, session: one.session }));
  const context = await listen({ ...good, sessionIdContext: "another" });
  log(v("other sessionIdContext"), await connect(context, { ...opts, session: one.session }));
  const keys = await listen({ ...good, ticketKeys: undefined });
  log(v("other keys"), await connect(keys, { ...opts, session: one.session }));
  keys.setTicketKeys(ticketKeys);
  log(v("setTicketKeys"), await connect(keys, { ...opts, session: one.session }));
  out.push(v(`getTicketKeys ${keys.getTicketKeys().equals(ticketKeys)}`));
  const none = await listen({ ...good, secureOptions: crypto.constants.SSL_OP_NO_TICKET });
  if (maxVersion === "TLSv1.2") log(v("SSL_OP_NO_TICKET"), await connect(none, { ...opts, session: one.session }));

  // The client still refuses a server it does not trust.
  const lax = await connect(plain, { ...opts, ca: f("ca2-cert.pem"), rejectUnauthorized: false });
  log(v("untrusted, let be"), lax);
  log(v("then not let be"), await connect(plain, { ...opts, ca: f("ca2-cert.pem"), session: lax.session }));
  const expired = await listen({ ...pair("expired") });
  const old = await connect(expired, { ...opts, rejectUnauthorized: false });
  log(v("expired, let be"), old);
  // crypto/tls does not offer the session of an expired certificate.
  out.push(v(`then not let be: ${(await connect(expired, { ...opts, session: old.session })).error}`));

  // The server still refuses a client it does not trust.
  const asks = await listen({ ...good, ca, requestCert: true, rejectUnauthorized: false, sessionIdContext: "x" });
  const strict = await listen({ ...good, ca, requestCert: true, sessionIdContext: "x" });
  for (const [name, cert] of [["good client", client], ["client of another CA", other], ["self-signed client", self], ["no certificate", {}]]) {
    // Node takes a TLS 1.3 session without a certificate for an authorized
    // one: TestTLSSessionWithoutCertificate.
    if (name === "no certificate" && maxVersion === "TLSv1.3") continue;
    const a = await connect(asks, { ...opts, ...cert });
    log(v(name), a);
    log(v(`${name}, resumed`), await connect(asks, { ...opts, ...cert, session: a.session }));
    const b = await connect(strict, { ...opts, ...cert, session: a.session });
    out.push(v(`${name}, strict server: ${b.line.replace(/^.*\| server /, "").replace(/^E.*/, "refused")}`));
  }
  const withCert = await connect(strict, { ...opts, ...client });
  const asker = await listen({ ...good, ca: f("ca2-cert.pem"), requestCert: true, sessionIdContext: "x", rejectUnauthorized: true });
  const c = await connect(asker, { ...opts, ...client, session: undefined });
  out.push(v(`strict server of another CA, no session: ${c.line.replace(/^.*\| /, "")}`));
  out.push(v(`session of an accepted client: ${withCert.line}`));

  // Sessions end.
  const brief = await listen({ ...good, sessionTimeout: 1 });
  const b = await connect(brief, opts);
  await wait(2100);
  log(v("timed out"), await connect(brief, { ...opts, session: b.session }));
  for (const s of [plain, sameKeys, context, keys, none, expired, asks, strict, asker, brief]) s.close();
}

out.join("\n");
