// Contexts chosen by server name: which certificate is shown, and against
// whose authorities the client's is verified. want.txt is the output under
// Node.
import tls from "node:tls";
import fs from "node:fs";
const f = (n) => fs.readFileSync(process.env.TLS_TEST_DIR + "/" + n);
const pair = (n) => ({ key: f(n + "-key.pem"), cert: f(n + "-cert.pem") });
const ca = f("ca-cert.pem"), ca2 = f("ca2-cert.pem");
const out = [];
const certs = { client: pair("client"), other: pair("other"), none: {} };

async function connect(label, server, client, setup) {
  let theirs = "", ours = "";
  const s = tls.createServer({ ...pair("good"), requestCert: true, ...server }, (c) => {
    theirs = `${c.servername} ${c.authorized} ${c.authorizationError}`;
    c.on("error", () => {});
    c.end("x");
  });
  setup?.(s);
  s.on("tlsClientError", (e, c) => { theirs = `${c.servername} ${e.name} ${e.code} ${e.code ? "" : e.message}`; });
  await new Promise((r) => s.listen(0, "127.0.0.1", r));
  await new Promise((resolve) => {
    const c = tls.connect({ port: s.address().port, host: "127.0.0.1", ca: [ca, ca2], rejectUnauthorized: false, ...client }, () => {
      ours = c.getPeerCertificate().subject.CN;
    });
    c.on("error", (e) => { ours ||= e.code; });
    c.resume();
    c.on("close", async () => {
      for (let i = 0; i < 400 && !theirs; i++) await new Promise((r) => setTimeout(r, 5));
      out.push(`${label}: ${ours} | ${theirs}`);
      s.close(resolve);
    });
  });
}

for (const maxVersion of ["TLSv1.2", "TLSv1.3"]) {
  for (const [name, cert] of Object.entries(certs)) {
    for (const rejectUnauthorized of [false, true]) {
      const how = `${maxVersion} ${name}${rejectUnauthorized ? ", strict" : ""}`;
      // Both keys are RSA: Node adds the context's to the server's own, and with
      // an EC key there it may go on to show the server's certificate.
      // The server's own authority would take "client", the context's "other".
      const add = (s) => s.addContext("*.two.test", { ...pair("server"), ca: ca2 });
      await connect(`${how}, no context`, { ca, rejectUnauthorized }, { maxVersion, ...cert, servername: "a.one.test" }, add);
      await connect(`${how}, context`, { ca, rejectUnauthorized }, { maxVersion, ...cert, servername: "a.two.test" }, add);
      await connect(`${how}, context without a CA`, { ca, rejectUnauthorized }, { maxVersion, ...cert, servername: "x" },
        (s) => s.addContext("x", pair("server")));
    }
  }
}
const { client } = certs;
const callback = (SNICallback) => ({ ca, rejectUnauthorized: false, SNICallback });
await connect("last of two", { ca, rejectUnauthorized: false }, { ...client, servername: "a.test" }, (s) => {
  s.addContext("a.test", pair("ec"));
  s.addContext("*.test", { ...pair("server"), ca });
});
await connect("wildcard is one label", { ca, rejectUnauthorized: false }, { ...client, servername: "a.b.test" }, (s) => s.addContext("*.test", pair("ec")));
await connect("callback, later", callback((n, cb) => setTimeout(cb, 20, null, tls.createSecureContext({ ...pair("ec"), ca }))), { ...client, servername: "x" });
await connect("callback, native context", callback((n, cb) => cb(null, tls.createSecureContext({ ...pair("ec"), ca }).context)), { ...client, servername: "x" });
await connect("callback, nothing", callback((n, cb) => cb(null, null)), { ...client, servername: "x" });
await connect("callback, {}", callback((n, cb) => cb(null, {})), { ...client, servername: "x" });
await connect("callback, error", callback((n, cb) => cb(new Error("no"))), { ...client, servername: "x" });
await connect("callback, throws", callback(() => { throw new Error("thrown"); }), { ...client, servername: "x" });
await connect("callback, no name", callback(() => { throw new Error("not called"); }), { ...client });

out.join("\n");
