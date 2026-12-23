// What getPeerCertificate() and the like tell of a certificate, and that a
// name with something else written into it is not taken for that. The
// certificates were made with OpenSSL for this test. want.txt is the output
// under Node.
import tls from "node:tls";
import fs from "node:fs";
import { inspect } from "node:util";
const f = (n) => fs.readFileSync("testdata/tlscerts/" + n);
const cert = (n) => f(n + "-cert.pem");
const out = [];

function connect(label, server, client, look) {
  return new Promise((resolve) => {
    const s = tls.createServer(server, (c) => {
      look?.(c, "server");
      c.on("error", () => {});
      c.end("x");
    });
    s.on("tlsClientError", () => {});
    s.listen(0, "127.0.0.1", () => {
      const c = tls.connect({ port: s.address().port, host: "127.0.0.1", rejectUnauthorized: false, ...client }, () => {
        if (look) look(c, "client");
        else out.push(`${label}: accepted`);
      });
      c.on("error", (e) => out.push(`${label}: ${e.code} ${e.reason ?? ""}`));
      c.resume();
      c.on("close", () => s.close(resolve));
    });
  });
}
const names = (c) => {
  const list = [];
  for (let x = c.getPeerCertificate(true); x; x = x.issuerCertificate) {
    list.push(x.subject?.CN);
    if (x.issuerCertificate === x) { list.push("itself"); break; }
  }
  return list.join(" < ");
};
const issuers = (x) => {
  const list = [];
  for (; x; x = x.issuerCertificate) list.push(x.subject.split("\n").at(-1));
  return list.join(" < ");
};
const of = (n) => ({ key: f(n + "-key.pem"), cert: cert(n) });
const join = (...n) => n.map((x) => cert(x)).join("");

await connect("details", { ...of("plain"), ca: cert("root") }, { ca: cert("root") }, (c, side) => {
  if (side === "client") {
    const p = c.getPeerCertificate();
    p.raw = p.raw.equals(c.getPeerX509Certificate().raw);
    p.pubkey = p.pubkey.toString("hex").slice(0, 20) + p.pubkey.length;
    out.push(inspect(p, { depth: 3, breakLength: 100 }));
  }
});
for (const n of ["root", "trick", "quote"]) {
  await connect(n, { ...of(n), ca: cert("root") }, {}, (c, side) => {
    const { subject, subjectaltname, infoAccess, ca } = c.getPeerCertificate();
    if (side === "client") out.push(`${n}: ${inspect({ subject, subjectaltname, infoAccess, ca }, { breakLength: 100 })}`);
  });
}

// Who issued it, as far as the peer or the store knows.
const own = (label) => (c, side) => {
  out.push(`${label}, ${side}: ${names(c)} | X509 ${issuers(c.getPeerX509Certificate())} | own ${c.getCertificate()?.subject?.CN} ${issuers(c.getX509Certificate())}`);
};
const key = f("plain-key.pem"), ca2 = f("../tlspfx/ca.pem");
for (const [label, chain, ca] of [
  ["leaf only, unknown", join("plain"), ca2],
  ["leaf only, root known", join("plain"), cert("root")],
  ["leaf only, all known", join("plain"), [cert("root"), cert("inter")]],
  ["with intermediate, unknown", join("plain", "inter"), ca2],
  ["with intermediate, root known", join("plain", "inter"), cert("root")],
  ["with all", join("plain", "inter", "root"), ca2],
  ["in the wrong order", join("plain", "root", "inter"), ca2],
  ["with another", join("plain", "trick", "inter"), ca2],
]) {
  await connect(label, { key, cert: chain, ca: ca2, requestCert: true, rejectUnauthorized: false }, { ca, key, cert: chain }, own(label));
}
for (const type of ["RSA", "ECDSA"]) {
  const rsa = { key: f("../tlscerts/rsa-key.pem"), cert: cert("rsa") }, ec = of("plain");
  await connect(type, { key: [rsa.key, ec.key], cert: [rsa.cert, ec.cert] },
    { maxVersion: "TLSv1.2", ciphers: `ECDHE-${type}-AES128-GCM-SHA256` }, (c, side) => {
      if (side === "server") out.push(`${type}, in use: ${c.getCertificate().subject.CN} ${issuers(c.getX509Certificate())}`);
      else out.push(`${type}, shown: ${c.getPeerCertificate().subject.CN}, own ${inspect(c.getCertificate())} ${c.getX509Certificate()}`);
    });
}

// Names.
const trust = { ca: [cert("root"), cert("inter")], rejectUnauthorized: true };
for (const [n, servername] of [["trick", "evil.test"], ["trick", "uri.test"], ["trick", "a.test"], ["trick", "b.test"],
  ["plain", "localhost"], ["plain", "plain"], ["plain", "example.test"]]) {
  await connect(`${n} as ${servername}`, of(n), { ...trust, servername });
}
await connect("plain as 127.0.0.1", of("plain"), trust);
await connect("trick as 127.0.0.1", of("trick"), trust);
for (const [host, subjectaltname] of [["1.2.3.4", "IP Address:1.2.3.0/24"], ["1.2.3.4", "IP Address:1.2.3.4"], ["::1", "IP Address:0:0:0:0:0:0:0:1"],
  ["a.test", 'DNS:"a.test, DNS:b.test"'], ["b.test", 'DNS:"a.test, DNS:b.test"'], ["b.test", 'DNS:"a.test\\u0000", DNS:b.test'], ["a.test", 'DNS:"a.test'],
  ["1.2.3.4", 'URI:"http://x/, IP Address:1.2.3.4"']]) {
  let r;
  try { r = tls.checkServerIdentity(host, { subject: { CN: host }, subjectaltname }); } catch (e) { r = e; }
  out.push(`${host} in ${subjectaltname}: ${r ? `${r.code} ${r.message}` : "ok"}`);
}

out.join("\n");
