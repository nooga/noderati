package host

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nooga/paserati/pkg/vm"
)

// tls_layer.go is what TLSWrap is to Node: a handle that speaks TLS over the
// handle below it (a TCP or pipe socket, a JS stream, or another TLS layer).
// The layer below keeps its own handle and JS socket; it only gives its conn
// away. JS starts the handshake with start(options) and hears of its end
// through
//
//	handle.onhandshakedone()
//	handle.onerror(err)          - a TLS error, during or after it
//	handle.onread(null)          - the peer hung up, during or after it
//	handle.onread(undefined, e)  - the socket failed
//
// The chain of the peer's certificate is verified in VerifyConnection but,
// as with OpenSSL's SSL_get_verify_result, the result is only recorded: JS
// decides from rejectUnauthorized what comes of it, in onServerSocketSecure
// and onConnectSecure. A TLS 1.3 client that is going to refuse the server
// does so before it sends its certificate and Finished, as in Node (see
// clientGate).
type tlsLayer struct {
	parent   *netHandle
	isServer bool
	ctx      *secureCtx
	sni      *secureCtx // the context chosen for the client's server name

	mu         sync.Mutex
	state      *tls.ConnectionState // set once the peer is known
	complete   bool                 // the handshake is over
	verifyCode string
	verifyMsg  string
	servername string
	local      *x509.Certificate       // the one shown to the client
	session    []byte                  // what getSession() returned last, or was given
	offer      *tls.ClientSessionState // the session to resume
	fresh      *tls.ClientSessionState // the newest ticket, if not yet in session
	deadline   *time.Timer             // for the handshake

	wantSessions bool // JS listens for new sessions (VM thread only)
}

// setHandshakeTimeout calls onhandshaketimeout after d, or never if d is 0.
// (A JS timer would leave a goroutine behind until its time is up, which is
// two minutes by default, for every connection.)
func (h *netHandle) setHandshakeTimeout(d time.Duration) {
	l := h.tls
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.deadline != nil {
		l.deadline.Stop()
		l.deadline = nil
	}
	if d > 0 {
		l.deadline = time.AfterFunc(d, func() {
			h.schedule(func() {
				if !h.isClosed() && !l.isComplete() {
					h.callJS("onhandshaketimeout")
				}
			})
		})
	}
}

func (l *tlsLayer) current() *tls.ConnectionState {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.state
}

func (l *tlsLayer) isComplete() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.complete
}

// tlsTransport is the conn under a tls.Conn. It replays what the layer below
// had read already, and can be muted, after which nothing more is sent.
//
// During the handshake it holds back what is written until crypto/tls reads
// or the handshake is over. crypto/tls sends its alert before it returns the
// error, and a peer in this same process could then hear of the failure
// first; in Node this side always does.
type tlsTransport struct {
	net.Conn
	holding bool
	held    []byte
	late    []byte // goes out when the handshake is over, or before what follows it
	ticket  bool   // the last record of held is a TLS 1.3 session ticket
	prefix  []byte
	readErr error // follows prefix
	muted   atomic.Bool
	greeted bool // a ClientHello came in
}

// release sends what was held back; from now on nothing is.
func (t *tlsTransport) release() error {
	t.holding = false
	if len(t.held) == 0 {
		t.held, t.late = t.late, nil
	}
	return t.flush()
}

func (t *tlsTransport) flush() error {
	b := t.held
	t.held = nil
	if len(b) > 0 && len(t.late) > 0 {
		b, t.late = append(t.late, b...), nil
	}
	if t.ticket && t.holding {
		// crypto/tls sends it with its Finished. OpenSSL waits for the
		// client's, so there the client gets its session after the server
		// has accepted it.
		n := lastRecord(b)
		b, t.late = b[:n], bytes.Clone(b[n:])
	}
	t.ticket = false
	if len(b) == 0 {
		return nil
	}
	_, err := t.Conn.Write(b)
	return err
}

// lastRecord returns where the last TLS record of b starts.
func lastRecord(b []byte) int {
	for start := 0; ; {
		if len(b)-start < 5 {
			return len(b)
		}
		next := start + 5 + int(b[start+3])<<8 + int(b[start+4])
		if next >= len(b) {
			return start
		}
		start = next
	}
}

func (t *tlsTransport) Read(p []byte) (int, error) {
	if t.holding {
		if err := t.flush(); err != nil {
			return 0, err
		}
	}
	if len(t.prefix) > 0 {
		n := copy(p, t.prefix)
		t.prefix = t.prefix[n:]
		return n, nil
	}
	if t.readErr != nil {
		return 0, t.readErr
	}
	return t.Conn.Read(p)
}

