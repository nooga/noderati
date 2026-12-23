package host

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"encoding/asn1"
	"encoding/pem"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"time"

	_ "embed"

	"github.com/nooga/paserati/pkg/vm"
)

//go:embed tls_context.js
var tlsContextShim string

// tls_context.go is what SecureContext is to Node, an OpenSSL SSL_CTX: the
// keys, certificates, certificate authorities and limits of a TLS endpoint.
// tls_context.js sets one up, option by option, through the functions at the
// end of this file.

// defaultSecLevel is OpenSSL's: no RSA or DH key under 2048 bits, and no TLS
// before 1.2.
const defaultSecLevel = 2

type secureCtx struct {
	vmInst *vm.VM

	mu         sync.Mutex
	minVersion uint16
	maxVersion uint16
	options    int64
	secLevel   int

	ciphers  []uint16        // before TLS 1.3, in order of preference
	suites13 []uint16        // nil = no choice made
	curves   []tls.CurveID   // nil = crypto/tls's
	slots    []*identitySlot // in the order they were first filled

	ticketKeys       [48]byte
	sessionIDContext string
	sessionTimeout   time.Duration

	cas   []*x509.Certificate // the context's own authorities
	store *certStore          // those, and the default ones if they hold too
}

// identitySlot is one of OpenSSL's slots for a key and its certificate:
// there is one for each kind of key.
type identitySlot struct {
	kind  string
	key   *asymKey
	leaf  *x509.Certificate
	chain [][]byte // what follows the leaf, if the certificate came with more
}

// ssl option bits a context acts on.
const (
	sslOpNoTicket     = 1 << 14
	sslOpServerPrefer = 1 << 22
	sslOpNoTLSv1      = 1 << 26
	sslOpNoTLSv12     = 1 << 27
	sslOpNoTLSv11     = 1 << 28
	sslOpNoTLSv13     = 1 << 29
)

func secureCtxFromValue(v vm.Value) *secureCtx {
	if v.Type() != vm.TypeObject {
		return nil
	}
	c, _ := v.AsPlainObject().InternalSlots().(*secureCtx)
	return c
}

func sslError(vmInst *vm.VM, num int, reason string) error {
	e := sslErrorInfo(tlsReason{num, reason}, "")
	return &cryptoError{vmInst: vmInst, code: e.code, msg: strings.TrimSuffix(e.message, ":"),
		props: map[string]string{"library": "SSL routines", "reason": reason}}
}

func (c *secureCtx) opErr(msg string) error {
	return &cryptoError{vmInst: c.vmInst, code: "ERR_CRYPTO_OPERATION_FAILED", msg: msg}
}

func (c *secureCtx) typeErr(code, msg string) error {
	return &cryptoError{vmInst: c.vmInst, ctor: "TypeError", code: code, msg: msg}
}

// slot returns the slot for a kind of key, or nil if TLS has none for it.
func (c *secureCtx) slot(kind string) *identitySlot {
	switch kind {
	case "rsa", "rsa-pss", "ec", "ed25519", "dsa":
	default:
		if !strings.HasPrefix(kind, "ml-dsa") {
			return nil
		}
	}
	for _, s := range c.slots {
		if s.kind == kind {
			return s
		}
	}
	s := &identitySlot{kind: kind}
	c.slots = append(c.slots, s)
	return s
}

func (s *identitySlot) matches() bool {
	if s.key == nil || s.leaf == nil {
		return true
	}
	if pub, ok := s.leaf.PublicKey.(interface{ Equal(crypto.PublicKey) bool }); ok {
		if signer := s.key.signer(); signer != nil {
			return pub.Equal(signer.Public())
		}
	}
	return bytes.Equal(s.key.public().spkiDER(), s.leaf.RawSubjectPublicKeyInfo)
}

