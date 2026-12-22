package host

import (
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/asn1"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// tls.go is the native half of node:tls. The JS half (tls_shim.go) builds
// TLSSocket on top of net.Socket and tls.Server on top of net.Server,
// exactly like Node; this file only adds what OpenSSL's TLSWrap/
// SecureContext provide natively:
//
//   - secure contexts (key/cert/ca parsed into a tls.Certificate + pool),
//   - the TLS layer itself, a handle on top of another one (tls_layer.go),
//   - the errors, in OpenSSL's words (tls_errors.go).

type secureCtx struct {
	certs   []tls.Certificate
	roots   *x509.CertPool // nil = default CA store
	caPEMs  [][]byte
	ciphers []uint16
}

func secureCtxFromValue(v vm.Value) *secureCtx {
	if v.Type() != vm.TypeObject {
		return nil
	}
	c, _ := v.AsPlainObject().InternalSlots().(*secureCtx)
	return c
}

// pemListOpt reads a key/cert/ca option: a string, a Buffer, or an array
// of either.
func pemListOpt(vmInst *vm.VM, o *vm.PlainObject, key string) [][]byte {
	if o == nil {
		return nil
	}
	v, ok := o.GetOwn(key)
	if !ok || v.IsUndefined() || v.Type() == vm.TypeNull {
		return nil
	}
	if v.IsArray() {
		arr := v.AsArray()
		out := make([][]byte, 0, arr.Length())
		for i := 0; i < arr.Length(); i++ {
			e := arr.Get(i)
			if e.Type() == vm.TypeObject && e.AsTypedArray() == nil {
				if pv, ok := e.AsPlainObject().Get("pem"); ok {
					e = pv
				}
			}
			out = append(out, append([]byte(nil), valueToBytes(vmInst, e)...))
		}
		return out
	}
	return [][]byte{append([]byte(nil), valueToBytes(vmInst, v)...)}
}

var (
	defaultCAMu   sync.Mutex
	defaultCAPEMs [][]byte // nil = system store
	defaultCAPool *x509.CertPool
)

func currentDefaultRoots() *x509.CertPool {
	defaultCAMu.Lock()
	defer defaultCAMu.Unlock()
	return defaultCAPool
}

func parseCACerts(data []byte) []*x509.Certificate {
	var out []*x509.Certificate
	if blk, _ := pem.Decode(data); blk == nil {
		if c, err := x509.ParseCertificate(data); err == nil {
			out = append(out, c)
		}
		return out
	}
	for {
		var blk *pem.Block
		if blk, data = pem.Decode(data); blk == nil {
			return out
		}
		if c, err := x509.ParseCertificate(blk.Bytes); err == nil {
			out = append(out, c)
		}
	}
}

// completeChain adds the issuers of a certificate that comes alone, up to
// the root, from the context's certificate authorities, as OpenSSL does.
func completeChain(pair *tls.Certificate, cas []*x509.Certificate) {
	if len(pair.Certificate) != 1 {
		return
	}
	c, err := x509.ParseCertificate(pair.Certificate[0])
	for n := 0; err == nil && c != nil && n < 10; n++ {
		if string(c.RawIssuer) == string(c.RawSubject) {
			return
		}
		child := c
		c = nil
		for _, ca := range cas {
			if string(ca.RawSubject) == string(child.RawIssuer) && child.CheckSignatureFrom(ca) == nil {
				pair.Certificate = append(pair.Certificate, ca.Raw)
				c = ca
				break
			}
		}
	}
}

func buildSecureContext(vmInst *vm.VM, o *vm.PlainObject) (*secureCtx, error) {
	ctx := &secureCtx{}
	keys := pemListOpt(vmInst, o, "key")
	certs := pemListOpt(vmInst, o, "cert")
	if len(certs) > 0 || len(keys) > 0 {
		if len(keys) == 0 {
			return nil, errors.New("error:0A0000BE:SSL routines::no private key assigned")
		}
		if len(certs) == 0 {
			return nil, errors.New("error:0A0000BE:SSL routines::no certificate assigned")
		}
		for i, k := range keys {
			c := certs[0]
			if i < len(certs) {
				c = certs[i]
			}
			pair, err := tls.X509KeyPair(c, k)
			if err != nil {
				return nil, fmt.Errorf("error:1E08010C:DECODER routines::unsupported (%v)", err)
			}
			ctx.certs = append(ctx.certs, pair)
		}
	}
	if cas := pemListOpt(vmInst, o, "ca"); len(cas) > 0 {
		pool := x509.NewCertPool()
		var caCerts []*x509.Certificate
		for _, c := range cas {
			for _, cert := range parseCACerts(c) {
				pool.AddCert(cert)
				caCerts = append(caCerts, cert)
			}
		}
		ctx.roots = pool
		for i := range ctx.certs {
			completeChain(&ctx.certs[i], caCerts)
		}
		ctx.caPEMs = cas
	}
	if cl := getStrOpt(o, "ciphers", ""); cl != "" {
		ctx.ciphers = parseCipherList(cl)
	}
	return ctx, nil
}

func parseCipherList(list string) []uint16 {
	var out []uint16
	names := map[string]uint16{}
	for _, cs := range tls.CipherSuites() {
		names[strings.ToUpper(goToOpenSSLCipher(cs.Name))] = cs.ID
		names[strings.ToUpper(cs.Name)] = cs.ID
	}
	for _, part := range strings.Split(list, ":") {
		if id, ok := names[strings.ToUpper(strings.TrimSpace(part))]; ok {
			out = append(out, id)
		}
	}
	return out
}

var goToOpenSSLCipherNames = map[string]string{
	"TLS_ECDHE_ECDSA_WITH_AES_128_GCM_SHA256":       "ECDHE-ECDSA-AES128-GCM-SHA256",
	"TLS_ECDHE_RSA_WITH_AES_128_GCM_SHA256":         "ECDHE-RSA-AES128-GCM-SHA256",
	"TLS_ECDHE_ECDSA_WITH_AES_256_GCM_SHA384":       "ECDHE-ECDSA-AES256-GCM-SHA384",
	"TLS_ECDHE_RSA_WITH_AES_256_GCM_SHA384":         "ECDHE-RSA-AES256-GCM-SHA384",
	"TLS_ECDHE_ECDSA_WITH_CHACHA20_POLY1305_SHA256": "ECDHE-ECDSA-CHACHA20-POLY1305",
	"TLS_ECDHE_RSA_WITH_CHACHA20_POLY1305_SHA256":   "ECDHE-RSA-CHACHA20-POLY1305",
	"TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA":          "ECDHE-ECDSA-AES128-SHA",
	"TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA":            "ECDHE-RSA-AES128-SHA",
	"TLS_ECDHE_ECDSA_WITH_AES_256_CBC_SHA":          "ECDHE-ECDSA-AES256-SHA",
	"TLS_ECDHE_RSA_WITH_AES_256_CBC_SHA":            "ECDHE-RSA-AES256-SHA",
	"TLS_RSA_WITH_AES_128_GCM_SHA256":               "AES128-GCM-SHA256",
	"TLS_RSA_WITH_AES_256_GCM_SHA384":               "AES256-GCM-SHA384",
	"TLS_RSA_WITH_AES_128_CBC_SHA":                  "AES128-SHA",
	"TLS_RSA_WITH_AES_256_CBC_SHA":                  "AES256-SHA",
	"TLS_RSA_WITH_AES_128_CBC_SHA256":               "AES128-SHA256",
	"TLS_ECDHE_ECDSA_WITH_AES_128_CBC_SHA256":       "ECDHE-ECDSA-AES128-SHA256",
	"TLS_ECDHE_RSA_WITH_AES_128_CBC_SHA256":         "ECDHE-RSA-AES128-SHA256",
	"TLS_AES_128_GCM_SHA256":                        "TLS_AES_128_GCM_SHA256",
	"TLS_AES_256_GCM_SHA384":                        "TLS_AES_256_GCM_SHA384",
	"TLS_CHACHA20_POLY1305_SHA256":                  "TLS_CHACHA20_POLY1305_SHA256",
}

func goToOpenSSLCipher(name string) string {
	if n, ok := goToOpenSSLCipherNames[name]; ok {
		return n
	}
	return name
}

func tlsVersionName(v uint16) string {
	switch v {
	case tls.VersionTLS10:
		return "TLSv1"
	case tls.VersionTLS11:
		return "TLSv1.1"
	case tls.VersionTLS12:
		return "TLSv1.2"
	case tls.VersionTLS13:
		return "TLSv1.3"
	}
	return "unknown"
}

func tlsVersionFromName(s string) uint16 {
	switch s {
	case "TLSv1":
		return tls.VersionTLS10
	case "TLSv1.1":
		return tls.VersionTLS11
	case "TLSv1.2":
		return tls.VersionTLS12
	case "TLSv1.3":
		return tls.VersionTLS13
	}
	return 0
}

// verifyChain reproduces OpenSSL's verify result for a peer chain.
func verifyChain(chain []*x509.Certificate, roots *x509.CertPool, server bool) (code, msg string) {
	if len(chain) == 0 {
		if server {
			return "", ""
		}
		return "UNABLE_TO_GET_ISSUER_CERT", "unable to get issuer certificate"
	}
	inter := x509.NewCertPool()
	for _, c := range chain[1:] {
		inter.AddCert(c)
	}
	usage := x509.ExtKeyUsageServerAuth
	if server {
		usage = x509.ExtKeyUsageClientAuth
	}
	if roots == nil {
		roots = currentDefaultRoots()
	}
	_, err := chain[0].Verify(x509.VerifyOptions{Roots: roots, Intermediates: inter, KeyUsages: []x509.ExtKeyUsage{usage}})
	if err == nil {
		return "", ""
	}
	var cie x509.CertificateInvalidError
	if errors.As(err, &cie) {
		switch cie.Reason {
		case x509.Expired:
			if time.Now().Before(cie.Cert.NotBefore) {
				return "CERT_NOT_YET_VALID", "certificate is not yet valid"
			}
			return "CERT_HAS_EXPIRED", "certificate has expired"
		case x509.IncompatibleUsage:
			return "UNSUPPORTED_CERTIFICATE_PURPOSE", "unsupported certificate purpose"
		}
	}
	selfSigned := func(c *x509.Certificate) bool {
		return c.CheckSignatureFrom(c) == nil && strings.EqualFold(string(c.RawIssuer), string(c.RawSubject))
	}
	if len(chain) == 1 && selfSigned(chain[0]) {
		return "DEPTH_ZERO_SELF_SIGNED_CERT", "self-signed certificate"
	}
	if len(chain) > 1 && selfSigned(chain[len(chain)-1]) {
		return "SELF_SIGNED_CERT_IN_CHAIN", "self-signed certificate in certificate chain"
	}
	if len(chain) == 1 {
		return "UNABLE_TO_VERIFY_LEAF_SIGNATURE", "unable to verify the first certificate"
	}
	return "UNABLE_TO_GET_ISSUER_CERT_LOCALLY", "unable to get local issuer certificate"
}

// ---- certificate objects ----

var oidShortNames = map[string]string{
	"2.5.4.3": "CN", "2.5.4.6": "C", "2.5.4.7": "L", "2.5.4.8": "ST", "2.5.4.10": "O",
	"2.5.4.11": "OU", "1.2.840.113549.1.9.1": "emailAddress", "2.5.4.5": "serialNumber",
	"2.5.4.4": "SN", "2.5.4.42": "GN", "2.5.4.12": "title", "0.9.2342.19200300.100.1.25": "DC",
}

func nameToValue(vmInst *vm.VM, n pkix.Name) vm.Value {
	o := vm.NewObject(vm.Null).AsPlainObject()
	for _, atv := range n.Names {
		key := oidShortNames[atv.Type.String()]
		if key == "" {
			key = atv.Type.String()
		}
		val := vm.NewString(fmt.Sprint(atv.Value))
		if prev, ok := o.GetOwn(key); ok {
			if prev.IsArray() {
				prev.AsArray().Append(val)
			} else {
				o.SetOwn(key, vm.NewArrayWithArgs([]vm.Value{prev, val}))
			}
			continue
		}
		o.SetOwn(key, val)
	}
	return vm.NewValueFromPlainObject(o)
}

func opensslTime(t time.Time) string {
	return t.UTC().Format("Jan _2 15:04:05 2006 GMT")
}

func colonHex(b []byte) string {
	h := strings.ToUpper(hex.EncodeToString(b))
	var sb strings.Builder
	for i := 0; i < len(h); i += 2 {
		if i > 0 {
			sb.WriteByte(':')
		}
		sb.WriteString(h[i : i+2])
	}
	return sb.String()
}

func subjectAltName(c *x509.Certificate) string {
	var parts []string
	for _, d := range c.DNSNames {
		parts = append(parts, "DNS:"+d)
	}
	for _, ip := range c.IPAddresses {
		parts = append(parts, "IP Address:"+ip.String())
	}
	for _, e := range c.EmailAddresses {
		parts = append(parts, "email:"+e)
	}
	for _, u := range c.URIs {
		parts = append(parts, "URI:"+u.String())
	}
	return strings.Join(parts, ", ")
}

func certToValue(vmInst *vm.VM, c *x509.Certificate) vm.Value {
	o := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	o.SetOwn("subject", nameToValue(vmInst, c.Subject))
	o.SetOwn("issuer", nameToValue(vmInst, c.Issuer))
	if san := subjectAltName(c); san != "" {
		o.SetOwn("subjectaltname", vm.NewString(san))
	}
	o.SetOwn("ca", vm.BooleanValue(c.IsCA))
	switch pk := c.PublicKey.(type) {
	case *rsa.PublicKey:
		o.SetOwn("modulus", vm.NewString(strings.ToUpper(pk.N.Text(16))))
		o.SetOwn("bits", vm.NumberValue(float64(pk.N.BitLen())))
		o.SetOwn("exponent", vm.NewString(fmt.Sprintf("0x%x", pk.E)))
		o.SetOwn("pubkey", wrapBuffer(vmInst, x509.MarshalPKCS1PublicKey(pk)))
	case *ecdsa.PublicKey:
		o.SetOwn("bits", vm.NumberValue(float64(pk.Curve.Params().BitSize)))
		if b, err := pk.Bytes(); err == nil {
			o.SetOwn("pubkey", wrapBuffer(vmInst, b))
		}
		curve := pk.Curve.Params().Name
		asn1Names := map[string]string{"P-256": "prime256v1", "P-384": "secp384r1", "P-521": "secp521r1"}
		o.SetOwn("asn1Curve", vm.NewString(asn1Names[curve]))
		o.SetOwn("nistCurve", vm.NewString(curve))
	case ed25519.PublicKey:
		o.SetOwn("bits", vm.NumberValue(256))
		o.SetOwn("pubkey", wrapBuffer(vmInst, pk))
	}
	o.SetOwn("valid_from", vm.NewString(opensslTime(c.NotBefore)))
	o.SetOwn("valid_to", vm.NewString(opensslTime(c.NotAfter)))
	s1 := sha1.Sum(c.Raw)
	s256 := sha256.Sum256(c.Raw)
	s512 := sha512.Sum512(c.Raw)
	o.SetOwn("fingerprint", vm.NewString(colonHex(s1[:])))
	o.SetOwn("fingerprint256", vm.NewString(colonHex(s256[:])))
	o.SetOwn("fingerprint512", vm.NewString(colonHex(s512[:])))
	if len(c.ExtKeyUsage) > 0 || len(c.UnknownExtKeyUsage) > 0 {
		eku := vm.NewArray()
		arr := eku.AsArray()
		ekuOIDs := map[x509.ExtKeyUsage]string{
			x509.ExtKeyUsageServerAuth: "1.3.6.1.5.5.7.3.1", x509.ExtKeyUsageClientAuth: "1.3.6.1.5.5.7.3.2",
			x509.ExtKeyUsageCodeSigning: "1.3.6.1.5.5.7.3.3", x509.ExtKeyUsageEmailProtection: "1.3.6.1.5.5.7.3.4",
			x509.ExtKeyUsageTimeStamping: "1.3.6.1.5.5.7.3.8", x509.ExtKeyUsageOCSPSigning: "1.3.6.1.5.5.7.3.9",
		}
		for _, u := range c.ExtKeyUsage {
			if s, ok := ekuOIDs[u]; ok {
				arr.Append(vm.NewString(s))
			}
		}
		for _, u := range c.UnknownExtKeyUsage {
			arr.Append(vm.NewString(asn1.ObjectIdentifier(u).String()))
		}
		o.SetOwn("ext_key_usage", eku)
	}
	o.SetOwn("serialNumber", vm.NewString(strings.ToUpper(c.SerialNumber.Text(16))))
	o.SetOwn("raw", wrapBuffer(vmInst, c.Raw))
	return vm.NewValueFromPlainObject(o)
}

func certChainToValue(vmInst *vm.VM, chain []*x509.Certificate, detailed bool) vm.Value {
	first := certToValue(vmInst, chain[0])
	if !detailed {
		return first
	}
	prev := first
	for i := 1; i <= len(chain); i++ {
		var next vm.Value
		if i < len(chain) {
			next = certToValue(vmInst, chain[i])
		} else {
			// The last cert's issuer is itself when self-signed (as
			// node reports), otherwise left pointing at itself too:
			// node fills in the trust-store root, which we don't have
			// as an object here.
			next = prev
		}
		prev.AsPlainObject().SetOwn("issuerCertificate", next)
		prev = next
		if i == len(chain) {
			break
		}
	}
	return first
}

// ---- root certificates ----

var (
	rootPEMOnce sync.Once
	rootPEMs    []string
)

func loadRootPEMs() []string {
	rootPEMOnce.Do(func() {
		for _, f := range []string{
			"/etc/ssl/cert.pem", "/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt",
			"/etc/ssl/ca-bundle.pem", "/etc/pki/tls/cacert.pem", "/usr/local/etc/openssl/cert.pem",
		} {
			data, err := os.ReadFile(f)
			if err != nil {
				continue
			}
			for {
				var blk *pem.Block
				blk, data = pem.Decode(data)
				if blk == nil {
					break
				}
				if blk.Type != "CERTIFICATE" {
					continue
				}
				rootPEMs = append(rootPEMs, strings.TrimRight(string(pem.EncodeToMemory(blk)), "\n"))
			}
			if len(rootPEMs) > 0 {
				break
			}
		}
	})
	return rootPEMs
}

func stringArrayOpt(opts *vm.PlainObject, key string) []string {
	if opts == nil {
		return nil
	}
	v, ok := opts.GetOwn(key)
	if !ok || !v.IsArray() {
		return nil
	}
	arr := v.AsArray()
	out := make([]string, arr.Length())
	for i := 0; i < arr.Length(); i++ {
		out[i] = arr.Get(i).ToString()
	}
	return out
}

func declareTLS() {
	registerJSShim("tls", tlsShim)
}

func installTLSNatives(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok {
		return
	}
	g := gt.AsPlainObject()
	if g == nil {
		return
	}
	b := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	b.SetOwn("createSecureContext", vm.NewNativeFunction(1, false, "createSecureContext", func(args []vm.Value) (vm.Value, error) {
		var o *vm.PlainObject
		if len(args) > 0 && args[0].Type() == vm.TypeObject {
			o = args[0].AsPlainObject()
		}
		ctx, err := buildSecureContext(vmInst, o)
		if err != nil {
			return vm.Undefined, err
		}
		out := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
		out.SetInternalSlots(ctx)
		return vm.NewValueFromPlainObject(out), nil
	}))
	b.SetOwn("rootCertificates", vm.NewNativeFunction(0, false, "rootCertificates", func(_ []vm.Value) (vm.Value, error) {
		arr := vm.NewArray()
		for _, s := range loadRootPEMs() {
			arr.AsArray().Append(vm.NewString(s))
		}
		return arr, nil
	}))
	b.SetOwn("setDefaultCA", vm.NewNativeFunction(1, false, "setDefaultCA", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 || !args[0].IsArray() {
			return vm.Undefined, nil
		}
		arr := args[0].AsArray()
		pool := x509.NewCertPool()
		pems := make([][]byte, 0, arr.Length())
		for i := 0; i < arr.Length(); i++ {
			b := []byte(arr.Get(i).ToString())
			pems = append(pems, b)
			pool.AppendCertsFromPEM(b)
		}
		defaultCAMu.Lock()
		defaultCAPEMs = pems
		defaultCAPool = pool
		defaultCAMu.Unlock()
		return vm.Undefined, nil
	}))
	b.SetOwn("getCiphers", vm.NewNativeFunction(0, false, "getCiphers", func(_ []vm.Value) (vm.Value, error) {
		seen := map[string]bool{}
		var names []string
		for _, cs := range append(tls.CipherSuites(), tls.InsecureCipherSuites()...) {
			n := strings.ToLower(goToOpenSSLCipher(cs.Name))
			if !seen[n] {
				seen[n] = true
				names = append(names, n)
			}
		}
		sort.Strings(names)
		arr := vm.NewArray()
		for _, n := range names {
			arr.AsArray().Append(vm.NewString(n))
		}
		return arr, nil
	}))
	b.SetOwn("newTLSHandle", vm.NewNativeFunction(1, false, "newTLSHandle", func(args []vm.Value) (vm.Value, error) {
		return vm.NewValueFromPlainObject(newTLSHandle(vmInst, argAt(args, 0).IsTruthy()).obj), nil
	}))
	b.SetOwn("newStreamHandle", vm.NewNativeFunction(0, false, "newStreamHandle", func(_ []vm.Value) (vm.Value, error) {
		return vm.NewValueFromPlainObject(newJSStreamHandle(vmInst).obj), nil
	}))
	g.SetOwn("__noderatiTLSBinding", vm.NewValueFromPlainObject(b))
}

// legacyCNMatch is Node's checkServerIdentity fallback that Go dropped:
// a certificate with no subjectAltName at all is matched on its subject
// CN (wildcards allowed in the left-most label), for DNS names only.
func legacyCNMatch(cert *x509.Certificate, host string) bool {
	if len(cert.DNSNames) > 0 || len(cert.IPAddresses) > 0 || len(cert.URIs) > 0 || len(cert.EmailAddresses) > 0 {
		return false
	}
	if isIPString(host) != 0 {
		return false
	}
	cn := strings.ToLower(strings.TrimSuffix(cert.Subject.CommonName, "."))
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if cn == "" {
		return false
	}
	if cn == host {
		return true
	}
	if strings.HasPrefix(cn, "*.") {
		if i := strings.IndexByte(host, '.'); i > 0 && host[i+1:] == cn[2:] && strings.Count(cn, ".") >= 2 {
			return true
		}
	}
	return false
}