func (t *tlsTransport) Write(p []byte) (int, error) {
	if t.muted.Load() {
		return 0, net.ErrClosed
	}
	if t.holding {
		t.held = append(t.held, p...)
		return len(p), nil
	}
	return t.Conn.Write(p)
}

// alert sends a fatal alert of our choosing during the handshake and mutes
// the transport, so that crypto/tls cannot send its own.
func (t *tlsTransport) alert(code byte) {
	if !t.muted.Load() {
		_, _ = t.Write([]byte{21, 3, 3, 0, 2, 2, code})
		t.muted.Store(true)
	}
}

// explain returns what the peer said, or how it hung up, if the handshake
// failed because it no longer listens: crypto/tls stops at the failed write.
func (t *tlsTransport) explain(err error, isServer bool) error {
	var op *net.OpError
	if isServer && !t.greeted && errors.As(err, &op) && op.Op == "remote error" {
		return errUnexpectedMessage // an alert instead of a ClientHello
	}
	if !errors.As(err, &op) || op.Op != "write" {
		return err
	}
	var b [7]byte
	_ = t.Conn.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	n, rerr := io.ReadFull(t, b[:])
	if n == len(b) && b[0] == 21 && b[3] == 0 && b[4] == 2 {
		return tlsAlertError(b[6])
	}
	if n == 0 && rerr != nil && !isTimeoutErr(rerr) {
		return rerr
	}
	return err
}

// drain reads what has arrived: closing a socket with unread input resets
// the connection, and the peer may lose the alert that tells it why.
func (t *tlsTransport) drain() {
	sc, ok := t.Conn.(syscall.Conn)
	if !ok {
		return
	}
	raw, err := sc.SyscallConn()
	if err != nil {
		return
	}
	_ = t.Conn.SetReadDeadline(time.Time{})
	buf := make([]byte, 16<<10)
	_ = raw.Read(func(fd uintptr) bool {
		for i := 0; i < 16; i++ {
			if n, err := readFD(fd, buf); n <= 0 || err != nil {
				break
			}
		}
		return true // never wait
	})
}

// tlsStart is what start(options) was called with.
type tlsStart struct {
	conf         *tls.Config
	requestCert  bool
	rejectUnauth bool
	checkHost    string // the name to check with the default checkServerIdentity
	gate         bool   // ask JS (onverify) before a TLS 1.3 client answers
	hello        bool   // ask JS (onclienthello) about the ClientHello
	refuse       bool   // a TLS 1.2 server is not to answer a bad client
	prefix       []byte
	unusable     error // why the context cannot make a connection
}

var (
	errClientRefused = errors.New("noderati: the client refuses the server")
	errServerRefused = errors.New("noderati: the server refuses the client")
)

func (h *netHandle) startTLS(o *vm.PlainObject) {
	l := h.tls
	s := h.tlsConfig(o)
	h.mu.Lock()
	if h.started || h.closed || l.parent == nil {
		h.mu.Unlock()
		return
	}
	h.active = true
	h.updateOpLocked()
	h.startLoopsLocked()
	h.mu.Unlock()
	go h.handshake(s)
}

func (h *netHandle) handshake(s *tlsStart) {
	l := h.tls
	transport, err := l.parent.awaitTaken()
	if err != nil {
		h.handshakeFailed(err)
		return
	}
	transport.prefix = append(s.prefix, transport.prefix...)
	transport.holding = true
	if s.unusable != nil && !l.isServer {
		transport.alert(70)
		_ = transport.release()
		h.handshakeFailed(s.unusable)
		return
	}
	var tc *tls.Conn
	if l.isServer {
		h.serverHooks(s, transport)
		tc = tls.Server(transport, s.conf)
	} else {
		h.clientHooks(s, transport)
		tc = tls.Client(transport, s.conf)
	}
	h.mu.Lock()
	h.conn = tc
	h.mu.Unlock()
	if err := tc.HandshakeContext(context.Background()); err != nil {
		err = transport.explain(err, l.isServer)
		if h.js != nil {
			_ = transport.release() // needs the VM thread
			h.handshakeFailed(err)
			return
		}
		transport.drain()
		sent := make(chan struct{})
		h.reportHandshakeError(err, sent)
		_ = transport.release()
		close(sent)
		h.handshakeOver(err)
		return
	}
	cs := tc.ConnectionState()
	l.mu.Lock()
	l.state = &cs
	l.complete = true
	if l.isServer {
		l.servername = cs.ServerName
	}
	l.mu.Unlock()
	// JS hears of the handshake before it gets any data.
	h.mu.Lock()
	h.schedule(func() {
		if !h.isClosed() {
			h.callJS("onhandshakedone")
		}
	})
	h.mu.Unlock()
	_ = transport.release() // a failure shows in the next read or write
	h.mu.Lock()
	h.ready = true
	h.updateOpLocked()
	h.mu.Unlock()
	h.cond.Broadcast()
}