// signer returns the key for crypto/tls, or nil if it has no use for it.
func (k *asymKey) signer() crypto.Signer {
	if !k.private {
		return nil
	}
	switch {
	case k.rsaPriv != nil:
		return k.rsaPriv
	case k.edPriv != nil:
		return k.edPriv
	case k.ec != nil:
		key, err := x509.ParsePKCS8PrivateKey(k.pkcs8DER())
		if err != nil {
			return nil
		}
		s, _ := key.(crypto.Signer)
		return s
	}
	return nil
}

func (c *secureCtx) setKey(data, pass []byte) error {
	k, err := parseKeyPEM(data, "private", pass)
	if err != nil {
		if err == errNeedPassphrase {
			// Node answers OpenSSL's question for a passphrase with nothing.
			err = errBadDecrypt
		}
		return (&cryptoBinding{vm: c.vmInst}).keyDecodeErr(err)
	}
	return c.useKey(k)
}

func (c *secureCtx) useKey(k *asymKey) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.slot(k.typ)
	if s == nil {
		return sslError(c.vmInst, 247, "unknown certificate type")
	}
	old := s.key
	s.key = k
	if !s.matches() {
		s.key = old
		return osslError(c.vmInst, "05800074", "x509 certificate routines", "key values mismatch")
	}
	return nil
}

// setCert takes a certificate, and those that follow it as its chain.
func (c *secureCtx) setCert(data []byte) error {
	var certs []*x509.Certificate
	for rest := data; ; {
		var blk *pem.Block
		if blk, rest = pem.Decode(rest); blk == nil {
			break
		}
		if blk.Type != "CERTIFICATE" && blk.Type != "X509 CERTIFICATE" && blk.Type != "TRUSTED CERTIFICATE" {
			continue
		}
		cert, err := x509.ParseCertificate(blk.Bytes)
		if err != nil {
			reason, num := "nested asn1 error", "0688010A"
			if len(blk.Bytes) == 0 || blk.Bytes[0] != 0x30 {
				reason, num = "wrong tag", "068000A8"
			}
			return osslError(c.vmInst, num, "asn1 encoding routines", reason)
		}
		certs = append(certs, cert)
	}
	if len(certs) == 0 {
		if bytes.Contains(data, []byte("-----BEGIN CERTIFICATE-----")) {
			return osslError(c.vmInst, "04800066", "PEM routines", "bad end line")
		}
		return osslError(c.vmInst, "0480006C", "PEM routines", "no start line")
	}
	chain := make([][]byte, 0, len(certs)-1)
	for _, cert := range certs[1:] {
		chain = append(chain, cert.Raw)
	}
	return c.useCert(certs[0], chain)
}

func (c *secureCtx) useCert(leaf *x509.Certificate, chain [][]byte) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if weakKey(leaf, c.secLevel) {
		return sslError(c.vmInst, 399, "ee key too small")
	}
	pub, err := parseSPKI(leaf.RawSubjectPublicKeyInfo)
	if err != nil {
		return sslError(c.vmInst, 247, "unknown certificate type")
	}
	s := c.slot(pub.typ)
	if s == nil {
		return sslError(c.vmInst, 247, "unknown certificate type")
	}
	s.leaf, s.chain = leaf, chain
	if !s.matches() {
		s.key = nil // a certificate wins over a key set before it
	}
	return nil
}

