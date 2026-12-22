package host

import (
	"bytes"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"strings"
	"sync"
	"syscall"

	_ "embed"

	"github.com/nooga/paserati/pkg/vm"
)

// tls_roots.go is where trusted certificates come from: the list Node ships,
// NODE_EXTRA_CA_CERTS, the operating system's store and
// tls.setDefaultCACertificates.

// cacertsPEM is Mozilla's list as Node 26 ships it (tls.rootCertificates).
//
//go:embed cacerts.pem
var cacertsPEM []byte

// certStore is OpenSSL's X509_STORE: what a chain is verified against. It
// does not change once it is in use; with adds to a copy.
type certStore struct {
	parent    *certStore // looked in as well
	bySubject map[string][]*x509.Certificate

	crls []*revocationList
	// checkCRLs is on once a revocation list was given: every certificate of
	// a chain then needs one.
	checkCRLs bool
	// partialChain lets a chain end at any certificate of the store, not
	// only at one that signed itself.
	partialChain bool
}

func newCertStore(certs []*x509.Certificate) *certStore {
	return (&certStore{}).with(certs)
}

// with returns a store that also has certs.
func (s *certStore) with(certs []*x509.Certificate) *certStore {
	out := &certStore{parent: s, bySubject: map[string][]*x509.Certificate{}}
	if s != nil {
		out.crls, out.checkCRLs, out.partialChain = s.crls, s.checkCRLs, s.partialChain
	}
	for _, c := range certs {
		k := string(c.RawSubject)
		out.bySubject[k] = append(out.bySubject[k], c)
	}
	return out
}

func (s *certStore) named(subject []byte) []*x509.Certificate {
	var out []*x509.Certificate
	for ; s != nil; s = s.parent {
		out = append(out, s.bySubject[string(subject)]...)
	}
	return out
}

func (s *certStore) contains(c *x509.Certificate) bool {
	for _, o := range s.named(c.RawSubject) {
		if bytes.Equal(o.Raw, c.Raw) {
			return true
		}
	}
	return false
}

// certList is a source of certificates that is read once, when first needed.
type certList struct {
	once sync.Once
	load func() ([]*x509.Certificate, error)

	certs []*x509.Certificate
	pems  []string
	err   error
}

func (l *certList) get() *certList {
	l.once.Do(func() {
		l.certs, l.err = l.load()
		for _, c := range l.certs {
			l.pems = append(l.pems, certPEM(c))
		}
	})
	return l
}

func certPEM(c *x509.Certificate) string {
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: c.Raw}))
}

var (
	bundledCerts = &certList{load: func() ([]*x509.Certificate, error) { return parseCACerts(cacertsPEM), nil }}
	systemCerts  = &certList{load: loadSystemCerts}
	opensslCerts = &certList{load: loadOpenSSLCerts}
	extraCerts   = &certList{load: func() ([]*x509.Certificate, error) {
		file := os.Getenv("NODE_EXTRA_CA_CERTS")
		if file == "" {
			return nil, nil
		}
		data, err := os.ReadFile(file)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Warning: Ignoring extra certs from `%s`, load failed: %s\n", file, opensslFileError(err))
			return nil, err
		}
		return parseCACerts(data), nil
	}}
)

// opensslFileError words a failure to open a file as OpenSSL does.
func opensslFileError(err error) string {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return err.Error()
	}
	text := errno.Error()
	return fmt.Sprintf("error:%08X:system library::%s", 0x80000000|uint32(errno), strings.ToUpper(text[:1])+text[1:])
}

// loadOpenSSLCerts reads what an OpenSSL without settings of its own trusts:
// SSL_CERT_FILE and SSL_CERT_DIR, or the system's usual files. It is also
// where the system's store is on everything but macOS.
func loadOpenSSLCerts() ([]*x509.Certificate, error) {
	var out []*x509.Certificate
	file, dir := os.Getenv("SSL_CERT_FILE"), os.Getenv("SSL_CERT_DIR")
	files := []string{file}
	if file == "" {
		files = []string{"/etc/ssl/certs/ca-certificates.crt", "/etc/pki/tls/certs/ca-bundle.crt",
			"/etc/ssl/ca-bundle.pem", "/etc/pki/tls/cacert.pem", "/etc/ssl/cert.pem"}
	}
	for _, f := range files {
		if data, err := os.ReadFile(f); err == nil {
			out = parseCACerts(data)
			break
		}
	}
	if dir != "" {
		for _, d := range strings.Split(dir, string(os.PathListSeparator)) {
			entries, _ := fs.ReadDir(os.DirFS(d), ".")
			for _, e := range entries {
				if data, err := os.ReadFile(d + "/" + e.Name()); err == nil {
					out = append(out, parseCACerts(data)...)
				}
			}
		}
	}
	return uniqueCerts(out), nil
}

