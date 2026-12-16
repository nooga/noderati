package main

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// node:http2 against real Node, both ways round: a noderati server with
// a Node client and a Node server with a noderati client, over h2c and
// over TLS with ALPN. Each exchange is a POST with a body, a request
// header echoed back, a streamed response and trailers, then a GET
// through the compat API, so HEADERS, DATA, flow control, trailers and
// both server APIs cross the wire between the two implementations.

const h2InteropServer = `
const http2 = require('http2');
const fs = require('fs');
const [mode, certDir] = process.argv.slice(2);
const opts = mode === 'tls'
  ? { key: fs.readFileSync(certDir + '/key.pem'), cert: fs.readFileSync(certDir + '/cert.pem'), allowHTTP1: false }
  : {};
const server = mode === 'tls' ? http2.createSecureServer(opts) : http2.createServer(opts);
server.on('stream', (stream, headers) => {
  if (headers[':path'] !== '/echo') return;
  let body = '';
  stream.setEncoding('utf8');
  stream.on('data', (d) => body += d);
  stream.on('end', () => {
    stream.respond({ ':status': 200, 'x-echo': headers['x-probe'], 'x-alpn': String(stream.session.alpnProtocol) },
      { waitForTrailers: true });
    stream.on('wantTrailers', () => stream.sendTrailers({ 'x-len': String(body.length) }));
    stream.write('echo:');
    stream.end(body.toUpperCase());
  });
});
// the compat API (Http2ServerRequest/Response) on a second server: a
// 'request' listener takes every stream of its server
const compat = (mode === 'tls' ? http2.createSecureServer : http2.createServer)(opts, (req, res) => {
  res.setHeader('content-type', 'text/plain');
  res.end('compat ' + req.method + ' ' + req.httpVersion);
});
server.listen(0, '127.0.0.1', () => compat.listen(0, '127.0.0.1', () =>
  console.log('PORT ' + server.address().port + ' ' + compat.address().port)));
`

const h2InteropClient = `
const http2 = require('http2');
const fs = require('fs');
const [mode, ports, certDir] = process.argv.slice(2);
const [port, compatPort] = ports.split(' ');
const scheme = mode === 'tls' ? 'https' : 'http';
const copts = mode === 'tls' ? { ca: fs.readFileSync(certDir + '/cert.pem') } : {};
const client = http2.connect(scheme + '://127.0.0.1:' + port, copts);
client.on('error', (e) => { console.log('session error ' + e.message); process.exitCode = 1; });
const out = [];
const req = client.request({ ':method': 'POST', ':path': '/echo', 'x-probe': 'probe-' + mode });
req.on('response', (h) => out.push('status ' + h[':status'] + ' echo ' + h['x-echo'] + ' alpn ' + h['x-alpn']));
let body = '';
req.setEncoding('utf8');
req.on('data', (d) => body += d);
req.on('trailers', (t) => out.push('trailer x-len ' + t['x-len']));
req.on('end', () => {
  out.push('body ' + body);
  client.close();
  const c2 = http2.connect(scheme + '://127.0.0.1:' + compatPort, copts);
  const r2 = c2.request({ ':path': '/compat' });
  let b2 = '';
  r2.setEncoding('utf8');
  r2.on('response', (h) => out.push('compat status ' + h[':status'] + ' ' + h['content-type']));
  r2.on('data', (d) => b2 += d);
  r2.on('end', () => {
    out.push('compat body ' + b2);
    console.log(out.join('\n'));
    c2.close();
  });
});
req.write('hello ');
req.end('h2 '.repeat(30000));
`

func TestHTTP2InteropWithNode(t *testing.T) {
	nodeBin, err := exec.LookPath("node")
	if err != nil {
		t.Skip("real node not on PATH")
	}
	dir := t.TempDir()
	writeTestCert(t, dir)
	serverJS := filepath.Join(dir, "server.js")
	clientJS := filepath.Join(dir, "client.js")
	if err := os.WriteFile(serverJS, []byte(h2InteropServer), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(clientJS, []byte(h2InteropClient), 0o644); err != nil {
		t.Fatal(err)
	}
	self := func(args ...string) *exec.Cmd {
		cmd := exec.Command(os.Args[0], append([]string{"-test.run=^$"}, args...)...)
		cmd.Env = append(os.Environ(), "NODERATI_AS_CLI=1")
		return cmd
	}
	node := func(args ...string) *exec.Cmd { return exec.Command(nodeBin, args...) }
	runtimes := map[string]func(args ...string) *exec.Cmd{"noderati": self, "node": node}

	for _, mode := range []string{"h2c", "tls"} {
		alpn := "h2c"
		if mode == "tls" {
			alpn = "h2"
		}
		want := strings.Join([]string{
			"status 200 echo probe-" + mode + " alpn " + alpn,
			"trailer x-len " + itoa(len("hello ")+3*30000),
			"body echo:HELLO " + strings.Repeat("H2 ", 30000),
			"compat status 200 text/plain",
			"compat body compat GET 2.0",
		}, "\n") + "\n"
		for _, pair := range [][2]string{{"noderati", "node"}, {"node", "noderati"}} {
			srvName, cliName := pair[0], pair[1]
			t.Run(mode+"/"+srvName+"-server/"+cliName+"-client", func(t *testing.T) {
				srv := runtimes[srvName](serverJS, mode, dir)
				stdout, err := srv.StdoutPipe()
				if err != nil {
					t.Fatal(err)
				}
				srv.Stderr = os.Stderr
				if err := srv.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() { _ = srv.Process.Kill(); _ = srv.Wait() }()
				port := readPort(t, stdout)
				cli := runtimes[cliName](clientJS, mode, port, dir)
				cli.Stderr = os.Stderr
				done := make(chan struct{})
				var out []byte
				var cerr error
				go func() { out, cerr = cli.Output(); close(done) }()
				select {
				case <-done:
				case <-time.After(30 * time.Second):
					_ = cli.Process.Kill()
					t.Fatal("client timed out")
				}
				if cerr != nil {
					t.Fatalf("client: %v\n%s", cerr, out)
				}
				if string(out) != want {
					t.Errorf("got:\n%.400s\nwant:\n%.400s", out, want)
				}
			})
		}
	}
}

func itoa(n int) string {
	return big.NewInt(int64(n)).String()
}

func readPort(t *testing.T, r interface{ Read([]byte) (int, error) }) string {
	t.Helper()
	ch := make(chan string, 1)
	go func() {
		sc := bufio.NewScanner(r)
		for sc.Scan() {
			if p, ok := strings.CutPrefix(sc.Text(), "PORT "); ok {
				ch <- p
				return
			}
		}
		ch <- ""
	}()
	select {
	case p := <-ch:
		if p == "" {
			t.Fatal("server exited before listening")
		}
		return p
	case <-time.After(20 * time.Second):
		t.Fatal("server did not start")
	}
	return ""
}

// writeTestCert writes a self-signed localhost certificate (cert.pem,
// key.pem) that the clients trust as their CA.
func writeTestCert(t *testing.T, dir string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "localhost"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		IsCA:                  true,
		DNSNames:              []string{"localhost"},
		IPAddresses:           []net.IP{net.ParseIP("127.0.0.1")},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	kb, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: kb})
	if err := os.WriteFile(filepath.Join(dir, "cert.pem"), certPEM, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "key.pem"), keyPEM, 0o600); err != nil {
		t.Fatal(err)
	}
}