// loadPKCS12 takes the key and certificate of a PFX file. Its other
// certificates are the chain, and as in Node the context trusts them.
func (c *secureCtx) loadPKCS12(data, pass []byte) error {
	p, err := parsePKCS12(data, pass)
	switch {
	case err == errP12Unsupported:
		return &cryptoError{vmInst: c.vmInst, code: "ERR_CRYPTO_UNSUPPORTED_OPERATION", msg: "Unsupported PKCS12 PFX data"}
	case err != nil:
		return &cryptoError{vmInst: c.vmInst, msg: err.Error()}
	case p.key == nil:
		return c.opErr("Unable to load private key from PFX data")
	case !p.match:
		return c.opErr("Unable to load certificate from PFX data")
	}
	chain := make([][]byte, 0, len(p.certs)-1)
	for _, cert := range p.certs[1:] {
		chain = append(chain, cert.Raw)
	}
	if err = c.useCert(p.certs[0], chain); err == nil {
		err = c.useKey(p.key)
	}
	if err != nil {
		var ce *cryptoError
		if errors.As(err, &ce) {
			return &cryptoError{vmInst: c.vmInst, msg: ce.props["reason"]}
		}
		return err
	}
	if len(p.certs) > 1 {
		c.addCAs(p.certs[1:])
	}
	return nil
}

// weakKey reports whether a certificate's RSA key is too short for an
// OpenSSL security level.
func weakKey(cert *x509.Certificate, level int) bool {
	k, ok := cert.PublicKey.(*rsa.PublicKey)
	return ok && k.N.BitLen() < minRSABits(level)
}

func minRSABits(level int) int {
	return []int{0, 1024, 2048, 3072, 7680, 15360}[level]
}

func (c *secureCtx) addCAs(certs []*x509.Certificate) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.cas = append(c.cas, certs...)
	c.store = c.store.with(certs)
}

// trust returns what to verify peers against.
func (c *secureCtx) trust() (store *certStore, secLevel int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.store, c.secLevel
}

