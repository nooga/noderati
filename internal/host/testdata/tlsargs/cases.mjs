// What node:tls says to arguments of every kind. want.txt is the output under
// Node.
import tls from "node:tls";
import https from "node:https";
import fs from "node:fs";
import net from "node:net";
import { Duplex } from "node:stream";
const f = (n) => fs.readFileSync(process.env.TLS_TEST_DIR + "/" + n);
const out = [];
// Where noderati differs: it has no engines, it has not all groups, it does
// not choose signature algorithms, and it knows no version or cipher before
// the handshake.
const skip = new Set(["clientCertEngine=\"x\"", "clientCertEngine=\"\"", "engine", "engine key", "ecdhCurve X448", "ecdhCurve secp256k1", "ecdhCurve ffdhe2048", "ecdhCurve brainpoolP256r1", "ecdhCurve K-163", "ecdhCurve P-224",
  "sigalgs=\"x\"", "sigalgs nope", "sigalgs RSA+NOPE", "sigalgs ECDSA+SHA256:nope", "sigalgs :", "sessionIdContext 33", "sessionIdContext 64", "connect servername=sym", "connect session=\"x\"", "renegotiate {}", "renegotiate cb undefined"]);
function t(label, fn) {
  if (skip.has(label)) return;
  try {
    const r = fn();
    out.push(label + ": ok" + (r === undefined ? "" : " " + (typeof r === "string" ? r : JSON.stringify(r))));
  } catch (e) {
    out.push(label + ": " + e.name + " " + e.code + " " + e.message.split("\n")[0].slice(0, 400) + (e.reason ? " | " + e.library + " | " + e.reason : ""));
  }
}
const ctx = (o) => () => { tls.createSecureContext(o); };
const key = f("server-key.pem"), cert = f("server-cert.pem"), ca = f("ca-cert.pem");
const bad = [true, 1, {}, [], Symbol("x"), 1n, "x", null, undefined, false, 0, ""];
const badTrace = bad.filter((v) => v !== true);
const show = (v) => typeof v === "symbol" ? "sym" : typeof v === "bigint" ? "1n" : typeof v === "string" ? JSON.stringify(v) : v === undefined ? "undefined" : JSON.stringify(v);
for (const name of ["key", "cert", "ca", "crl", "dhparam", "ciphers", "ecdhCurve", "sigalgs", "sessionIdContext", "sessionTimeout", "ticketKeys", "passphrase", "minVersion", "maxVersion", "secureProtocol", "secureOptions", "clientCertEngine", "privateKeyIdentifier", "privateKeyEngine", "honorCipherOrder", "allowPartialTrustChain"]) {
  for (const v of bad) t(name + "=" + show(v), ctx({ [name]: v }));
}
for (const v of bad) t("key with passphrase=" + show(v), ctx({ key, passphrase: v }));
for (const v of bad) t("options=" + show(v), () => { tls.createSecureContext(v); });
for (const v of [["x"], [key, 1], [{ pem: key }], [{ pem: 1 }], [{ passphrase: "x" }], { pem: key }, key.toString(), [key, key], new DataView(key.buffer.slice(key.byteOffset, key.byteOffset + key.length)), cert]) t("key " + (Array.isArray(v) ? v.map((x) => x.constructor.name) : v.constructor.name), ctx({ key: v }));
for (const n of ["server-encrypted-key.pem", "ec-key.pem", "ed-key.pem", "server-public.pem"]) {
  t("key " + n, ctx({ key: f(n) }));
  t("key " + n + " wrong passphrase", ctx({ key: f(n), passphrase: "nope" }));
  t("key " + n + " password", ctx({ key: f(n), passphrase: "password" }));
}
for (const n of ["server-cert.pem", "ec-cert.pem", "good-cert.pem", "weak-cert.pem", "ca-key.pem", "ca2-crl.pem"]) {
  t("cert " + n, ctx({ cert: f(n) }));
  t("agent1 key, cert " + n, ctx({ key, cert: f(n) }));
  t("ec key, cert " + n, ctx({ key: f("ec-key.pem"), cert: f(n) }));
  t("ca " + n, ctx({ ca: f(n) }));
  t("crl " + n, ctx({ crl: f(n) }));
}
const der = Buffer.from(ca.toString().replace(/-----.*-----|\s/g, ""), "base64");
const brokenPEM = ca.toString().replace(/MII../, "AAAAA");
for (const n of ["ca", "cert", "crl"]) {
  t(n + " der", ctx({ [n]: der }));
  t(n + " broken body", ctx({ [n]: brokenPEM }));
  t(n + " truncated", ctx({ [n]: ca.toString().slice(0, 300) }));
  t(n + " array", ctx({ [n]: [ca, "x"] }));
  t(n + " good then broken", ctx({ [n]: ca + brokenPEM }));
}
t("keys and certs of two kinds", ctx({ key: [key, f("ec-key.pem")], cert: [cert, f("ec-cert.pem")] }));
t("keys and certs of two kinds, crossed", ctx({ key: [f("ec-key.pem"), key], cert: [cert, f("ec-cert.pem")] }));
t("two rsa", ctx({ key: [key, f("good-key.pem")], cert: [cert, f("good-cert.pem")] }));
for (const c of ["DES-CBC-SHA", "FOO", "TLS_not_a_cipher", "aes256-sha", "AES256-SHA", "FOO:AES256-SHA", "TLS_AES_128_GCM_SHA256", "tls_aes_128_gcm_sha256", "TLS_AES_128_GCM_SHA256:FOO", "TLS_AES_128_GCM_SHA256:TLS_X", "!TLS_AES_128_GCM_SHA256", "ALL", "HIGH:!aNULL", "HIGH:!HIGH", "DEFAULT", "ALL@SECLEVEL=0", "DEFAULT@SECLEVEL=0", "DEFAULT:@SECLEVEL=9", "AES128-SHA@SECLEVEL=1", "@SECLEVEL=1", "ECDHE+AESGCM", "ECDHE+NOPE", "PSK", "RC4", ":", "::", "AES128-SHA::AES256-SHA", " AES128-SHA", "AES128-SHA AES256-SHA", "AES128-SHA,FOO", "@STRENGTH", "ALL:@FOO", "-ALL", "ALL:-ALL", "kRSA", "aRSA", "ADH", "eNULL", "CAMELLIA", "3DES", "MEDIUM", "LOW", "SUITEB128", "TLSv1.2", "SSLv3", "TLSv1.3", "ECDHE-RSA-AES128-GCM-SHA256", "DHE-RSA-AES128-GCM-SHA256", "TLS_AES_128_CCM_SHA256", "TLS_AES_128_CCM_8_SHA256"]) t("ciphers " + c, ctx({ ciphers: c }));
for (const c of ["auto", "P-256", "prime256v1", "p-256", "P-256:P-384", "P-256:nope", "nope", "X25519", "x25519", "X448", "secp256k1", "secp384r1:secp521r1", "X25519MLKEM768", "P-256::P-384", ":", "?nope:P-256", "ffdhe2048", "brainpoolP256r1", "K-163", "P-224", "DEFAULT", "*P-256/P-384"]) t("ecdhCurve " + c, ctx({ ecdhCurve: c }));
for (const c of ["RSA-PSS+SHA256", "RSA+SHA256:ECDSA+SHA256", "rsa_pss_rsae_sha256", "nope", "ed25519", "RSA+NOPE", "ECDSA+SHA256:nope", ":"]) t("sigalgs " + c, ctx({ sigalgs: c }));
for (const p of ["auto", "x", f("dh512.pem"), f("dh1024.pem"), f("dh2048.pem"), cert]) t("dhparam " + p.length, ctx({ dhparam: p }));
for (const n of [1, 16, 31, 32, 33, 64]) t("sessionIdContext " + n, ctx({ sessionIdContext: "x".repeat(n) }));
for (const v of [-1, 0, 1.5, 2 ** 31 - 1, 2 ** 31, NaN, "1"]) t("sessionTimeout " + v, ctx({ sessionTimeout: v }));
for (const v of [Buffer.alloc(47), Buffer.alloc(48), new Uint8Array(48), new DataView(new ArrayBuffer(48)), "x".repeat(48), new ArrayBuffer(48)]) t("ticketKeys " + v.constructor.name + (v.byteLength ?? v.length), ctx({ ticketKeys: v }));
for (const v of ["TLSv1", "TLSv1.1", "TLSv1.2", "TLSv1.3", "TLSv1.4", "TLS", "tlsv1.2"]) { t("minVersion " + v, ctx({ minVersion: v })); t("maxVersion " + v, ctx({ maxVersion: v })); }
t("min above max", ctx({ minVersion: "TLSv1.3", maxVersion: "TLSv1.2" }));
for (const v of ["blargh", "SSLv2_method", "SSLv3_method", "SSLv2_client_method", "SSLv3_server_method", "SSLv23_method", "SSLv23_client_method", "TLS_method", "TLS_client_method", "TLS_server_method", "TLSv1_method", "TLSv1_1_method", "TLSv1_2_method", "TLSv1_2_client_method", "TLSv1_3_method", "TLSv1.2", "%s_method"]) t("secureProtocol " + v, ctx({ secureProtocol: v }));
t("secureProtocol and minVersion", ctx({ secureProtocol: "TLS_method", minVersion: "TLSv1.2" }));
t("secureProtocol and maxVersion", ctx({ secureProtocol: "TLS_method", maxVersion: "TLSv1.2" }));
for (const v of [1.5, -1, 2 ** 31, 2 ** 32, "1", NaN]) t("secureOptions " + v, ctx({ secureOptions: v }));
t("engine", ctx({ clientCertEngine: "x" }));
t("engine key", ctx({ privateKeyIdentifier: "x", privateKeyEngine: "y" }));
t("engine key and key", ctx({ key, privateKeyIdentifier: "x", privateKeyEngine: "y" }));
t("engine key 1", ctx({ privateKeyIdentifier: 1, privateKeyEngine: "y" }));
t("engine key 2", ctx({ privateKeyIdentifier: "x", privateKeyEngine: 1 }));
for (const v of bad) for (const n of ["handshakeTimeout", "SNICallback", "pskCallback", "pskIdentityHint", "ALPNCallback", "ALPNProtocols", "sessionTimeout", "ticketKeys", "honorCipherOrder"]) {
  t("Server " + n + "=" + show(v), () => { tls.createServer({ [n]: v }); });
}
for (const v of bad) t("Server options=" + show(v), () => { tls.createServer(v); });
t("Server ALPN both", () => { tls.createServer({ ALPNCallback() {}, ALPNProtocols: ["a"] }); });
t("Server passphrase 1", () => { tls.createServer({ key: "dummykey", passphrase: 1 }); });
const s = tls.createServer({ key, cert });
for (const v of [...bad, new Uint8Array(1), Buffer.alloc(47), Buffer.alloc(48), new DataView(new ArrayBuffer(48))]) t("setTicketKeys " + show(v), () => { s.setTicketKeys(v); });
t("getTicketKeys", () => s.setTicketKeys(Buffer.alloc(48, 7)) || s.getTicketKeys().toString("hex"));
for (const v of bad) t("setSecureContext " + show(v), () => { s.setSecureContext(v); });
for (const v of [undefined, "", null, 0]) t("addContext " + show(v), () => { s.addContext(v, {}); });
t("addContext bad key", () => { s.addContext("a", { key: "x" }); });
t("addContext bad context", () => { s.addContext("a", 1); });
t("server fields", () => { const x = tls.createServer({ key: "", cert: false, honorCipherOrder: 0, ALPNProtocols: ["a", "bc"], sessionTimeout: 5, ciphers: "AES128-SHA" }); return [x.key, x.cert, x.honorCipherOrder, x.ALPNProtocols.toString("hex"), x.sessionTimeout, x.ciphers, typeof x.sessionIdContext, x.requestCert, x.rejectUnauthorized, x.minVersion === undefined]; });
t("https server fields", () => { const x = https.createServer({ key, cert }); return [x.ALPNProtocols.toString("latin1"), x.requestCert, x.rejectUnauthorized]; });
t("https both ALPN", () => { https.createServer({ ALPNCallback() {}, ALPNProtocols: ["a"] }); });
t("https bad key", () => { https.createServer({ key: true }); });
// convertALPNProtocols
for (const v of [["a".repeat(256)], ["a", "b".repeat(300)], [""], [1], [null], "abc", 5, null, new Uint16Array([1, 2])]) t("alpn " + show(v).slice(0, 20), () => { const o = {}; tls.convertALPNProtocols(v, o); return Buffer.isBuffer(o.ALPNProtocols) ? o.ALPNProtocols.toString("hex") : String(o.ALPNProtocols); });
// a client
const conn = (o) => () => { const c = tls.connect(o); c.on("error", () => {}); c.destroy(); };
const sock = () => new Duplex({ read() {}, write(a, b, cb) { cb(); } });
for (const v of [undefined, null, 1, true]) t("connect checkServerIdentity=" + show(v), conn({ socket: sock(), checkServerIdentity: v }));
for (const v of bad) for (const n of ["servername", "minDHSize", "pskCallback", "session", "ALPNProtocols", "requestOCSP", "secureContext", "ciphers"]) t("connect " + n + "=" + show(v), conn({ socket: sock(), [n]: v }));
for (const v of ["127.0.0.1", "::1", "a b", "localhost"]) t("connect servername " + v, conn({ socket: sock(), servername: v }));
for (const v of [0, -1, 1.5, NaN, Infinity]) t("connect minDHSize " + v, conn({ socket: sock(), minDHSize: v }));
const c = new tls.TLSSocket(sock(), { isServer: false }); c.on("error", () => {});
for (const v of [undefined, null, 1, true, {}, "127.0.0.1", "ok"]) t("setServername " + show(v), () => c.setServername(v));
for (const v of [...bad, 511, 512, 16384, 16385, 1.5, -1, NaN]) t("setMaxSendFragment " + show(v), () => c.setMaxSendFragment(v));
for (const v of bad) t("setSession " + show(v), () => c.setSession(v));
for (const v of bad) t("exportKeyingMaterial " + show(v), () => c.exportKeyingMaterial(v, "label"));
for (const v of bad) t("exportKeyingMaterial label " + show(v), () => c.exportKeyingMaterial(8, v));
for (const v of bad) { t("renegotiate " + show(v), () => c.renegotiate(v)); t("renegotiate cb " + show(v), () => c.renegotiate({}, v)); }
const ss = new tls.TLSSocket(sock(), { isServer: true, key, cert }); ss.on("error", () => {});
t("server setServername", () => ss.setServername("x"));
for (const v of bad) t("TLSSocket socket=" + show(v), () => { new tls.TLSSocket(v, {}).destroy(); });
for (const v of bad) t("TLSSocket options=" + show(v), () => { new tls.TLSSocket(sock(), v).destroy(); });
for (const v of badTrace) t("TLSSocket enableTrace=" + show(v), () => { new tls.TLSSocket(sock(), { enableTrace: v }).destroy(); });
{
  const p = tls.createSecureContext().context;
  t("_external", () => typeof p._external);
  t("_external, other receiver", () => ({ __proto__: p })._external);
  t("addCACert", () => { p.addCACert(ca); });
}
for (const v of [...bad, () => {}]) t("getCACertificates " + (typeof v === "function" ? "fn" : show(v)), () => typeof tls.getCACertificates(v));

out.join("\n");
