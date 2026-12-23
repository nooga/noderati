package host

import (
	"bytes"
	"crypto"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"net"
	"time"
)

// tls_session.go resumes sessions. crypto/tls has tickets only: a client
// keeps the ticket with its own copy of the secrets, and that is what
// getSession() returns, in a format of ours (a buffer from OpenSSL is of no
// use to it, nor ours to OpenSSL). There is no cache but the user's, or
// https.Agent's, as in Node.
//
// The certificates of a resumed session are verified again (VerifyConnection
// runs for those too), so a session does not carry over a verdict.

var (
	sessionMagic = []byte("NRT\x01") // ticket length, ticket, tls.SessionState
	noTicketMark = []byte("NRT\x02") // a session that cannot be resumed
)

func encodeSession(cs *tls.ClientSessionState) ([]byte, error) {
	ticket, state, err := cs.ResumptionState()
	if err != nil {
		return nil, err
	}
	if state == nil {
		return nil, errors.New("tls: the session has no state")
	}
	data, err := state.Bytes()
	if err != nil {
		return nil, err
	}
	out := binary.BigEndian.AppendUint32(bytes.Clone(sessionMagic), uint32(len(ticket)))
	return append(append(out, ticket...), data...), nil
}

// sessionTicket returns the two parts of what encodeSession made.
func sessionTicket(session []byte) (ticket, state []byte, ok bool) {
	rest, ok := bytes.CutPrefix(session, sessionMagic)
	if !ok || len(rest) < 4 {
		return nil, nil, false
	}
	n := binary.BigEndian.Uint32(rest)
	if uint64(n) > uint64(len(rest)-4) {
		return nil, nil, false
	}
	return rest[4 : 4+n], rest[4+n:], true
}

// setSession takes the session to offer; it reports whether it is one.
func (l *tlsLayer) setSession(session []byte) bool {
	if bytes.HasPrefix(session, noTicketMark) {
		return true
	}
	ticket, data, ok := sessionTicket(session)
	if !ok {
		return false
	}
	state, err := tls.ParseSessionState(data)
	if err != nil {
		return false
	}
	cs, err := tls.NewResumptionState(ticket, state)
	if err != nil {
		return false
	}
	l.mu.Lock()
	l.offer, l.session = cs, bytes.Clone(session)
	l.mu.Unlock()
	return true
}

// getSession returns the newest session of the connection: the ticket that
// came last, or the one resumed, or else one that is only good for looking
// at, as OpenSSL's is before a TLS 1.3 server has sent a ticket.
func (l *tlsLayer) getSession() []byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.state == nil || !l.complete {
		return nil
	}
	if l.fresh != nil {
		if b, err := encodeSession(l.fresh); err == nil {
			l.session = b
		}
		l.fresh = nil
	} else if l.session == nil || !l.state.DidResume && l.offer != nil {
		b := make([]byte, 32)
		_, _ = rand.Read(b)
		l.session = append(binary.BigEndian.AppendUint16(bytes.Clone(noTicketMark), l.state.Version), b...)
	}
	l.offer = nil
	return l.session
}

// sessionKeeper is the crypto/tls session cache of one connection.
type sessionKeeper struct{ h *netHandle }

func (k sessionKeeper) Get(string) (*tls.ClientSessionState, bool) {
	l := k.h.tls
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.offer, l.offer != nil
}

// Put is called for every ticket: in TLS 1.2 before the handshake is over,
// in TLS 1.3 when the reader comes across it.
func (k sessionKeeper) Put(_ string, cs *tls.ClientSessionState) {
	if cs == nil {
		return
	}
	h, l := k.h, k.h.tls
	// JS gets to know in turn: after a TLS 1.3 handshake, and before the data
	// that follows the ticket.
	h.schedule(func() {
		ticket, _, _ := cs.ResumptionState()
		l.mu.Lock()
		old, _, ok := sessionTicket(l.session)
		same := ok && bytes.Equal(old, ticket)
		if !same {
			l.fresh = cs
		}
		l.mu.Unlock()
		if same || !l.wantSessions || h.isClosed() {
			return
		}
		if session, err := encodeSession(cs); err == nil {
			h.callJS("onnewsession", wrapBuffer(h.vmInst, session))
		}
	})
}

// RemoteAddr is what crypto/tls files a session under when there is no server
// name; without an address it would not ask sessionKeeper.
func (t *tlsTransport) RemoteAddr() net.Addr {
	if a := t.Conn.RemoteAddr(); a != nil && a.String() != "" {
		return a
	}
	return &net.UnixAddr{Name: "-", Net: "unix"}
}