func (h *netHandle) handshakeFailed(err error) {
	h.reportHandshakeError(err, nil)
	h.handshakeOver(err)
}

// reportHandshakeError tells JS, once sent is closed: JS closes the socket.
func (h *netHandle) reportHandshakeError(err error, sent <-chan struct{}) {
	var report func()
	switch {
	case errors.Is(err, errClientRefused):
		// JS knows
	case errors.Is(err, errServerRefused):
		// JS looks at the verdict and hangs up, as for a TLS 1.3 client.
		report = func() { h.callJS("onhandshakedone") }
	default:
		report = h.endOfRead(err)
	}
	if report != nil {
		h.schedule(func() {
			if sent != nil {
				<-sent
			}
			if !h.isClosed() {
				report()
			}
		})
	}
}

func (h *netHandle) handshakeOver(err error) {
	h.mu.Lock()
	h.failed = true
	h.failedQuietly = errors.Is(err, net.ErrClosed) || errors.Is(err, errClientRefused)
	h.inputEndedLocked()
	h.updateOpLocked()
	h.mu.Unlock()
	h.cond.Broadcast()
}

// trust returns the store the peer is verified against.
func (l *tlsLayer) trust() *certStore {
	l.mu.Lock()
	ctx := l.sni
	l.mu.Unlock()
	if ctx == nil {
		ctx = l.ctx
	}
	store, _ := ctx.trust()
	return store
}

// certificate returns this side's own: the one in use, or before that is
// known the context's first.
func (l *tlsLayer) certificate() *x509.Certificate {
	l.mu.Lock()
	local := l.local
	l.mu.Unlock()
	if local != nil || l.ctx == nil {
		return local
	}
	if certs := l.ctx.certificates(); len(certs) > 0 {
		return certs[0].Leaf
	}
	return nil
}

// watchCertificate notes which certificate a server shows. The choice is
// crypto/tls's own.
func (l *tlsLayer) watchCertificate(conf *tls.Config) {
	certs := conf.Certificates
	conf.Certificates = nil
	conf.GetCertificate = func(hello *tls.ClientHelloInfo) (*tls.Certificate, error) {
		pick := &certs[0]
		for i := range certs {
			if hello.SupportsCertificate(&certs[i]) == nil {
				pick = &certs[i]
				break
			}
		}
		l.mu.Lock()
		l.local = pick.Leaf
		l.mu.Unlock()
		return pick, nil
	}
}

// record keeps what is known of the peer, with the verdict on its chain.
func (l *tlsLayer) record(cs tls.ConnectionState, requestCert bool) {
	var code, msg string
	if !l.isServer || len(cs.PeerCertificates) > 0 {
		_, level := l.ctx.trust()
		store := l.trust()
		code, msg = verifyChain(cs.PeerCertificates, store, l.isServer, level)
	} else if requestCert {
		code, msg = "UNABLE_TO_GET_ISSUER_CERT", "unable to get issuer certificate"
	}
	l.mu.Lock()
	l.state = &cs
	l.verifyCode, l.verifyMsg = code, msg
	l.mu.Unlock()
}

