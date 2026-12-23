package host

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/pem"
	"sort"
	"strings"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// tls.go is the native half of node:tls. The JS half (tls_shim.go) builds
// TLSSocket on top of net.Socket and tls.Server on top of net.Server,
// exactly like Node; this file only adds what OpenSSL's TLSWrap/
// SecureContext provide natively:
//
//   - secure contexts (tls_context.go, with the cipher lists of tls_ciphers.go),
//   - the TLS layer itself, a handle on top of another one (tls_layer.go),
//   - the errors, in OpenSSL's words (tls_errors.go).

// parseCACerts reads the certificates in a PEM file. Like OpenSSL's reading of
// a CA file it stops at what it cannot read, without an error.
func parseCACerts(data []byte) []*x509.Certificate {
	var out []*x509.Certificate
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

// ---- certificate objects ----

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

// certToValue is what getPeerCertificate() returns, the same as an
// X509Certificate's toLegacyObject().
func certToValue(vmInst *vm.VM, c *x509.Certificate) vm.Value {
	x := &x509Cert{c: c}
	info := x.info()
	o := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	set := func(name, key string) {
		switch v := info[key].(type) {
		case string:
			o.SetOwn(name, vm.NewString(v))
		case *string:
			if v == nil {
				o.SetOwn(name, vm.Undefined)
			} else {
				o.SetOwn(name, vm.NewString(*v))
			}
		case int:
			o.SetOwn(name, vm.NumberValue(float64(v)))
		case bool:
			o.SetOwn(name, vm.BooleanValue(v))
		case []string:
			arr := vm.NewArray()
			for _, s := range v {
				arr.AsArray().Append(vm.NewString(s))
			}
			o.SetOwn(name, arr)
		case [][2]string:
			o.SetOwn(name, pairsToValue(v, name == "infoAccess"))
		default:
			o.SetOwn(name, vm.Undefined)
		}
	}
	set("subject", "subjectLegacy")
	set("issuer", "issuerLegacy")
	set("subjectaltname", "subjectAltName")
	o.SetOwn("infoAccess", vm.Undefined)
	if v, _ := info["infoAccessLegacy"].([][2]string); v != nil {
		set("infoAccess", "infoAccessLegacy")
	}
	set("ca", "ca")
	set("modulus", "modulus")
	set("exponent", "exponent")
	o.SetOwn("pubkey", vm.Undefined)
	if b := x.legacyPubkey(); b != nil {
		o.SetOwn("pubkey", wrapBuffer(vmInst, b))
	}
	set("bits", "bits")
	set("valid_from", "validFrom")
	set("valid_to", "validTo")
	set("fingerprint", "fingerprint")
	set("fingerprint256", "fingerprint256")
	set("fingerprint512", "fingerprint512")
	set("ext_key_usage", "keyUsage")
	set("serialNumber", "serialNumber")
	o.SetOwn("raw", wrapBuffer(vmInst, c.Raw))
	set("asn1Curve", "asn1Curve")
	set("nistCurve", "nistCurve")
	return vm.NewValueFromPlainObject(o)
}

// pairsToValue makes an object without a prototype. A name that comes more
// than once has an array of values, or, with lists, every name has one.
func pairsToValue(pairs [][2]string, lists bool) vm.Value {
	o := vm.NewObject(vm.Null).AsPlainObject()
	for _, p := range pairs {
		val := vm.NewString(p[1])
		prev, ok := o.GetOwn(p[0])
		switch {
		case ok && prev.IsArray():
			prev.AsArray().Append(val)
		case ok:
			o.SetOwn(p[0], vm.NewArrayWithArgs([]vm.Value{prev, val}))
		case lists:
			o.SetOwn(p[0], vm.NewArrayWithArgs([]vm.Value{val}))
		default:
			o.SetOwn(p[0], val)
		}
	}
	return vm.NewValueFromPlainObject(o)
}

// peerChain leads from the peer's certificate up: over those it sent, in their
// order, less any that do not belong, and on over what the store has, as far
// as it goes. This is for looking at, not
// the chain that was verified. The second result tells whether the last one
// issued itself.
func peerChain(peer []*x509.Certificate, store *certStore) ([]*x509.Certificate, bool) {
	chain := []*x509.Certificate{peer[0]}
	v := &chainVerifier{store: store, now: time.Now()}
	for _, c := range peer[1:] {
		if checkIssued(chain[len(chain)-1], c) {
			chain = append(chain, c)
		}
	}
	for {
		last := chain[len(chain)-1]
		if checkIssued(last, last) {
			return chain, true
		}
		issuer := v.issuerOf(last, store.named(last.RawIssuer))
		if issuer == nil || len(chain) > maxChain+len(peer) {
			return chain, false
		}
		chain = append(chain, issuer)
	}
}

func certChainToValue(vmInst *vm.VM, peer []*x509.Certificate, store *certStore) vm.Value {
	chain, root := peerChain(peer, store)
	first := certToValue(vmInst, chain[0])
	last := first
	for _, c := range chain[1:] {
		next := certToValue(vmInst, c)
		last.AsPlainObject().SetOwn("issuerCertificate", next)
		last = next
	}
	if root {
		last.AsPlainObject().SetOwn("issuerCertificate", last)
	}
	return first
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
	registerJSShim("noderati-internal:tls-context", tlsContextShim)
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
	installSecureContextNatives(vmInst, b, installRootNatives(b, vmInst))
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