// addCRLs makes the context check for revoked certificates.
func (c *secureCtx) addCRLs(data []byte) error {
	var lists []*revocationList
	for {
		var blk *pem.Block
		if blk, data = pem.Decode(data); blk == nil {
			break
		}
		if blk.Type != "X509 CRL" {
			continue
		}
		if l, err := parseCRL(blk.Bytes); err == nil {
			lists = append(lists, l)
			break // OpenSSL reads one
		}
	}
	if lists == nil {
		return &cryptoError{vmInst: c.vmInst, code: "ERR_CRYPTO_OPERATION_FAILED", msg: "Failed to parse CRL"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store = c.store.with(nil)
	c.store.crls = append(c.store.crls[:len(c.store.crls):len(c.store.crls)], lists...)
	c.store.checkCRLs = true
	return nil
}

// certificates returns what the slots hold, for crypto/tls.
func (c *secureCtx) certificates() []tls.Certificate {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []tls.Certificate
	for _, s := range c.slots {
		if s.key == nil || s.leaf == nil {
			continue
		}
		signer := s.key.signer()
		if signer == nil {
			continue
		}
		pair := tls.Certificate{Certificate: append([][]byte{s.leaf.Raw}, s.chain...), PrivateKey: signer, Leaf: s.leaf}
		if len(s.chain) == 0 {
			// OpenSSL adds what the store has of the chain, root and all.
			v := &chainVerifier{store: c.store, now: time.Now()}
			v.build([]*x509.Certificate{s.leaf})
			for _, issuer := range v.chain[1:] {
				pair.Certificate = append(pair.Certificate, issuer.Raw)
			}
		}
		out = append(out, pair)
	}
	return out
}

// setCiphers sets the suites for TLS 1.2 and before. An empty list is for a
// context that named only suites of TLS 1.3.
func (c *secureCtx) setCiphers(list string) error {
	parsed := parseCipherList(list)
	c.mu.Lock()
	defer c.mu.Unlock()
	if parsed.secLevel >= 0 {
		c.secLevel = parsed.secLevel
	}
	if parsed.invalid {
		return sslError(c.vmInst, 280, "invalid command")
	}
	c.ciphers = []uint16{} // not nil, which is crypto/tls's own choice
	if len(parsed.ciphers) == 0 && list != "" {
		return sslError(c.vmInst, 185, "no cipher match")
	}
	for _, suite := range parsed.ciphers {
		if goCipherSuites()[suite.id] {
			c.ciphers = append(c.ciphers, suite.id)
		}
	}
	return nil
}

var tls13Suites = map[string]uint16{
	"TLS_AES_128_GCM_SHA256":       tls.TLS_AES_128_GCM_SHA256,
	"TLS_AES_256_GCM_SHA384":       tls.TLS_AES_256_GCM_SHA384,
	"TLS_CHACHA20_POLY1305_SHA256": tls.TLS_CHACHA20_POLY1305_SHA256,
	"TLS_AES_128_CCM_SHA256":       0x1304,
	"TLS_AES_128_CCM_8_SHA256":     0x1305,
}

func (c *secureCtx) setCipherSuites(list string) error {
	var suites []uint16
	for _, name := range strings.Split(list, ":") {
		if id, ok := tls13Suites[name]; ok {
			suites = append(suites, id)
		}
	}
	if len(suites) == 0 {
		return sslError(c.vmInst, 185, "no cipher match")
	}
	c.mu.Lock()
	c.suites13 = suites
	c.mu.Unlock()
	return nil
}

// opensslGroups has OpenSSL's names for key exchange groups; 0 is one that
// crypto/tls does not have.
var opensslGroups = map[string]tls.CurveID{
	"p-256": tls.CurveP256, "prime256v1": tls.CurveP256, "secp256r1": tls.CurveP256,
	"p-384": tls.CurveP384, "secp384r1": tls.CurveP384,
	"p-521": tls.CurveP521, "secp521r1": tls.CurveP521,
	"x25519": tls.X25519, "x25519mlkem768": tls.X25519MLKEM768,
	"secp256r1mlkem768": tls.SecP256r1MLKEM768, "secp384r1mlkem1024": tls.SecP384r1MLKEM1024,
	"x448": 0, "mlkem512": 0, "mlkem768": 0, "mlkem1024": 0, "x448mlkem1024": 0,
	"ffdhe2048": 0, "ffdhe3072": 0, "ffdhe4096": 0, "ffdhe6144": 0, "ffdhe8192": 0,
	"p-192": 0, "prime192v1": 0, "secp192r1": 0, "secp192k1": 0, "p-224": 0, "secp224r1": 0, "secp224k1": 0, "secp256k1": 0,
	"brainpoolp256r1": 0, "brainpoolp384r1": 0, "brainpoolp512r1": 0,
	"brainpoolp256r1tls13": 0, "brainpoolp384r1tls13": 0, "brainpoolp512r1tls13": 0,
	"k-163": 0, "b-163": 0, "k-233": 0, "b-233": 0, "k-283": 0, "b-283": 0, "k-409": 0, "b-409": 0, "k-571": 0, "b-571": 0,
}

func (c *secureCtx) setCurves(list string) error {
	if list == "auto" || list == "" {
		return nil
	}
	var curves []tls.CurveID
	for _, name := range strings.FieldsFunc(strings.ReplaceAll(list, "::", ":!:"), func(r rune) bool { return r == ':' || r == '/' }) {
		optional := false
		for name != "" && strings.IndexByte("?*", name[0]) >= 0 {
			optional = optional || name[0] == '?'
			name = name[1:]
		}
		if name == "DEFAULT" {
			curves = append(curves, tls.X25519MLKEM768, tls.X25519, tls.CurveP256, tls.CurveP384, tls.CurveP521)
			continue
		}
		id, known := opensslGroups[strings.ToLower(name)]
		if !known && !optional {
			return c.opErr("Failed to set ECDH curve")
		}
		if id != 0 && !slices.Contains(curves, id) {
			curves = append(curves, id)
		}
	}
	if len(curves) == 0 {
		// Nothing known, or nothing crypto/tls has: to use others than
		// those asked for would be worse.
		return c.opErr("Failed to set ECDH curve")
	}
	c.mu.Lock()
	c.curves = curves
	c.mu.Unlock()
	return nil
}

// checkDHParam judges DH parameters as OpenSSL would. crypto/tls has no
// finite-field DH, so they have no other use.
func (c *secureCtx) checkDHParam(data []byte) (warning string, err error) {
	blk, _ := pem.Decode(data)
	if blk == nil || blk.Type != "DH PARAMETERS" {
		return "", nil
	}
	var p struct{ P, G *big.Int }
	if _, err := asn1.Unmarshal(blk.Bytes, &p); err != nil {
		return "", nil
	}
	c.mu.Lock()
	level := c.secLevel
	c.mu.Unlock()
	bits := p.P.BitLen()
	if bits < 1024 {
		return "", c.typeErr("ERR_INVALID_ARG_VALUE", "DH parameter is less than 1024 bits")
	}
	if bits < minRSABits(level) {
		return "", c.opErr("Error setting temp DH parameter")
	}
	if bits < 2048 {
		return "DH parameter is less than 2048 bits", nil
	}
	return "", nil
}

// versions returns the range of versions left by all that limits it: the
// options, the security level and the cipher lists.
func (c *secureCtx) versions() (lo, hi uint16, err error) {
	disabled := map[uint16]bool{
		tls.VersionTLS10: c.options&sslOpNoTLSv1 != 0 || c.secLevel > 0,
		tls.VersionTLS11: c.options&sslOpNoTLSv11 != 0 || c.secLevel > 0,
		tls.VersionTLS12: c.options&sslOpNoTLSv12 != 0,
		tls.VersionTLS13: c.options&sslOpNoTLSv13 != 0,
	}
	no12, no13 := len(c.ciphers) == 0, true
	for _, id := range c.suites13 {
		no13 = no13 && tls.CipherSuiteName(id) == fmt.Sprintf("0x%04X", id)
	}
	no13 = no13 && c.suites13 != nil
	err = errNoProtocols
	for v := uint16(tls.VersionTLS13); v >= tls.VersionTLS10; v-- {
		if v < c.minVersion || c.maxVersion != 0 && v > c.maxVersion || disabled[v] {
			if hi != 0 {
				break // like OpenSSL, no gaps
			}
			continue
		}
		if v == tls.VersionTLS13 && no13 || v < tls.VersionTLS13 && no12 {
			err = errNoCiphers // unless there is another version
			if hi != 0 {
				break
			}
			continue
		}
		if hi == 0 {
			hi = v
		}
		lo = v
	}
	if hi != 0 {
		err = nil
	}
	return lo, hi, err
}

// configure puts what the context holds into a config. An error means that
// no connection can come of it.
func (c *secureCtx) configure(conf *tls.Config) error {
	c.identify(conf)
	c.mu.Lock()
	defer c.mu.Unlock()
	lo, hi, err := c.versions()
	conf.MinVersion, conf.MaxVersion = lo, hi
	conf.CipherSuites = c.ciphers
	conf.CurvePreferences = c.curves
	return err
}

// pickSuite chooses the cipher suite for a client, as OpenSSL does: the first
// that both have, in the server's order with SSL_OP_CIPHER_SERVER_PREFERENCE
// and otherwise in the client's, among those that fit the certificates.
// crypto/tls would go by an order of its own. In TLS 1.3 it cannot be told
// what to choose, so there it is only seen to that something is left.
func (c *secureCtx) pickSuite(conf *tls.Config, hello *tls.ClientHelloInfo) ([]uint16, error) {
	var version uint16
	for _, v := range hello.SupportedVersions {
		if v >= conf.MinVersion && v <= conf.MaxVersion {
			version = max(version, v)
		}
	}
	if version == 0 {
		return conf.CipherSuites, nil // crypto/tls will say so
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if version == tls.VersionTLS13 {
		for _, id := range c.suites13 {
			if slices.Contains(hello.CipherSuites, id) {
				return conf.CipherSuites, nil
			}
		}
		if c.suites13 == nil {
			return conf.CipherSuites, nil
		}
		return nil, errNoSharedCipher
	}
	first, second := hello.CipherSuites, conf.CipherSuites
	if c.options&sslOpServerPrefer != 0 {
		first, second = second, first
	}
	for _, id := range first {
		if slices.Contains(second, id) && suiteFits(id, version, conf, hello) {
			return []uint16{id}, nil
		}
	}
	return nil, errNoSharedCipher
}

func suiteFits(id, version uint16, conf *tls.Config, hello *tls.ClientHelloInfo) bool {
	name := tls.CipherSuiteName(id)
	ecdhe := strings.HasPrefix(name, "TLS_ECDHE_")
	if ecdhe && len(hello.SupportedCurves) > 0 && len(conf.CurvePreferences) > 0 &&
		!slices.ContainsFunc(conf.CurvePreferences, func(g tls.CurveID) bool { return slices.Contains(hello.SupportedCurves, g) }) {
		return false
	}
	for _, suite := range slices.Concat(tls.CipherSuites(), tls.InsecureCipherSuites()) {
		if suite.ID == id && !slices.Contains(suite.SupportedVersions, version) {
			return false
		}
	}
	return slices.ContainsFunc(conf.Certificates, func(cert tls.Certificate) bool {
		_, isRSA := cert.Leaf.PublicKey.(*rsa.PublicKey)
		return isRSA != strings.HasPrefix(name, "TLS_ECDHE_ECDSA_")
	})
}

// identify puts who the context is, and whom it trusts, into a config.
func (c *secureCtx) identify(conf *tls.Config) {
	certs := c.certificates()
	conf.Certificates = certs
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.cas) > 0 { // a server names them when it asks for a certificate
		conf.ClientCAs = x509.NewCertPool()
		for _, ca := range c.cas {
			conf.ClientCAs.AddCert(ca)
		}
	}
	// A client sends its certificate whether or not the server named the
	// issuer; crypto/tls on its own would hold it back.
	conf.GetClientCertificate = func(asked *tls.CertificateRequestInfo) (*tls.Certificate, error) {
		any := *asked
		any.AcceptableCAs = nil
		for i := range certs {
			if any.SupportsCertificate(&certs[i]) == nil {
				return &certs[i], nil
			}
		}
		return &tls.Certificate{}, nil
	}
}

func installSecureContextNatives(vmInst *vm.VM, b *vm.PlainObject, roots *defaultRoots) {
	b.SetOwn("newSecureContext", vm.NewNativeFunction(2, false, "newSecureContext", func(args []vm.Value) (vm.Value, error) {
		o := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
		c := &secureCtx{
			vmInst:         vmInst,
			minVersion:     uint16(argAt(args, 0).ToFloat()),
			maxVersion:     uint16(argAt(args, 1).ToFloat()),
			secLevel:       defaultSecLevel,
			store:          newCertStore(nil),
			sessionTimeout: opensslSessionTimeout,
		}
		if _, err := rand.Read(c.ticketKeys[:]); err != nil {
			return vm.Undefined, err
		}
		o.SetInternalSlots(c)
		return vm.NewValueFromPlainObject(o), nil
	}))
	// Each of the others takes the context first.
	fn := func(name string, f func(c *secureCtx, args []vm.Value) (vm.Value, error)) {
		b.SetOwn(name, vm.NewNativeFunction(2, true, name, func(args []vm.Value) (vm.Value, error) {
			c := secureCtxFromValue(argAt(args, 0))
			if c == nil {
				return vm.Undefined, vmInst.NewTypeError("Illegal invocation")
			}
			return f(c, args[1:])
		}))
	}
	bytesOf := func(args []vm.Value, i int) []byte {
		v := argAt(args, i)
		if v.IsUndefined() || v.Type() == vm.TypeNull {
			return nil
		}
		return append([]byte{}, valueToBytes(vmInst, v)...)
	}
	set := func(name string, f func(c *secureCtx, args []vm.Value) error) {
		fn(name, func(c *secureCtx, args []vm.Value) (vm.Value, error) { return vm.Undefined, f(c, args) })
	}
	set("contextCheck", func(*secureCtx, []vm.Value) error { return nil })
	set("contextSetKey", func(c *secureCtx, args []vm.Value) error { return c.setKey(bytesOf(args, 0), bytesOf(args, 1)) })
	set("contextLoadPKCS12", func(c *secureCtx, args []vm.Value) error {
		return c.loadPKCS12(bytesOf(args, 0), bytesOf(args, 1))
	})
	set("contextSetCert", func(c *secureCtx, args []vm.Value) error { return c.setCert(bytesOf(args, 0)) })
	set("contextAddCA", func(c *secureCtx, args []vm.Value) error {
		c.addCAs(parseCACerts(bytesOf(args, 0)))
		return nil
	})
	set("contextAddRoots", func(c *secureCtx, _ []vm.Value) error {
		c.mu.Lock()
		c.store = roots.get()
		c.mu.Unlock()
		return nil
	})
	set("contextAddCRL", func(c *secureCtx, args []vm.Value) error { return c.addCRLs(bytesOf(args, 0)) })
	set("contextAllowPartialChain", func(c *secureCtx, _ []vm.Value) error {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.store = c.store.with(nil)
		c.store.partialChain = true
		return nil
	})
	set("contextSetCiphers", func(c *secureCtx, args []vm.Value) error { return c.setCiphers(argAt(args, 0).ToString()) })
	set("contextSetCipherSuites", func(c *secureCtx, args []vm.Value) error { return c.setCipherSuites(argAt(args, 0).ToString()) })
	set("contextSetCurves", func(c *secureCtx, args []vm.Value) error { return c.setCurves(argAt(args, 0).ToString()) })
	set("contextSetOptions", func(c *secureCtx, args []vm.Value) error {
		c.mu.Lock()
		c.options |= int64(argAt(args, 0).ToFloat())
		c.mu.Unlock()
		return nil
	})
	set("contextSetVersions", func(c *secureCtx, args []vm.Value) error {
		c.mu.Lock()
		c.minVersion, c.maxVersion = uint16(argAt(args, 0).ToFloat()), uint16(argAt(args, 1).ToFloat())
		c.mu.Unlock()
		return nil
	})
	set("contextSetSessionIdContext", func(c *secureCtx, args []vm.Value) error {
		c.mu.Lock()
		c.sessionIDContext = argAt(args, 0).ToString()
		c.mu.Unlock()
		return nil
	})
	set("contextSetSessionTimeout", func(c *secureCtx, args []vm.Value) error {
		c.mu.Lock()
		c.sessionTimeout = time.Duration(argAt(args, 0).ToFloat()) * time.Second
		c.mu.Unlock()
		return nil
	})
	set("contextSetTicketKeys", func(c *secureCtx, args []vm.Value) error {
		c.mu.Lock()
		copy(c.ticketKeys[:], bytesOf(args, 0))
		c.mu.Unlock()
		return nil
	})
	fn("contextGetTicketKeys", func(c *secureCtx, _ []vm.Value) (vm.Value, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return wrapBuffer(vmInst, c.ticketKeys[:]), nil
	})
	fn("contextVersions", func(c *secureCtx, _ []vm.Value) (vm.Value, error) {
		c.mu.Lock()
		defer c.mu.Unlock()
		return vm.NewArrayWithArgs([]vm.Value{vm.NumberValue(float64(c.minVersion)), vm.NumberValue(float64(c.maxVersion))}), nil
	})
	fn("contextCheckDHParam", func(c *secureCtx, args []vm.Value) (vm.Value, error) {
		warning, err := c.checkDHParam(bytesOf(args, 0))
		if err != nil || warning == "" {
			return vm.Undefined, err
		}
		return vm.NewString(warning), nil
	})
}