func uniqueCerts(certs []*x509.Certificate) []*x509.Certificate {
	seen := map[string]bool{}
	out := certs[:0:0]
	for _, c := range certs {
		if !seen[string(c.Raw)] {
			seen[string(c.Raw)] = true
			out = append(out, c)
		}
	}
	return out
}

// defaultRoots is the default store of one realm; a worker can have options
// of its own.
type defaultRoots struct {
	mu         sync.Mutex
	useSystem  bool // --use-system-ca
	useOpenSSL bool // --use-openssl-ca
	store      *certStore
	user       []string // from setDefaultCACertificates
}

func (r *defaultRoots) sources() []*certList {
	var out []*certList
	if r.useOpenSSL {
		out = append(out, opensslCerts)
	} else {
		out = append(out, bundledCerts)
		if r.useSystem {
			out = append(out, systemCerts)
		}
	}
	return append(out, extraCerts)
}

func (r *defaultRoots) get() *certStore {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.store == nil {
		var all []*x509.Certificate
		for _, l := range r.sources() {
			all = append(all, l.get().certs...)
		}
		r.store = newCertStore(all)
	}
	return r.store
}

// preload starts reading the sources, so that the first connection need not
// wait for them.
func (r *defaultRoots) preload() {
	debug := false
	for _, s := range strings.Split(os.Getenv("NODE_DEBUG_NATIVE"), ",") {
		debug = debug || strings.EqualFold(s, "crypto")
	}
	if r.useOpenSSL {
		return
	}
	for _, l := range r.sources() {
		name := map[*certList]string{bundledCerts: "bundled", systemCerts: "system", extraCerts: "extra"}[l]
		if l == extraCerts && os.Getenv("NODE_EXTRA_CA_CERTS") == "" {
			continue
		}
		if debug {
			fmt.Fprintf(os.Stderr, "Started loading %s root certificates off-thread\n", name)
		}
		if l == extraCerts {
			continue // a small file; reading it may print a warning
		}
		go l.get()
	}
}

func installRootNatives(b *vm.PlainObject, vmInst *vm.VM) *defaultRoots {
	r := &defaultRoots{}
	list := func(pems []string) vm.Value {
		arr := vm.NewArray()
		for _, s := range pems {
			arr.AsArray().Append(vm.NewString(s))
		}
		return arr
	}
	b.SetOwn("setRootSources", vm.NewNativeFunction(2, false, "setRootSources", func(args []vm.Value) (vm.Value, error) {
		r.useSystem, r.useOpenSSL = argAt(args, 0).IsTruthy(), argAt(args, 1).IsTruthy()
		r.preload()
		return vm.Undefined, nil
	}))
	for name, l := range map[string]*certList{"bundledCerts": bundledCerts, "systemCerts": systemCerts, "extraCerts": extraCerts} {
		b.SetOwn(name, vm.NewNativeFunction(0, false, name, func([]vm.Value) (vm.Value, error) {
			pems := l.get().pems
			if l == bundledCerts { // as they are in Node's source
				trimmed := make([]string, len(pems))
				for i, p := range pems {
					trimmed[i] = strings.TrimSuffix(p, "\n")
				}
				pems = trimmed
			}
			return list(pems), nil
		}))
	}
	b.SetOwn("nodeOptions", vm.NewNativeFunction(0, false, "nodeOptions", func([]vm.Value) (vm.Value, error) {
		return list(NodeOptions), nil
	}))
	b.SetOwn("userCerts", vm.NewNativeFunction(0, false, "userCerts", func([]vm.Value) (vm.Value, error) {
		return list(r.user), nil
	}))
	b.SetOwn("setUserCerts", vm.NewNativeFunction(1, false, "setUserCerts", func(args []vm.Value) (vm.Value, error) {
		arr := argAt(args, 0).AsArray()
		var certs []*x509.Certificate
		for i := 0; i < arr.Length(); i++ {
			data := valueToBytes(vmInst, arr.Get(i))
			for {
				var blk *pem.Block
				blk, data = pem.Decode(data)
				if blk == nil {
					break
				}
				if blk.Type != "CERTIFICATE" && blk.Type != "X509 CERTIFICATE" {
					continue
				}
				c, err := x509.ParseCertificate(blk.Bytes)
				if err != nil {
					return vm.Undefined, osslError(vmInst, "0488000D", "PEM routines", "ASN1 lib")
				}
				certs = append(certs, c)
			}
		}
		if len(certs) == 0 && arr.Length() > 0 {
			return vm.Undefined, &cryptoError{vmInst: vmInst, code: "ERR_CRYPTO_OPERATION_FAILED", msg: "No valid certificates found in the provided array"}
		}
		certs = uniqueCerts(certs)
		store := newCertStore(certs)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.store, r.user = store, nil
		for _, c := range certs {
			r.user = append(r.user, certPEM(c))
		}
		return vm.Undefined, nil
	}))
	return r
}
