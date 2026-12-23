package host

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// writeTestPKI writes the keys, certificates and revocation lists that the
// scripts in testdata/tls* read from $TLS_TEST_DIR. To record a want.txt run
// a test with TLS_TEST_KEEP=<dir> and give Node that directory.
//
//	ca       a root; ca2 another one
//	inter    an authority under ca, and leaf a server's certificate under it
//	server   a server's certificate under ca, revoked in ca-crl.pem
//	good     the same, not revoked
//	expired  the same, expired
//	client   a client's certificate under ca
//	other    a server's certificate under ca2
//	ec, ed   as server, with other kinds of keys
//	self     as server, but issued by itself
//	weak     as server, with an RSA key of 1024 bits
func writeTestPKI(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("TLS_TEST_KEEP")
	if dir == "" {
		dir = t.TempDir()
	}
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	write := func(name, kind string, der []byte) {
		check(os.WriteFile(filepath.Join(dir, name), pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: der}), 0o600))
	}
	type entity struct {
		key  crypto.Signer
		cert *x509.Certificate
	}
	rsaKey := func(bits int) crypto.Signer {
		k, err := rsa.GenerateKey(rand.Reader, bits)
		check(err)
		return k
	}
	serial := int64(0x1000)
	now := time.Now()
	issue := func(name string, key crypto.Signer, parent *entity, change func(*x509.Certificate)) *entity {
		serial++
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(serial),
			Subject:      pkix.Name{CommonName: name, Organization: []string{"noderati test"}},
			NotBefore:    now.Add(-24 * time.Hour), NotAfter: now.Add(24 * time.Hour),
			KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
			BasicConstraintsValid: true,
		}
		if change != nil {
			change(tmpl)
		}
		signer, issuer := key, tmpl
		if parent != nil {
			signer, issuer = parent.key, parent.cert
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, issuer, key.Public(), signer)
		check(err)
		cert, err := x509.ParseCertificate(der)
		check(err)
		write(name+"-cert.pem", "CERTIFICATE", der)
		keyDER, err := x509.MarshalPKCS8PrivateKey(key)
		check(err)
		write(name+"-key.pem", "PRIVATE KEY", keyDER)
		return &entity{key, cert}
	}
	isCA := func(c *x509.Certificate) {
		c.IsCA = true
		c.KeyUsage = x509.KeyUsageCertSign | x509.KeyUsageCRLSign
	}
	isServer := func(c *x509.Certificate) {
		c.DNSNames = []string{"localhost", "server.test"}
		c.IPAddresses = []net.IP{net.IPv4(127, 0, 0, 1)}
		c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}
	}
	ca := issue("ca", rsaKey(2048), nil, isCA)
	ca2 := issue("ca2", rsaKey(2048), nil, isCA)
	inter := issue("inter", rsaKey(2048), ca, isCA)
	issue("leaf", rsaKey(2048), inter, isServer)
	server := issue("server", rsaKey(2048), ca, isServer)
	issue("good", rsaKey(2048), ca, isServer)
	issue("expired", rsaKey(2048), ca, func(c *x509.Certificate) {
		isServer(c)
		c.NotAfter = now.Add(-time.Hour)
	})
	issue("client", rsaKey(2048), ca, func(c *x509.Certificate) { c.ExtKeyUsage = []x509.ExtKeyUsage{x509.ExtKeyUsageClientAuth} })
	issue("other", rsaKey(2048), ca2, isServer)
	ecKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	check(err)
	issue("ec", ecKey, ca, isServer)
	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	check(err)
	issue("ed", edKey, ca, isServer)
	issue("self", rsaKey(2048), nil, isServer)
	issue("weak", rsaKey(1024), ca, isServer)

	crl := func(name string, issuer *entity, next time.Time, revoked ...*entity) {
		list := &x509.RevocationList{Number: big.NewInt(1), ThisUpdate: now.Add(-2 * time.Hour), NextUpdate: next}
		for _, r := range revoked {
			list.RevokedCertificateEntries = append(list.RevokedCertificateEntries,
				x509.RevocationListEntry{SerialNumber: r.cert.SerialNumber, RevocationTime: now.Add(-3 * time.Hour)})
		}
		der, err := x509.CreateRevocationList(rand.Reader, list, issuer.cert, issuer.key)
		check(err)
		write(name, "X509 CRL", der)
	}
	crl("ca-crl.pem", ca, now.Add(time.Hour), server)
	crl("ca-old-crl.pem", ca, now.Add(-time.Hour))
	crl("ca2-crl.pem", ca2, now.Add(time.Hour))

	//nolint:staticcheck // the format is what is tested
	enc, err := x509.EncryptPEMBlock(rand.Reader, "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(server.key.(*rsa.PrivateKey)), []byte("password"), x509.PEMCipherAES128)
	check(err)
	check(os.WriteFile(filepath.Join(dir, "server-encrypted-key.pem"), pem.EncodeToMemory(enc), 0o600))
	pub, err := x509.MarshalPKIXPublicKey(server.key.Public())
	check(err)
	write("server-public.pem", "PUBLIC KEY", pub)
	for name, bits := range map[string]uint{"dh512.pem": 511, "dh1024.pem": 1023, "dh2048.pem": 2047} {
		// only the size is looked at
		p := new(big.Int).SetBit(new(big.Int), int(bits), 1)
		der, err := asn1.Marshal(struct{ P, G *big.Int }{p.SetBit(p, 0, 1), big.NewInt(2)})
		check(err)
		write(name, "DH PARAMETERS", der)
	}
	return dir
}

