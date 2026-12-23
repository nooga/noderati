// PFX files: what is read, what is refused, and that one gets nobody in whose
// certificate is not trusted. The files were made with OpenSSL 3.6 for this
// test. want.txt is the output under Node.
import tls from "node:tls";
import fs from "node:fs";
const f = (n) => fs.readFileSync("testdata/tlspfx/" + n);
const out = [];
const ca = f("ca.pem"), pw = "pw";

const load = (label, options) => {
  try {
    tls.createSecureContext(options);
    out.push(`${label}: ok`);
  } catch (e) { out.push(`${label}: ${e.name} ${e.code} ${e.message}`); }
};
for (const n of ["chain", "aes", "empty", "nomac", "pbmac1", "des2", "des3", "rc2", "nokey", "nocert"]) {
  const pfx = f(n + ".pfx");
  load(`${n} right`, { pfx, passphrase: { empty: "", des3: "zażółć😀" }[n] ?? pw });
  load(`${n} wrong`, { pfx, passphrase: "wrong" });
  load(`${n} none`, { pfx });
}
const aes = f("aes.pfx");
load("array", { pfx: [aes], passphrase: pw });
load("array of objects", { pfx: [{ buf: aes, passphrase: pw }, { buf: f("empty.pfx") }], passphrase: "" });
load("own passphrase first", { pfx: [{ buf: aes, passphrase: pw }], passphrase: "wrong" });
load("common passphrase", { pfx: [{ buf: aes }], passphrase: pw });
load("object without array", { pfx: { buf: aes, passphrase: pw } });
load("Uint8Array", { pfx: new Uint8Array(aes), passphrase: Buffer.from(pw) });
load("text", { pfx: "text" });
load("nothing in it", { pfx: Buffer.alloc(0) });
load("cut short", { pfx: aes.subarray(0, 300), passphrase: pw });
load("with more after it", { pfx: Buffer.concat([aes, Buffer.from("more")]), passphrase: pw });
load("number", { pfx: 1 });
load("passphrase a number", { pfx: aes, passphrase: 1 });
load("PBE-SHA1-3DES key", { key: f("des3-key.pem"), cert: f("leaf.pem"), passphrase: pw });
load("PBE-SHA1-3DES key, wrong", { key: f("des3-key.pem"), cert: f("leaf.pem"), passphrase: "wrong" });
for (let i = 0, damaged = 0; i < aes.length; i += 97) {
  // The MAC covers what matters.
  const pfx = Buffer.from(aes);
  pfx[i] ^= 0x55;
  try { tls.createSecureContext({ pfx, passphrase: pw }); } catch { damaged++; }
  if (i + 97 >= aes.length) out.push(`damaged: ${damaged} of ${Math.ceil(aes.length / 97)} refused`);
}

function run(label, server, client) {
  return new Promise((resolve) => {
    let theirs = "", ours = "";
    const s = tls.createServer(server, (c) => {
      theirs = `${c.authorized} ${c.authorizationError} ${c.getPeerCertificate().subject?.CN}`;
      c.on("error", () => {});
      c.end("x");
    });
    s.on("tlsClientError", (e) => { theirs = e.code; });
    s.listen(0, "127.0.0.1", () => {
      const c = tls.connect({ port: s.address().port, host: "127.0.0.1", servername: "localhost", ...client }, () => {
        const chain = [];
        for (let x = c.getPeerCertificate(true); x && chain.length < 5; x = x.issuerCertificate === x ? null : x.issuerCertificate) {
          chain.push(x.subject.CN);
        }
        ours = `${c.authorized} ${chain} ${c.getCertificate()?.subject?.CN}`;
      });
      c.on("error", (e) => { ours ||= e.code; });
      c.resume();
      c.on("close", async () => {
        for (let i = 0; i < 400 && !theirs; i++) await new Promise((r) => setTimeout(r, 5));
        out.push(`${label}: client ${ours} | server ${theirs}`);
        s.close(resolve);
      });
    });
  });
}
const chain = { pfx: f("chain.pfx"), passphrase: pw }, other = { pfx: f("other.pfx"), passphrase: pw };
await run("server's chain", chain, { ca });
await run("client does not know the CA", chain, {});
await run("client without the CA, which its PFX brings", chain, chain);
await run("server asks, client answers", { ...chain, requestCert: true }, chain);
await run("server refuses another CA's", { ...chain, requestCert: true }, { ...other, ca });
await run("server lets it be", { ...chain, requestCert: true, rejectUnauthorized: false }, { ...other, ca });
await run("client refuses another CA's", other, chain);

out.join("\n");
