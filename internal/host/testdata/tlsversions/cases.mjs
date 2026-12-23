// Which version and which cipher suite a connection gets, from the options on
// both sides. want.txt is the output under Node.
import tls from "node:tls";
import fs from "node:fs";
import crypto from "node:crypto";
const f = (n) => fs.readFileSync(process.env.TLS_TEST_DIR + "/" + n);
const pair = (n) => ({ key: f(n + "-key.pem"), cert: f(n + "-cert.pem") });
const ca = f("ca-cert.pem");
const out = [];

function run(label, server, client) {
  return new Promise((resolve) => {
    let c, s, result = "", theirs = "";
    const done = () => { out.push(`${label}: ${result} | ${theirs}`); resolve(); };
    try {
      s = tls.createServer(server, (x) => {
        theirs = `${x.getProtocol()} ${x.getCipher().name}`;
        x.on("error", () => {});
        x.end("x");
      });
    } catch (e) { result = `server throws ${e.code}`; return done(); }
    s.on("tlsClientError", (e) => { theirs = e.code; });
    s.listen(0, "127.0.0.1", () => {
      try {
        c = tls.connect({ port: s.address().port, host: "127.0.0.1", servername: "localhost", ca, ...client }, () => {
          const { name, standardName, version } = c.getCipher();
          result = `${c.getProtocol()} ${name} ${standardName} ${version}`;
        });
      } catch (e) { result = `client throws ${e.code}`; s.close(done); return; }
      c.on("error", (e) => { result ||= e.code; });
      c.resume();
      // The server may not have heard of the client yet.
      c.on("close", async () => {
        for (let i = 0; i < 1000 && theirs === ""; i++) await new Promise((r) => setTimeout(r, 5));
        s.close(done);
      });
    });
  });
}

const rsa = pair("good"), ec = pair("ec");
const { SSL_OP_NO_TLSv1_2, SSL_OP_NO_TLSv1_3 } = crypto.constants;
const V = ["TLSv1", "TLSv1.1", "TLSv1.2", "TLSv1.3"];
const old = "DEFAULT:@SECLEVEL=0";
// Only one suite, since crypto/tls has an order of its own for TLS 1.3 and
// for what a client offers.
const one = { ciphers: "ECDHE-RSA-AES128-GCM-SHA256", maxVersion: "TLSv1.2" };
for (const v of V) {
  await run(`${v}, level 0`, { ...rsa, minVersion: v, maxVersion: v, ciphers: "ECDHE-RSA-AES128-SHA:AES128-GCM-SHA256@SECLEVEL=0".replace("AES128-GCM", v > "TLSv1.1" ? "ECDHE-RSA-AES128-GCM" : "AES128-GCM") + (v === "TLSv1.3" ? ":TLS_AES_128_GCM_SHA256" : "") },
    { minVersion: "TLSv1", ciphers: v === "TLSv1.3" ? "TLS_AES_128_GCM_SHA256" : "ECDHE-RSA-AES128-SHA@SECLEVEL=0" });
}
for (const v of ["TLSv1", "TLSv1.1"]) {
  await run(`${v}, client of the default level`, { ...rsa, minVersion: v, ciphers: old }, { minVersion: v, maxVersion: v });
  await run(`${v}, server of the default level`, { ...rsa, minVersion: v, maxVersion: v }, { minVersion: v, ciphers: old });
}
await run("too new for the server", { ...rsa, ...one }, { minVersion: "TLSv1.3" });
await run("too old for the server", { ...rsa, minVersion: "TLSv1.3" }, one);
await run("min over max, client", rsa, { minVersion: "TLSv1.3", maxVersion: "TLSv1.2" });
await run("min over max, server", { ...rsa, minVersion: "TLSv1.3", maxVersion: "TLSv1.2" }, {});
await run("no 1.3 by option, client", rsa, { ...one, maxVersion: "TLSv1.3", secureOptions: SSL_OP_NO_TLSv1_3 });
await run("no 1.3 by option, server", { ...rsa, ...one, maxVersion: "TLSv1.3", secureOptions: SSL_OP_NO_TLSv1_3 }, {});
await run("no version by option", rsa, { secureOptions: SSL_OP_NO_TLSv1_3 | SSL_OP_NO_TLSv1_2 });
for (const m of ["TLSv1_2_method", "TLSv1_2_client_method"]) await run(m, rsa, { secureProtocol: m, ciphers: one.ciphers });
await run("TLSv1_2_server_method", { ...rsa, secureProtocol: "TLSv1_2_server_method" }, { ciphers: "ECDHE-RSA-AES256-GCM-SHA384" });

// The server's order, or the client's.
const list = "AES256-GCM-SHA384:ECDHE-RSA-AES256-SHA:ECDHE-RSA-AES128-GCM-SHA256:AES128-SHA";
for (const server of [list, list.split(":").reverse().join(":")]) {
  for (const honorCipherOrder of [true, undefined]) {
    await run(`order ${server.split(":")[0]} ${honorCipherOrder}`, { ...rsa, ciphers: server, honorCipherOrder, maxVersion: "TLSv1.2" }, {});
  }
}
await run("EC server passes over RSA suites", { ...ec, ciphers: "ECDHE-RSA-AES128-GCM-SHA256:AES128-SHA:ECDHE-ECDSA-AES256-GCM-SHA384", maxVersion: "TLSv1.2" }, {});
await run("both certificates, EC first", { key: [rsa.key, ec.key], cert: [rsa.cert, ec.cert], ciphers: "ECDHE-ECDSA-AES256-GCM-SHA384:ECDHE-RSA-AES128-GCM-SHA256", maxVersion: "TLSv1.2" }, {});
await run("both certificates, RSA first", { key: [rsa.key, ec.key], cert: [rsa.cert, ec.cert], ciphers: "ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES256-GCM-SHA384", maxVersion: "TLSv1.2" }, {});
await run("nothing in common", { ...rsa, ...one }, { ciphers: "ECDHE-RSA-AES256-GCM-SHA384", maxVersion: "TLSv1.2" });
await run("nothing for the certificate", { ...ec, ...one }, {});
for (const c of ["AES128-SHA", "AES128-SHA256", "AES256-GCM-SHA384", "ECDHE-RSA-CHACHA20-POLY1305", "ECDHE-RSA-AES256-SHA"]) {
  await run(c, { ...rsa, ciphers: "ALL", maxVersion: "TLSv1.2" }, { ciphers: c });
}

out.join("\n");