// opensslSessionTimeout is how long OpenSSL lets a session be resumed.
const opensslSessionTimeout = 2 * time.Hour

// ticketNote is what is added to a ticket. What OpenSSL keeps in a session and
// crypto/tls does not: when the session was made, and the context it is for
// (sessionIdContext), without which a server could be made to accept a client
// that another one has let in. And what tells whether crypto/tls will accept
// it.
type ticketNote struct {
	made      time.Time
	idContext [sha256.Size]byte
	version   uint16
	suite     uint16
	certs     bool // the client had a certificate
}

const (
	ticketNoteMark = "noderati/ticket/1 "
	maxTicketAge   = 7 * 24 * time.Hour // crypto/tls's
)

func (n ticketNote) encode() []byte {
	b := binary.BigEndian.AppendUint64([]byte(ticketNoteMark), uint64(n.made.Unix()))
	b = append(b, n.idContext[:]...)
	b = binary.BigEndian.AppendUint16(b, n.version)
	b = binary.BigEndian.AppendUint16(b, n.suite)
	if n.certs {
		return append(b, 1)
	}
	return append(b, 0)
}

// takeTicketNote removes the note from a session, which gets a new one if it
// goes into a ticket again.
func takeTicketNote(ss *tls.SessionState) (n ticketNote, ok bool) {
	for i, e := range ss.Extra {
		b, found := bytes.CutPrefix(e, []byte(ticketNoteMark))
		if !found || len(b) != 8+len(n.idContext)+5 {
			continue
		}
		ss.Extra = append(ss.Extra[:i:i], ss.Extra[i+1:]...)
		n.made = time.Unix(int64(binary.BigEndian.Uint64(b)), 0)
		b = b[8+copy(n.idContext[:], b[8:]):]
		n.version, n.suite, n.certs = binary.BigEndian.Uint16(b), binary.BigEndian.Uint16(b[2:]), b[4] == 1
		return n, true
	}
	return n, false
}

// tickets sets up the tickets of a server's connection; conf is for that one
// connection. sending is called when a TLS 1.3 ticket is about to be sent.
//
// As in Node a resumed session keeps the ticket it has, and so its age.
// crypto/tls would send a new one every time: in TLS 1.2 the client gets the
// old one again, which sessionKeeper does not take for news, and in TLS 1.3
// tickets are turned off once one is accepted.
func (c *secureCtx) tickets(conf *tls.Config, sending func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	conf.SessionTicketsDisabled = c.options&sslOpNoTicket != 0
	conf.SetSessionTicketKeys([][32]byte{sha256.Sum256(c.ticketKeys[:])})
	idContext, timeout := sha256.Sum256([]byte(c.sessionIDContext)), min(c.sessionTimeout, maxTicketAge)
	var resumed []byte
	conf.WrapSession = func(cs tls.ConnectionState, ss *tls.SessionState) ([]byte, error) {
		if cs.DidResume && resumed != nil {
			return resumed, nil
		}
		if cs.Version == tls.VersionTLS13 {
			sending()
		}
		note := ticketNote{time.Now(), idContext, cs.Version, cs.CipherSuite, len(cs.PeerCertificates) > 0}
		ss.Extra = append(ss.Extra, note.encode())
		return conf.EncryptTicket(cs, ss)
	}
	conf.UnwrapSession = func(ticket []byte, cs tls.ConnectionState) (*tls.SessionState, error) {
		ss, err := conf.DecryptTicket(ticket, cs)
		if err != nil || ss == nil {
			return nil, err
		}
		note, ok := takeTicketNote(ss)
		if !ok || note.idContext != idContext || note.version != cs.Version || time.Since(note.made) >= timeout {
			return nil, nil
		}
		if note.certs && conf.ClientAuth == tls.NoClientCert || !note.certs && conf.ClientAuth == tls.RequireAnyClientCert {
			return nil, nil
		}
		if cs.Version < tls.VersionTLS13 {
			resumed = bytes.Clone(ticket)
			return ss, nil
		}
		if suiteHash13(note.suite) != suiteHash13(cs.CipherSuite) {
			return nil, nil
		}
		conf.SessionTicketsDisabled = true
		return ss, nil
	}
}

func suiteHash13(suite uint16) crypto.Hash {
	if suite == tls.TLS_AES_256_GCM_SHA384 {
		return crypto.SHA384
	}
	return crypto.SHA256
}