func (h *netHandle) serverHooks(s *tlsStart, transport *tlsTransport) {
	l := h.tls
	conf := s.conf
	conf.VerifyConnection = func(cs tls.ConnectionState) error {
		l.record(cs, s.requestCert)
		if s.refuse && l.verifyCode != "" && cs.Version < tls.VersionTLS13 {
			// In TLS 1.2 the server's Finished comes last, and would tell
			// the client that it was accepted.
			transport.muted.Store(true)
			transport.held, transport.late = nil, nil
			return errServerRefused
		}
		return nil
	}
	conf.GetConfigForClient = func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
		l.mu.Lock()
		l.servername = hello.ServerName
		l.mu.Unlock()
		transport.greeted = true
		switch s.unusable {
		case nil:
		case errNoCiphers:
			transport.alert(40)
			return nil, errNoSharedCipher
		default:
			transport.alert(70)
			return nil, s.unusable
		}
		c := conf
		if s.hello {
			ctx, err := h.askClientHello(hello)
			if err != nil {
				transport.muted.Store(true) // JS hung up, without an alert
				return nil, err
			}
			if ctx != nil {
				c = conf.Clone()
				c.GetConfigForClient = nil
				ctx.identify(c)
				l.mu.Lock()
				l.sni = ctx
				l.mu.Unlock()
			}
		}
		if len(c.Certificates) == 0 {
			// crypto/tls would answer unrecognized_name.
			transport.alert(40)
			for _, v := range hello.SupportedVersions {
				if v == tls.VersionTLS13 && (c.MaxVersion == 0 || c.MaxVersion >= v) {
					return nil, errNoSigAlg
				}
			}
			return nil, errNoSharedCipher
		}
		suites, err := l.ctx.pickSuite(c, hello)
		if err != nil {
			transport.alert(40)
			return nil, err
		}
		if c == conf {
			c = conf.Clone()
			c.GetConfigForClient = nil
		}
		c.CipherSuites = suites
		l.watchCertificate(c)
		l.ctx.tickets(c, func() { transport.ticket = true })
		return c, nil
	}
}

func (h *netHandle) clientHooks(s *tlsStart, transport *tlsTransport) {
	l := h.tls
	conf := s.conf
	gate := &clientGate{h: h, s: s, transport: transport}
	conf.ClientSessionCache = sessionKeeper{h}
	conf.VerifyConnection = func(cs tls.ConnectionState) error {
		l.record(cs, true)
		if cs.DidResume && cs.Version < tls.VersionTLS13 && s.rejectUnauth {
			// Here the client's Finished is the last.
			return gate.pass()
		}
		return nil
	}
	if s.rejectUnauth {
		conf.KeyLogWriter = gate
	}
}

// clientGate stops a TLS 1.3 client that is going to refuse the server
// before it has sent its certificate and Finished, so that the server never
// sees the connection succeed. crypto/tls has no hook for that moment, but
// it logs its application secrets then: after it has checked the server's
// signature and Finished (VerifyConnection runs before that), and before it
// answers. The secrets themselves are not looked at.
type clientGate struct {
	h         *netHandle
	s         *tlsStart
	transport *tlsTransport
}

func (g *clientGate) Write(line []byte) (int, error) {
	const label = "SERVER_TRAFFIC_SECRET_0 "
	if len(line) < len(label) || string(line[:len(label)]) != label {
		return len(line), nil
	}
	if err := g.pass(); err != nil {
		return 0, err
	}
	return len(line), nil
}

// pass returns nil if the client accepts the server.
func (g *clientGate) pass() error {
	l := g.h.tls
	l.mu.Lock()
	refuse := l.verifyCode != ""
	cs := l.state
	l.mu.Unlock()
	if !refuse && g.s.checkHost != "" && cs != nil && !cs.DidResume && len(cs.PeerCertificates) > 0 {
		leaf := cs.PeerCertificates[0]
		refuse = leaf.VerifyHostname(g.s.checkHost) != nil && !legacyCNMatch(leaf, g.s.checkHost)
	}
	if !refuse && !g.s.gate {
		return nil
	}
	// JS finds the error, and gives it to the user.
	refused, ok := g.h.askJS("onverify", func(v vm.Value) any { return v.IsTruthy() })
	if ok && refused == false {
		return nil
	}
	g.transport.muted.Store(true)
	g.transport.held = nil
	return errClientRefused
}

// askJS calls handle[name](...args, done) on the VM thread from the handshake
// goroutine and waits for done(value), converted there by conv. It reports
// false if the handle was closed first.
func (h *netHandle) askJS(name string, conv func(vm.Value) any, args ...func() vm.Value) (any, bool) {
	ch := make(chan any, 1)
	answer := func(v vm.Value) {
		select {
		case ch <- conv(v):
		default:
		}
	}
	h.schedule(func() {
		if h.isClosed() {
			return
		}
		argv := make([]vm.Value, 0, len(args)+1)
		for _, a := range args {
			argv = append(argv, a())
		}
		argv = append(argv, vm.NewNativeFunction(1, false, "done", func(args []vm.Value) (vm.Value, error) {
			answer(argAt(args, 0))
			return vm.Undefined, nil
		}))
		h.callJS(name, argv...)
	})
	if h.js != nil {
		h.js.setAsking(true)
		defer h.js.setAsking(false)
	}
	select {
	case v := <-ch:
		return v, true
	case <-h.gone:
		return nil, false
	}
}