// TestTLSArgumentsMatchNode: which arguments node:tls refuses, and how.
func TestTLSArgumentsMatchNode(t *testing.T) {
	t.Setenv("TLS_TEST_DIR", writeTestPKI(t))
	compareWithNodeOutput(t, "testdata/tlsargs")
}

// TestTLSVerifyMatchesNode: which certificates are refused, on both sides.
func TestTLSVerifyMatchesNode(t *testing.T) {
	t.Setenv("TLS_TEST_DIR", writeTestPKI(t))
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	compareWithNodeOutput(t, "testdata/tlsverify")
}

// TestBundledCertsParse: crypto/x509 is stricter than OpenSSL, and an
// authority it cannot read would be missing without a word.
func TestBundledCertsParse(t *testing.T) {
	if got, want := len(bundledCerts.get().certs), strings.Count(string(cacertsPEM), "BEGIN CERTIFICATE"); got != want {
		t.Errorf("read %d of %d certificates", got, want)
	}
}

// TestTLSVersionsMatchNode: versions and cipher suites. The command line's
// options are in cmd/noderati's tests.
func TestTLSVersionsMatchNode(t *testing.T) {
	t.Setenv("TLS_TEST_DIR", writeTestPKI(t))
	compareWithNodeOutput(t, "testdata/tlsversions")
}

// TestTLSSessionsMatchNode: what is resumed, and that nobody gets in with a
// session who would be refused without one.
func TestTLSSessionsMatchNode(t *testing.T) {
	t.Setenv("TLS_TEST_DIR", writeTestPKI(t))
	compareWithNodeOutput(t, "testdata/tlssession")
}

// TestTLSSessionWithoutCertificate: a client that had no certificate when its
// TLS 1.3 session was made is not authorized by resuming it, nor let in by a
// server that wants one. (In Node v26.3.0 it is both, if the two servers share
// their ticket keys and sessionIdContext.)
func TestTLSSessionWithoutCertificate(t *testing.T) {
	t.Setenv("TLS_TEST_DIR", writeTestPKI(t))
	got := runScriptString(t, `
import tls from "node:tls";
import fs from "node:fs";
const f = (n) => fs.readFileSync(process.env.TLS_TEST_DIR + "/" + n);
const out = [];
const listen = (rejectUnauthorized) => new Promise((resolve) => {
  const s = tls.createServer({ key: f("good-key.pem"), cert: f("good-cert.pem"), ca: f("ca-cert.pem"), requestCert: true,
    rejectUnauthorized, ticketKeys: Buffer.alloc(48, 1), sessionIdContext: "x" }, (c) => {
    out.push("let in " + c.isSessionReused() + " " + c.authorized);
    c.end("x");
  });
  s.on("tlsClientError", (e) => out.push(e.code));
  s.listen(0, "127.0.0.1", () => resolve(s));
});
const connect = (s, session) => new Promise((resolve) => {
  const c = tls.connect({ port: s.address().port, host: "127.0.0.1", servername: "localhost", ca: f("ca-cert.pem"), session });
  c.on("session", (x) => { session = x; });
  c.on("error", () => {});
  c.resume();
  c.on("close", () => resolve(session));
});
const asks = await listen(false), strict = await listen(true);
const session = await connect(asks);
await connect(asks, session);
await connect(strict, session);
asks.close();
strict.close();
out.join("; ");
`)
	if want := "let in false false; let in true false; ERR_SSL_PEER_DID_NOT_RETURN_A_CERTIFICATE"; got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
}

// TestTLSPFXMatchesNode: PFX files, and that one gets nobody in whose
// certificate is not trusted.
func TestTLSPFXMatchesNode(t *testing.T) {
	compareWithNodeOutput(t, "testdata/tlspfx")
}

// TestTLSSNIMatchesNode: contexts chosen by server name, and that a client is
// verified against the chosen one's authorities and no others.
func TestTLSSNIMatchesNode(t *testing.T) {
	t.Setenv("TLS_TEST_DIR", writeTestPKI(t))
	t.Setenv("NODE_EXTRA_CA_CERTS", "")
	compareWithNodeOutput(t, "testdata/tlssni")
}

// TestTLSCertificatesMatchNode: what the socket tells of certificates, and
// that a name with another one written into it is not taken for that.
func TestTLSCertificatesMatchNode(t *testing.T) {
	compareWithNodeOutput(t, "testdata/tlscerts")
}
