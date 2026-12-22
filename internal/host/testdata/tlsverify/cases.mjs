// Which certificates are refused, and with what error. want.txt is the
// output under Node.
import tls from "node:tls";
import https from "node:https";
import fs from "node:fs";
const f = (n) => fs.readFileSync(process.env.TLS_TEST_DIR + "/" + n);
const pair = (n, ...more) => ({ key: f(n + "-key.pem"), cert: Buffer.concat([f(n + "-cert.pem"), ...more.map((m) => f(m + "-cert.pem"))]) });
const ca = f("ca-cert.pem"), ca2 = f("ca2-cert.pem"), inter = f("inter-cert.pem");
const out = [];

// One connection: what the client says of the server, and the other way round.
function run(label, server, client) {
  return new Promise((resolve) => {
    const log = { client: "", server: "" };
    const s = tls.createServer(server, (c) => {
      log.server = `authorized=${c.authorized} ${c.authorizationError}`;
      c.on("error", () => {});
      c.end("x");
    });
    s.on("tlsClientError", (e) => { log.server = "refused " + (server.requestCert ? e.code : ""); });
    s.listen(0, "127.0.0.1", () => {
      const c = tls.connect({ port: s.address().port, host: "127.0.0.1", servername: "localhost", ...client }, () => {
        log.client = `authorized=${c.authorized} ${c.authorizationError}`;
      });
      c.on("error", (e) => { log.client ||= `error ${e.code}` + (e.code.startsWith("ERR_SSL") ? "" : ": " + e.message); });
      c.resume();
      c.on("close", () => s.close(() => {
        out.push(`${label}: ${log.client}` + (server.requestCert ? ` | ${log.server}` : ""));
        resolve();
      }));
    });
  });
}

const good = pair("good");
// Each server certificate, first enforced and then only looked at.
for (const [label, server, client] of [
  ["issued by the CA", good, { ca }],
  ["no CA given", good, {}],
  ["another CA", good, { ca: ca2 }],
  ["one of two CAs", good, { ca: [ca2, ca] }],
  ["wrong name", good, { ca, servername: "elsewhere.test" }],
  ["expired", pair("expired"), { ca }],
  ["expired, another CA", pair("expired"), { ca: ca2 }],
  ["self-signed", pair("self"), {}],
  ["self-signed, trusted", pair("self"), { ca: f("self-cert.pem") }],
  ["self-signed authority", pair("ca"), {}],
  ["self-signed authority, trusted", pair("ca"), { ca, checkServerIdentity() {} }],
  ["a client's certificate", pair("client"), { ca, checkServerIdentity() {} }],
  ["intermediate sent", pair("leaf", "inter"), { ca }],
  ["intermediate missing", pair("leaf"), { ca }],
  ["whole chain sent, CA unknown", pair("leaf", "inter", "ca"), { ca: ca2 }],
  ["intermediate sent, CA unknown", pair("leaf", "inter"), { ca: ca2 }],
  ["intermediate as CA", pair("leaf"), { ca: inter }],
  ["intermediate as CA, partial chains", pair("leaf"), { ca: inter, allowPartialTrustChain: true }],
  ["leaf as CA", good, { ca: good.cert }],
  ["leaf as CA, partial chains", good, { ca: good.cert, allowPartialTrustChain: true }],
  ["another CA, partial chains", good, { ca: ca2, allowPartialTrustChain: true }],
  ["not revoked", good, { ca, crl: f("ca-crl.pem") }],
  ["revoked", pair("server"), { ca, crl: f("ca-crl.pem") }],
  ["revoked, no CRL", pair("server"), { ca }],
  ["CRL of another CA", good, { ca, crl: f("ca2-crl.pem") }],
  ["CRL too old", good, { ca, crl: f("ca-old-crl.pem") }],
  ["both CRLs", good, { ca, crl: [f("ca-old-crl.pem"), f("ca-crl.pem")] }],
  ["short key", { ...pair("weak"), ciphers: "DEFAULT:@SECLEVEL=0" }, { ca }],
  ["short key, level 0", { ...pair("weak"), ciphers: "DEFAULT:@SECLEVEL=0" }, { ca, ciphers: "DEFAULT:@SECLEVEL=0" }],
  ["EC", pair("ec"), { ca }],
  ["Ed25519", pair("ed"), { ca }],
]) {
  for (const v of ["TLSv1.2", "TLSv1.3"]) {
    await run(`${label}, ${v}`, server, { ...client, maxVersion: v });
    await run(`${label}, ${v}, not enforced`, server, { ...client, maxVersion: v, rejectUnauthorized: false });
  }
}

// Clients' certificates.
for (const [label, client] of [
  ["client", pair("client")],
  ["no certificate", {}],
  ["client of another CA", pair("other")],
  ["a server's certificate", good],
  ["expired client", pair("expired")],
]) {
  for (const v of ["TLSv1.2", "TLSv1.3"]) {
    for (const rejectUnauthorized of [true, false]) {
      await run(`${label}, ${v}, enforced=${rejectUnauthorized}`, { ...good, ca, requestCert: true, rejectUnauthorized, maxVersion: v }, { ...client, ca });
    }
  }
}

// The default list. A context keeps the list it was made with.
const before = tls.createSecureContext();
tls.setDefaultCACertificates([ca]);
await run("default list has the CA", good, {});
await run("default list, expired", pair("expired"), {});
await run("default list, wrong name", good, { servername: "elsewhere.test" });
await run("context made before", good, { secureContext: before });
await run("ca option replaces the list", good, { ca: ca2 });
const added = tls.createSecureContext();
added.context.addCACert(ca2);
await run("addCACert adds: new CA", pair("other"), { secureContext: added });
await run("addCACert adds: old CA", good, { secureContext: added });
await run("addCACert leaves the default list", pair("other"), {});
const s = https.createServer(good, (q, r) => r.end("ok"));
await new Promise((r) => s.listen(0, "127.0.0.1", r));
const get = () => new Promise((resolve) => https.get({ port: s.address().port, host: "127.0.0.1", servername: "localhost", agent: false },
  (r) => { r.resume(); r.on("end", () => resolve(r.statusCode)); }).on("error", (e) => resolve(e.code)));
out.push("https, in the list: " + await get());
tls.setDefaultCACertificates([]);
out.push("https, empty list: " + await get());
await run("empty list", good, {});
s.close();

// What the lists are.
out.push("empty: " + JSON.stringify(tls.getCACertificates()));
tls.setDefaultCACertificates([ca, ca2, ca, Buffer.from(ca)]);
out.push("duplicates: " + (tls.getCACertificates().toSorted().join() === [ca + "", ca2 + ""].sort().join()));
tls.setDefaultCACertificates([ca + "\n" + ca2]);
out.push("two in one: " + tls.getCACertificates("default").length);
for (const bad of [["x"], [ca, "-----BEGIN CERTIFICATE-----\nAAAA\n-----END CERTIFICATE-----\n"], [""], [1], "x"]) {
  try {
    tls.setDefaultCACertificates(bad);
    out.push("accepted");
  } catch (e) {
    out.push(`${e.name} ${e.code} ${e.message}`);
  }
}
out.push("after errors: " + tls.getCACertificates().length);
out.push([tls.rootCertificates === tls.getCACertificates("bundled"), Object.isFrozen(tls.getCACertificates()),
  tls.getCACertificates() === tls.getCACertificates("default"), tls.getCACertificates("system") === tls.getCACertificates("system"),
  tls.getCACertificates("extra").length].join());

out.join("\n");