// askClientHello runs the JS SNICallback and waits for its context.
func (h *netHandle) askClientHello(hello *tls.ClientHelloInfo) (*secureCtx, error) {
	name := hello.ServerName
	v, ok := h.askJS("onclienthello", func(v vm.Value) any { return secureCtxFromValue(v) },
		func() vm.Value { return vm.NewString(name) })
	if !ok {
		return nil, net.ErrClosed
	}
	return v.(*secureCtx), nil
}

func (h *netHandle) tlsConfig(o *vm.PlainObject) *tlsStart {
	l := h.tls
	if v, ok := o.GetOwn("secureContext"); ok {
		l.ctx = secureCtxFromValue(v)
	}
	if l.ctx == nil {
		l.ctx = &secureCtx{store: newCertStore(nil), secLevel: defaultSecLevel, sessionTimeout: opensslSessionTimeout}
	}
	s := &tlsStart{
		conf:         &tls.Config{},
		requestCert:  getBoolOpt(o, "requestCert", false),
		rejectUnauth: getBoolOpt(o, "rejectUnauthorized", true),
		checkHost:    getStrOpt(o, "checkHost", ""),
		gate:         getBoolOpt(o, "gate", false),
		hello:        getBoolOpt(o, "hello", false),
		refuse:       getBoolOpt(o, "refuse", false),
	}
	if v, ok := o.GetOwn("prefix"); ok && v.AsTypedArray() != nil {
		s.prefix = append([]byte(nil), valueToBytes(h.vmInst, v)...)
	}
	s.unusable = l.ctx.configure(s.conf)
	if alpn := stringArrayOpt(o, "ALPNProtocols"); len(alpn) > 0 {
		s.conf.NextProtos = alpn
	}
	if l.isServer {
		if s.requestCert {
			s.conf.ClientAuth = tls.RequestClientCert
			if s.rejectUnauth {
				s.conf.ClientAuth = tls.RequireAnyClientCert
			}
		}
		return s
	}
	// The chain is verified in VerifyConnection, the name in clientGate and
	// in JS.
	s.conf.InsecureSkipVerify = true
	if name := getStrOpt(o, "servername", ""); name != "" && isIPString(name) == 0 {
		s.conf.ServerName = name
		l.servername = name
	}
	return s
}

// newTLSHandle makes a TLS layer; setParent puts it on another handle.
func newTLSHandle(vmInst *vm.VM, isServer bool) *netHandle {
	h := newNetHandle(vmInst)
	h.tls = &tlsLayer{isServer: isServer}
	installTLSHandleMethods(h)
	return h
}

func installTLSHandleMethods(h *netHandle) {
	vmInst, l := h.vmInst, h.tls
	fn := func(name string, arity int, f func(args []vm.Value) (vm.Value, error)) {
		h.obj.SetOwn(name, vm.NewNativeFunction(arity, true, name, f))
	}
	fn("setParent", 1, func(args []vm.Value) (vm.Value, error) {
		p := netHandleFromValue(argAt(args, 0))
		if p == nil {
			return vm.Undefined, errors.New("setParent: not a stream handle")
		}
		h.mu.Lock()
		l.parent = p
		h.js = p.socket().js
		h.mu.Unlock()
		if h.js != nil {
			h.js.addUser(h)
		}
		p.takeOver(h)
		return vm.Undefined, nil
	})
	fn("setHandshakeTimeout", 1, func(args []vm.Value) (vm.Value, error) {
		h.setHandshakeTimeout(time.Duration(argAt(args, 0).ToFloat() * float64(time.Millisecond)))
		return vm.Undefined, nil
	})
	fn("start", 1, func(args []vm.Value) (vm.Value, error) {
		if v := argAt(args, 0); v.Type() == vm.TypeObject {
			h.startTLS(v.AsPlainObject())
		}
		return vm.Undefined, nil
	})
	fn("queuedBytes", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.NumberValue(float64(h.queuedBytes.Load())), nil
	})
	fn("getProtocol", 0, func(_ []vm.Value) (vm.Value, error) {
		cs := l.current()
		if cs == nil {
			return vm.Null, nil
		}
		return vm.NewString(tlsVersionName(cs.Version)), nil
	})
	fn("getCipher", 0, func(_ []vm.Value) (vm.Value, error) {
		cs := l.current()
		if cs == nil {
			return vm.Undefined, nil
		}
		std := tls.CipherSuiteName(cs.CipherSuite)
		o := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
		o.SetOwn("name", vm.NewString(goToOpenSSLCipher(std)))
		o.SetOwn("standardName", vm.NewString(std))
		ver := "TLSv1.3" // the first version to have the suite
		for _, suite := range opensslCiphers() {
			if suite.id == cs.CipherSuite {
				ver = suite.version
			}
		}
		if ver == "TLSv1" {
			ver = "TLSv1.0"
		}
		o.SetOwn("version", vm.NewString(ver))
		return vm.NewValueFromPlainObject(o), nil
	})
	fn("getALPNNegotiatedProtocol", 0, func(_ []vm.Value) (vm.Value, error) {
		if cs := l.current(); cs != nil && cs.NegotiatedProtocol != "" {
			return vm.NewString(cs.NegotiatedProtocol), nil
		}
		return vm.False, nil
	})
	fn("getServername", 0, func(_ []vm.Value) (vm.Value, error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if l.servername == "" {
			return vm.False, nil
		}
		return vm.NewString(l.servername), nil
	})
	fn("verifyError", 0, func(_ []vm.Value) (vm.Value, error) {
		l.mu.Lock()
		info := &netErrorInfo{code: l.verifyCode, message: l.verifyMsg}
		l.mu.Unlock()
		if info.code == "" {
			return vm.Null, nil
		}
		return info.toValue(vmInst), nil
	})
	fn("isSessionReused", 0, func(_ []vm.Value) (vm.Value, error) {
		cs := l.current()
		return vm.BooleanValue(cs != nil && cs.DidResume), nil
	})
	fn("setSession", 1, func(args []vm.Value) (vm.Value, error) {
		if !l.isServer {
			l.setSession(valueToBytes(vmInst, argAt(args, 0)))
		}
		return vm.Undefined, nil
	})
	fn("enableSessionCallbacks", 0, func(_ []vm.Value) (vm.Value, error) {
		l.wantSessions = true
		return vm.Undefined, nil
	})
	fn("getSession", 0, func(_ []vm.Value) (vm.Value, error) {
		if b := l.getSession(); b != nil {
			return wrapBuffer(vmInst, b), nil
		}
		return vm.Undefined, nil
	})
	fn("getTLSTicket", 0, func(_ []vm.Value) (vm.Value, error) {
		if ticket, _, ok := sessionTicket(l.getSession()); ok {
			return wrapBuffer(vmInst, ticket), nil
		}
		return vm.Undefined, nil
	})
	fn("getPeerCertificate", 1, func(args []vm.Value) (vm.Value, error) {
		cs := l.current()
		if cs == nil || len(cs.PeerCertificates) == 0 {
			return vm.Null, nil
		}
		if !argAt(args, 0).IsTruthy() {
			return certToValue(vmInst, cs.PeerCertificates[0]), nil
		}
		return certChainToValue(vmInst, cs.PeerCertificates, l.trust()), nil
	})
	fn("getCertificate", 0, func(_ []vm.Value) (vm.Value, error) {
		if c := l.certificate(); c != nil {
			return certToValue(vmInst, c), nil
		}
		return vm.Null, nil
	})
	// These two return the DER of a certificate and of what follows it.
	ders := func(certs []*x509.Certificate) vm.Value {
		arr := vm.NewArray()
		for _, c := range certs {
			arr.AsArray().Append(wrapBuffer(vmInst, c.Raw))
		}
		return arr
	}
	fn("getX509", 0, func(_ []vm.Value) (vm.Value, error) {
		if c := l.certificate(); c != nil {
			return ders([]*x509.Certificate{c}), nil
		}
		return vm.Undefined, nil
	})
	fn("getPeerX509", 0, func(_ []vm.Value) (vm.Value, error) {
		cs := l.current()
		if cs == nil || len(cs.PeerCertificates) == 0 {
			return vm.Undefined, nil
		}
		return ders(cs.PeerCertificates), nil
	})
	fn("exportKeyingMaterial", 3, func(args []vm.Value) (vm.Value, error) {
		if !l.isComplete() {
			return vm.Undefined, nil
		}
		var context []byte
		if c := argAt(args, 2); !c.IsUndefined() {
			context = valueToBytes(vmInst, c)
			if context == nil {
				context = []byte{}
			}
		}
		b, err := l.current().ExportKeyingMaterial(argAt(args, 1).ToString(), context, int(argAt(args, 0).ToFloat()))
		if err != nil {
			return vm.Undefined, err
		}
		return wrapBuffer(vmInst, b), nil
	})
}
