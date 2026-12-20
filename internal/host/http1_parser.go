package host

// http1_parser.go is noderati's HTTP/1.x message parser: the stand-in for
// llhttp behind Node's internalBinding('http_parser'). It is our own code,
// written against llhttp's observable behaviour (the error codes and
// reasons Node's tests and users see, its strictness defaults and its
// lenient flags), not a port of it.
//
// The parser is pull-based so that the JS side (http1_prelude.js, class
// HTTPParser) can run Node's parser callbacks synchronously, in order, and
// react to their results exactly where llhttp would:
//
//	p.feed(buf)            // the bytes of one execute() call
//	for ev := p.next(); ev != h1EvNeedMore; ev = p.next() { ... }
//
// next() runs until it has one event for JS (message begin, a batch of
// header pairs, headers complete, a body slice, message complete, an
// error, or "stop" after an upgrade) and returns it. After
// h1EvHeadersComplete the caller must report the kOnHeadersComplete
// callback's return value through afterHeaders() before calling next()
// again: 1 means "no body", 2 "no body, and the rest is another protocol".
//
// Bytes are never retained across feed() calls except what the parser
// copies into its own token buffers (URL, status text, header names and
// values), so body slices are offsets into the buffer that was fed.

import (
	"bytes"
)

const (
	h1Request  = 1
	h1Response = 2
)

// Lenient flags, as llhttp's llhttp_lenient_flags_t and Node's
// HTTPParser.kLenient* constants.
const (
	h1LenientHeaders                = 1 << 0
	h1LenientChunkedLength          = 1 << 1
	h1LenientKeepAlive              = 1 << 2
	h1LenientTransferEncoding       = 1 << 3
	h1LenientVersion                = 1 << 4
	h1LenientDataAfterClose         = 1 << 5
	h1LenientOptionalLFAfterCR      = 1 << 6
	h1LenientOptionalCRLFAfterChunk = 1 << 7
	h1LenientOptionalCRBeforeLF     = 1 << 8
	h1LenientSpacesAfterChunkSize   = 1 << 9
	h1LenientHeaderValueRelaxed     = 1 << 10
	h1LenientAll                    = 1<<11 - 1
)

// Events returned by next().
const (
	h1EvNeedMore = iota
	h1EvMessageBegin
	h1EvHeaders
	h1EvHeadersComplete
	h1EvBody
	h1EvMessageComplete
	h1EvError
	h1EvStop
)

// h1MaxHeaderFields is Node's kMaxHeaderFieldsCount: header pairs are
// handed to JS in batches of this size before headers complete.
const h1MaxHeaderFields = 32

// h1MaxChunkExtensions is Node's kMaxChunkExtensionsSize.
const h1MaxChunkExtensions = 16 * 1024

// h1AllMethods is llhttp's HTTP_ALL_METHOD_MAP, indexed by method number.
var h1AllMethods = []string{
	"DELETE", "GET", "HEAD", "POST", "PUT", "CONNECT", "OPTIONS", "TRACE",
	"COPY", "LOCK", "MKCOL", "MOVE", "PROPFIND", "PROPPATCH", "SEARCH",
	"UNLOCK", "BIND", "REBIND", "UNBIND", "ACL", "REPORT", "MKACTIVITY",
	"CHECKOUT", "MERGE", "M-SEARCH", "NOTIFY", "SUBSCRIBE", "UNSUBSCRIBE",
	"PATCH", "PURGE", "MKCALENDAR", "LINK", "UNLINK", "SOURCE", "PRI",
	"DESCRIBE", "ANNOUNCE", "SETUP", "PLAY", "PAUSE", "TEARDOWN",
	"GET_PARAMETER", "SET_PARAMETER", "REDIRECT", "RECORD", "FLUSH", "QUERY",
}

// h1HTTPMethods is llhttp's HTTP_METHOD_MAP (Node's `methods`): the
// methods an HTTP request line may carry, in that map's order.
var h1HTTPMethods = func() []string {
	var out []string
	for i, m := range h1AllMethods {
		if i <= 33 || m == "QUERY" {
			out = append(out, m)
		}
	}
	return out
}()

// h1MethodIndex holds every method llhttp knows. The RTSP-only ones
// (DESCRIBE..FLUSH) are refused once the request line turns out to be
// HTTP/x.x, as llhttp does.
var h1MethodIndex = func() map[string]int {
	m := map[string]int{}
	for i, name := range h1AllMethods {
		m[name] = i
	}
	return m
}()

func h1RTSPOnly(method int) bool { return method >= 35 && method <= 45 }

const h1MethodCONNECT = 5
const h1MethodHEAD = 2
const h1MethodPRI = 34

// parser states
const (
	sStart = iota
	sClosed
	sMethod
	sURL
	sReqHTTP
	sReqMajor
	sReqDot
	sReqMinor
	sReqLineCR
	sResHTTP
	sResMajor
	sResDot
	sResMinor
	sResSpace
	sResStatus
	sResStatusEnd
	sResReason
	sResLineLF
	sFieldStart
	sField
	sValueStart
	sValue
	sValueLF
	sValueFoldCheck
	sHeadersLF
	sHeadersDone // waiting for afterHeaders()
	sBodyIdentity
	sBodyEOF
	sChunkSize
	sChunkSizeWS
	sChunkExt
	sChunkSizeLF
	sChunkData
	sChunkDataCR
	sChunkDataLF
	sMessageDone
	sUpgraded
	sPendingError // an error found after the headers callback
	sDead
)

type h1Parser struct {
	typ       int
	lenient   uint32
	maxHeader int

	state int
	data  []byte
	pos   int
	read  int // bytes of the current feed consumed so far, for bytesParsed

	errCode   string
	errReason string

	// current message
	method      int
	methodBuf   []byte
	url         []byte
	status      int
	statusDigit int
	statusMsg   []byte
	major       int
	minor       int
	field       []byte
	value       []byte
	pairs       []string // pending header pairs (name, value, ...)
	nfields     int
	flushed     bool
	headerBytes int
	trailers    bool

	hasCL         bool
	contentLength int64
	hasTE         bool
	chunked       bool
	connClose     bool
	connKeepAlive bool
	connUpgrade   bool
	hasUpgrade    bool
	upgrade       bool
	h09           bool // HTTP/0.9 request line: no headers follow
	keepAlive     bool

	remaining  int64
	chunkExt   int
	chunkDigit bool

	bodyStart, bodyEnd int
	headResult         int
}

func newH1Parser() *h1Parser {
	return &h1Parser{state: sDead}
}

func (p *h1Parser) init(typ int, maxHeader int, lenient uint32) {
	*p = h1Parser{typ: typ, maxHeader: maxHeader, lenient: lenient, state: sStart}
	if p.maxHeader <= 0 {
		p.maxHeader = 16 * 1024
	}
}

func (p *h1Parser) feed(b []byte) {
	p.data = b
	p.pos = 0
}

func (p *h1Parser) fail(code, reason string) int {
	p.errCode = code
	p.errReason = reason
	p.state = sDead
	return h1EvError
}

func (p *h1Parser) has(flag uint32) bool { return p.lenient&flag != 0 }

func (p *h1Parser) resetMessage() {
	p.method = -1
	p.methodBuf = p.methodBuf[:0]
	p.url = p.url[:0]
	p.status = 0
	p.statusDigit = 0
	p.statusMsg = p.statusMsg[:0]
	p.major, p.minor = 0, 0
	p.field = p.field[:0]
	p.value = p.value[:0]
	p.pairs = nil
	p.nfields = 0
	p.flushed = false
	p.headerBytes = 0
	p.trailers = false
	p.hasCL, p.contentLength = false, 0
	p.hasTE, p.chunked = false, false
	p.connClose, p.connKeepAlive, p.connUpgrade, p.hasUpgrade = false, false, false, false
	p.upgrade, p.keepAlive, p.h09 = false, false, false
	p.remaining = 0
	p.chunkExt = 0
	p.headResult = 0
}

// trackHeader counts bytes of the head the way Node's Parser::TrackHeader
// does (URL, status text, header names and values) and reports overflow.
func (p *h1Parser) trackHeader(n int) bool {
	p.headerBytes += n
	return p.headerBytes >= p.maxHeader
}

func h1TokenChar(c byte) bool {
	return int(c) < len(h1TokenTable) && h1TokenTable[c]
}

var h1TokenTable = func() [256]bool {
	var t [256]bool
	for c := 'a'; c <= 'z'; c++ {
		t[c] = true
	}
	for c := 'A'; c <= 'Z'; c++ {
		t[c] = true
	}
	for c := '0'; c <= '9'; c++ {
		t[c] = true
	}
	for _, c := range "!#$%&'*+-.^_`|~" {
		t[c] = true
	}
	return t
}()

// isURLChar: llhttp in strict mode takes printable ASCII in a request
// target, nothing else.
func isURLChar(c byte) bool {
	return c > 0x20 && c < 0x7f
}

func (p *h1Parser) headerValueCharOK(c byte) bool {
	if c == '\t' || (c >= 0x20 && c != 0x7f) {
		return true
	}
	if p.has(h1LenientHeaders) {
		return c != '\r' && c != '\n'
	}
	if p.has(h1LenientHeaderValueRelaxed) {
		return c != 0 && c != '\r' && c != '\n'
	}
	return false
}

func methodPrefixOK(prefix []byte) bool {
	for name := range h1MethodIndex {
		if len(name) >= len(prefix) && name[:len(prefix)] == string(prefix) {
			return true
		}
	}
	return false
}

// next advances until it has one event for the caller.
func (p *h1Parser) next() int {
	for p.pos < len(p.data) || p.state == sHeadersDone || p.state == sMessageDone || p.state == sPendingError {
		switch p.state {
		case sDead:
			// Like llhttp, a parser that failed keeps reporting its error.
			if p.errCode != "" {
				return h1EvError
			}
			return h1EvNeedMore
		case sPendingError:
			return p.fail(p.errCode, p.errReason)
		case sUpgraded:
			return h1EvStop
		case sHeadersDone:
			// afterHeaders() was not called; nothing more to do.
			return h1EvNeedMore
		case sMessageDone:
			return p.completeMessage()
		}
		c := p.data[p.pos]
		switch p.state {
		case sStart:
			if c == '\r' || c == '\n' {
				p.pos++
				continue
			}
			p.resetMessage()
			if p.typ == h1Request {
				p.state = sMethod
			} else {
				p.state = sResHTTP
			}
			return h1EvMessageBegin

		case sClosed:
			if c == '\r' || c == '\n' {
				p.pos++
				continue
			}
			if p.has(h1LenientDataAfterClose) {
				p.state = sStart
				continue
			}
			p.pos++ // llhttp reports the position after the offending byte
			return p.fail("HPE_CLOSED_CONNECTION", "Data after `Connection: close`")

		case sMethod:
			if c == ' ' && len(p.methodBuf) > 0 {
				m, ok := h1MethodIndex[string(p.methodBuf)]
				if !ok {
					return p.fail("HPE_INVALID_METHOD", "Invalid method encountered")
				}
				p.method = m
				p.pos++
				p.state = sURL
				continue
			}
			p.methodBuf = append(p.methodBuf, c)
			if !methodPrefixOK(p.methodBuf) {
				return p.fail("HPE_INVALID_METHOD", "Invalid method encountered")
			}
			p.pos++

		case sURL:
			if c == ' ' {
				p.pos++
				if len(p.url) == 0 {
					continue // llhttp skips extra spaces before the target
				}
				p.state = sReqHTTP
				p.methodBuf = p.methodBuf[:0]
				continue
			}
			if c == '\r' || c == '\n' {
				if len(p.url) == 0 {
					return p.fail("HPE_INVALID_URL", "Unexpected start char in url")
				}
				// "GET /\r\n": an HTTP/0.9 request line, no headers.
				p.major, p.minor = 0, 9
				p.h09 = true
				p.pos++
				if c == '\r' {
					p.state = sResLineLF
					continue
				}
				if ev, ok := p.endOfHead(); ok {
					return ev
				}
				continue
			}
			if !isURLChar(c) {
				return p.fail("HPE_INVALID_URL", "Invalid char in url path")
			}
			start := p.pos
			for p.pos < len(p.data) && p.data[p.pos] != ' ' && p.data[p.pos] != '\r' && p.data[p.pos] != '\n' && isURLChar(p.data[p.pos]) {
				p.pos++
			}
			p.url = append(p.url, p.data[start:p.pos]...)
			if p.trackHeader(p.pos - start) {
				return p.fail("HPE_HEADER_OVERFLOW", "Header overflow")
			}

		case sReqHTTP, sResHTTP:
			// methodBuf doubles as the "HTTP/" matcher.
			const want = "HTTP/"
			i := len(p.methodBuf)
			if c != want[i] {
				return p.fail("HPE_INVALID_CONSTANT", "Expected HTTP/, RTSP/ or ICE/")
			}
			p.methodBuf = append(p.methodBuf, c)
			p.pos++
			if len(p.methodBuf) == len(want) {
				if p.state == sReqHTTP {
					if h1RTSPOnly(p.method) {
						p.pos--
						return p.fail("HPE_INVALID_CONSTANT", "Invalid method for HTTP/x.x request")
					}
					p.state = sReqMajor
				} else {
					p.state = sResMajor
				}
			}

		case sReqMajor, sResMajor:
			if c < '0' || c > '9' {
				return p.fail("HPE_INVALID_VERSION", "Invalid major version")
			}
			p.major = int(c - '0')
			p.pos++
			p.state++ // -> dot

		case sReqDot, sResDot:
			if c != '.' {
				return p.fail("HPE_INVALID_VERSION", "Expected dot")
			}
			p.pos++
			p.state++ // -> minor

		case sReqMinor, sResMinor:
			if c < '0' || c > '9' {
				return p.fail("HPE_INVALID_VERSION", "Invalid minor version")
			}
			p.minor = int(c - '0')
			p.pos++
			if !p.has(h1LenientVersion) && !p.validVersion() {
				return p.fail("HPE_INVALID_VERSION", "Invalid HTTP version")
			}
			if p.state == sReqMinor {
				p.state = sReqLineCR
			} else {
				p.state = sResSpace
			}

		case sReqLineCR:
			if p.method == h1MethodPRI {
				// The HTTP/2 connection preface: llhttp pauses here.
				return p.fail("HPE_PAUSED_H2_UPGRADE", "Pause on PRI/Upgrade")
			}
			if c == '\r' {
				if p.pos+1 < len(p.data) && p.data[p.pos+1] != '\n' && !p.has(h1LenientOptionalLFAfterCR) {
					return p.fail("HPE_LF_EXPECTED", "Expected LF after request line")
				}
				p.pos++
				p.state = sResLineLF // shared "expect LF" state
				continue
			}
			if c == '\n' && p.has(h1LenientOptionalCRBeforeLF) {
				p.pos++
				p.state = sFieldStart
				continue
			}
			return p.fail("HPE_INVALID_VERSION", "Expected CRLF after version")

		case sResSpace:
			if c != ' ' {
				return p.fail("HPE_INVALID_VERSION", "Expected space after version")
			}
			p.pos++
			p.state = sResStatus

		case sResStatus:
			if c < '0' || c > '9' {
				return p.fail("HPE_INVALID_STATUS", "Invalid status code")
			}
			p.status = p.status*10 + int(c-'0')
			p.statusDigit++
			p.pos++
			if p.statusDigit == 3 {
				p.state = sResStatusEnd
			}

		case sResStatusEnd:
			switch c {
			case ' ':
				p.pos++
				p.state = sResReason
			case '\r':
				p.pos++
				p.state = sResLineLF
			case '\n':
				if !p.has(h1LenientOptionalCRBeforeLF) {
					return p.fail("HPE_CR_EXPECTED", "Missing expected CR after response line")
				}
				p.pos++
				p.state = sFieldStart
			default:
				return p.fail("HPE_INVALID_STATUS", "Invalid response status")
			}

		case sResReason:
			if c == '\r' {
				p.pos++
				p.state = sResLineLF
				continue
			}
			if c == '\n' {
				if !p.has(h1LenientOptionalCRBeforeLF) {
					return p.fail("HPE_CR_EXPECTED", "Missing expected CR after response line")
				}
				p.pos++
				p.state = sFieldStart
				continue
			}
			start := p.pos
			for p.pos < len(p.data) && p.data[p.pos] != '\r' && p.data[p.pos] != '\n' {
				p.pos++
			}
			p.statusMsg = append(p.statusMsg, p.data[start:p.pos]...)
			if p.trackHeader(p.pos - start) {
				return p.fail("HPE_HEADER_OVERFLOW", "Header overflow")
			}

		case sResLineLF:
			if c != '\n' {
				if !p.has(h1LenientOptionalLFAfterCR) {
					return p.fail("HPE_LF_EXPECTED", "Expected LF after status line")
				}
			} else {
				p.pos++
			}
			p.state = sFieldStart
			if p.h09 {
				if ev, ok := p.endOfHead(); ok {
					return ev
				}
			}

		case sFieldStart:
			if c == '\r' {
				p.pos++
				p.state = sHeadersLF
				continue
			}
			if c == '\n' {
				if !p.has(h1LenientOptionalCRBeforeLF) {
					return p.fail("HPE_CR_EXPECTED", "Missing expected CR after header")
				}
				p.pos++
				if ev, ok := p.endOfHead(); ok {
					return ev
				}
				continue
			}
			if c == ' ' || c == '\t' {
				return p.fail("HPE_INVALID_HEADER_TOKEN", "Unexpected whitespace after header value")
			}
			p.field = p.field[:0]
			p.value = p.value[:0]
			p.state = sField
			// A new field: flush a full batch first, as Node does.
			if p.nfields == h1MaxHeaderFields {
				p.flushed = true
				p.nfields = 0
				if len(p.pairs) > 0 {
					return h1EvHeaders
				}
			}

		case sField:
			if c == ':' {
				if len(p.field) == 0 {
					return p.fail("HPE_INVALID_HEADER_TOKEN", "Invalid header token")
				}
				p.pos++
				p.state = sValueStart
				continue
			}
			if !h1TokenChar(c) {
				if c == ' ' || c == '\t' {
					return p.fail("HPE_INVALID_HEADER_TOKEN", "Invalid header field char")
				}
				return p.fail("HPE_INVALID_HEADER_TOKEN", "Invalid header token")
			}
			start := p.pos
			for p.pos < len(p.data) && h1TokenChar(p.data[p.pos]) {
				p.pos++
			}
			p.field = append(p.field, p.data[start:p.pos]...)
			if p.trackHeader(p.pos - start) {
				return p.fail("HPE_HEADER_OVERFLOW", "Header overflow")
			}

		case sValueStart:
			if c == ' ' || c == '\t' {
				p.pos++
				continue
			}
			p.state = sValue

		case sValue:
			if c == '\r' {
				p.pos++
				p.state = sValueLF
				continue
			}
			if c == '\n' {
				if !p.has(h1LenientOptionalCRBeforeLF) {
					return p.fail("HPE_CR_EXPECTED", "Missing expected CR after header value")
				}
				p.pos++
				if ev, ok := p.endOfValue(); ok {
					return ev
				}
				continue
			}
			if !p.headerValueCharOK(c) {
				return p.fail("HPE_INVALID_HEADER_TOKEN", "Invalid header value char")
			}
			start := p.pos
			for p.pos < len(p.data) {
				d := p.data[p.pos]
				if d == '\r' || d == '\n' || !p.headerValueCharOK(d) {
					break
				}
				p.pos++
			}
			p.value = append(p.value, p.data[start:p.pos]...)
			if p.trackHeader(p.pos - start) {
				return p.fail("HPE_HEADER_OVERFLOW", "Header overflow")
			}

		case sValueLF:
			if c != '\n' {
				if !p.has(h1LenientOptionalLFAfterCR) {
					return p.fail("HPE_LF_EXPECTED", "Missing expected LF after header value")
				}
			} else {
				p.pos++
			}
			if ev, ok := p.endOfValue(); ok {
				return ev
			}

		case sHeadersLF:
			if c != '\n' {
				if !p.has(h1LenientOptionalLFAfterCR) {
					return p.fail("HPE_STRICT", "Expected LF after headers")
				}
			} else {
				p.pos++
			}
			if ev, ok := p.endOfHead(); ok {
				return ev
			}

		case sBodyIdentity:
			n := int64(len(p.data) - p.pos)
			if n > p.remaining {
				n = p.remaining
			}
			p.bodyStart = p.pos
			p.pos += int(n)
			p.bodyEnd = p.pos
			p.remaining -= n
			if p.remaining == 0 {
				p.state = sMessageDone
			}
			return h1EvBody

		case sBodyEOF:
			p.bodyStart = p.pos
			p.pos = len(p.data)
			p.bodyEnd = p.pos
			return h1EvBody

		case sChunkSize:
			v := h1HexVal(c)
			if v < 0 {
				if !p.chunkDigit {
					return p.fail("HPE_INVALID_CHUNK_SIZE", "Invalid character in chunk size")
				}
				switch {
				case c == ';':
					p.pos++
					p.state = sChunkExt
				case c == '\r':
					p.pos++
					p.state = sChunkSizeLF
				case c == '\n' && p.has(h1LenientOptionalCRBeforeLF):
					p.pos++
					if ev, ok := p.chunkSizeDone(); ok {
						return ev
					}
				case (c == ' ' || c == '\t') && p.has(h1LenientSpacesAfterChunkSize):
					p.pos++
					p.state = sChunkSizeWS
				default:
					return p.fail("HPE_INVALID_CHUNK_SIZE", "Invalid character in chunk size")
				}
				continue
			}
			if p.remaining > (1<<59)/16 {
				return p.fail("HPE_INVALID_CHUNK_SIZE", "Chunk size overflow")
			}
			p.remaining = p.remaining*16 + int64(v)
			p.chunkDigit = true
			p.pos++

		case sChunkSizeWS:
			switch c {
			case ' ', '\t':
				p.pos++
			case ';':
				p.pos++
				p.state = sChunkExt
			case '\r':
				p.pos++
				p.state = sChunkSizeLF
			default:
				return p.fail("HPE_INVALID_CHUNK_SIZE", "Invalid character in chunk size")
			}

		case sChunkExt:
			if c == '\r' {
				p.pos++
				p.state = sChunkSizeLF
				continue
			}
			if c == '\n' {
				if !p.has(h1LenientOptionalCRBeforeLF) {
					return p.fail("HPE_CR_EXPECTED", "Missing expected CR after chunk extension")
				}
				p.pos++
				if ev, ok := p.chunkSizeDone(); ok {
					return ev
				}
				continue
			}
			if c < 0x20 && c != '\t' || c == 0x7f {
				return p.fail("HPE_STRICT", "Invalid character in chunk extensions")
			}
			p.chunkExt++
			p.pos++
			if p.chunkExt > h1MaxChunkExtensions {
				return p.fail("HPE_CHUNK_EXTENSIONS_OVERFLOW", "Chunk extensions overflow")
			}

		case sChunkSizeLF:
			if c != '\n' {
				if !p.has(h1LenientOptionalLFAfterCR) {
					return p.fail("HPE_LF_EXPECTED", "Expected LF after chunk size")
				}
			} else {
				p.pos++
			}
			if ev, ok := p.chunkSizeDone(); ok {
				return ev
			}

		case sChunkData:
			n := int64(len(p.data) - p.pos)
			if n > p.remaining {
				n = p.remaining
			}
			p.bodyStart = p.pos
			p.pos += int(n)
			p.bodyEnd = p.pos
			p.remaining -= n
			if p.remaining == 0 {
				p.state = sChunkDataCR
			}
			return h1EvBody

		case sChunkDataCR:
			if c == '\r' {
				p.pos++
				p.state = sChunkDataLF
				continue
			}
			if c == '\n' && p.has(h1LenientOptionalCRBeforeLF) {
				p.pos++
				p.startChunk()
				continue
			}
			if p.has(h1LenientOptionalCRLFAfterChunk) {
				p.startChunk()
				continue
			}
			return p.fail("HPE_STRICT", "Expected LF after chunk data")

		case sChunkDataLF:
			if c != '\n' {
				if !p.has(h1LenientOptionalLFAfterCR) {
					return p.fail("HPE_LF_EXPECTED", "Expected LF after chunk data")
				}
			} else {
				p.pos++
			}
			p.startChunk()

		default:
			return p.fail("HPE_INTERNAL", "Internal parser state")
		}
	}
	return h1EvNeedMore
}

func (p *h1Parser) startChunk() {
	p.state = sChunkSize
	p.remaining = 0
	p.chunkExt = 0
	p.chunkDigit = false
}

func (p *h1Parser) chunkSizeDone() (int, bool) {
	if p.remaining == 0 {
		// Last chunk: trailer section follows.
		p.trailers = true
		p.state = sFieldStart
		return 0, false
	}
	p.state = sChunkData
	return 0, false
}

func h1HexVal(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

func (p *h1Parser) validVersion() bool {
	switch {
	case p.major == 1 && (p.minor == 0 || p.minor == 1):
		return true
	case p.major == 0 && p.minor == 9:
		return true
	case p.major == 2 && p.minor == 0:
		return true
	}
	return false
}

// endOfValue finishes one header line. It returns an event when the line
// was the one that pushed the pending batch over the limit, or an error.
func (p *h1Parser) endOfValue() (int, bool) {
	// Trim trailing OWS.
	v := p.value
	for len(v) > 0 && (v[len(v)-1] == ' ' || v[len(v)-1] == '\t') {
		v = v[:len(v)-1]
	}
	name := string(p.field)
	value := string(v)
	if !p.trailers {
		if ev, ok := p.semanticHeader(name, value); ok {
			return ev, true
		}
	}
	p.pairs = append(p.pairs, name, value)
	p.nfields++
	p.state = sFieldStart
	return 0, false
}

func asciiLowerEq(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := 0; i < len(a); i++ {
		c := a[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if c != b[i] {
			return false
		}
	}
	return true
}

func (p *h1Parser) semanticHeader(name, value string) (int, bool) {
	switch {
	case asciiLowerEq(name, "content-length"):
		if p.hasCL {
			return p.fail("HPE_UNEXPECTED_CONTENT_LENGTH", "Duplicate Content-Length"), true
		}
		if p.hasTE && !p.has(h1LenientChunkedLength) {
			return p.fail("HPE_INVALID_CONTENT_LENGTH", "Content-Length can't be present with Transfer-Encoding"), true
		}
		if value == "" {
			return p.fail("HPE_INVALID_CONTENT_LENGTH", "Invalid character in Content-Length"), true
		}
		var n int64
		for i := 0; i < len(value); i++ {
			c := value[i]
			if c < '0' || c > '9' {
				return p.fail("HPE_INVALID_CONTENT_LENGTH", "Invalid character in Content-Length"), true
			}
			if n > (1<<62)/10 {
				return p.fail("HPE_INVALID_CONTENT_LENGTH", "Content-Length overflow"), true
			}
			n = n*10 + int64(c-'0')
		}
		p.hasCL = true
		p.contentLength = n
	case asciiLowerEq(name, "transfer-encoding"):
		if p.hasCL && !p.has(h1LenientChunkedLength) {
			return p.fail("HPE_INVALID_TRANSFER_ENCODING", "Transfer-Encoding can't be present with Content-Length"), true
		}
		// A second Transfer-Encoding line after one that ended in chunked
		// puts a coding after chunked.
		if p.chunked && p.typ == h1Request && !p.has(h1LenientTransferEncoding) {
			return p.fail("HPE_INVALID_TRANSFER_ENCODING", "Invalid `Transfer-Encoding` header value"), true
		}
		p.hasTE = true
		// chunked must be the final coding, and appear once.
		toks := splitCommaTokens(value)
		p.chunked = false
		for i, t := range toks {
			if asciiLowerEq(t, "chunked") {
				if i != len(toks)-1 {
					p.chunked = false
					if p.typ == h1Request && !p.has(h1LenientTransferEncoding) {
						return p.fail("HPE_INVALID_TRANSFER_ENCODING", "Invalid `Transfer-Encoding` header value"), true
					}
					continue
				}
				p.chunked = true
			}
		}
		if len(toks) == 0 {
			p.chunked = false
		}
	case asciiLowerEq(name, "connection"):
		for _, t := range splitCommaTokens(value) {
			switch {
			case asciiLowerEq(t, "close"):
				p.connClose = true
			case asciiLowerEq(t, "keep-alive"):
				p.connKeepAlive = true
			case asciiLowerEq(t, "upgrade"):
				p.connUpgrade = true
			}
		}
	case asciiLowerEq(name, "upgrade"):
		p.hasUpgrade = true
	}
	return 0, false
}

func splitCommaTokens(v string) []string {
	var out []string
	for _, part := range bytes.Split([]byte(v), []byte{','}) {
		t := bytes.Trim(part, " \t")
		if len(t) > 0 {
			out = append(out, string(t))
		}
	}
	return out
}

// endOfHead runs at the blank line ending a head or a trailer section.
func (p *h1Parser) endOfHead() (int, bool) {
	if p.trailers {
		p.state = sMessageDone
		if len(p.pairs) > 0 {
			return h1EvHeaders, true
		}
		return p.completeMessage(), true
	}
	if p.typ == h1Request {
		p.upgrade = (p.hasUpgrade && p.connUpgrade) || p.method == h1MethodCONNECT
	} else {
		p.upgrade = p.status == 101
	}
	p.keepAlive = p.shouldKeepAlive(false)
	p.state = sHeadersDone
	return h1EvHeadersComplete, true
}

// needsEOF is llhttp_message_needs_eof.
func (p *h1Parser) needsEOF(skipBody bool) bool {
	if p.typ == h1Request {
		return false
	}
	if p.status/100 == 1 || p.status == 204 || p.status == 304 || skipBody {
		return false
	}
	if (p.hasTE && p.chunked) || p.hasCL {
		return false
	}
	return true
}

// shouldKeepAlive is llhttp_should_keep_alive.
func (p *h1Parser) shouldKeepAlive(skipBody bool) bool {
	if p.major > 0 && p.minor > 0 {
		if p.connClose {
			return false
		}
	} else if !p.connKeepAlive {
		return false
	}
	return !p.needsEOF(skipBody)
}

// afterHeaders applies the kOnHeadersComplete result and sets up the body.
func (p *h1Parser) afterHeaders(ret int) {
	if p.state != sHeadersDone {
		return
	}
	skip := ret == 1 || ret == 2
	if ret == 2 {
		p.upgrade = true
	}
	p.keepAlive = p.shouldKeepAlive(skip)
	// As llhttp__after_headers_complete. An upgrade request that has a
	// body keeps its upgrade flag: the body is parsed and parsing stops
	// after it.
	hasBody := (p.hasTE && p.chunked) || p.contentLength > 0
	if (p.upgrade && (p.method == h1MethodCONNECT || skip || !hasBody)) ||
		(p.typ == h1Response && p.status == 101) {
		p.upgrade = true
		p.state = sMessageDone
		return
	}
	switch {
	case p.typ == h1Response && (p.status/100 == 1 || p.status == 204 || p.status == 304):
		p.state = sMessageDone // never a body, whatever the headers say
	case skip:
		p.state = sMessageDone
	case p.hasTE && p.chunked:
		p.startChunk()
	case p.hasTE:
		if p.typ == h1Request && !p.has(h1LenientChunkedLength) && !p.has(h1LenientTransferEncoding) {
			// Reported after the headers callback, as llhttp does.
			p.errCode = "HPE_INVALID_TRANSFER_ENCODING"
			p.errReason = "Request has invalid `Transfer-Encoding`"
			p.state = sPendingError
			return
		}
		p.state = sBodyEOF
	case !p.hasCL:
		if p.needsEOF(skip) {
			p.state = sBodyEOF
		} else {
			p.state = sMessageDone
		}
	case p.contentLength == 0:
		p.state = sMessageDone
	default:
		p.remaining = p.contentLength
		p.state = sBodyIdentity
	}
}

// completeMessage ends the current message and picks the next state.
func (p *h1Parser) completeMessage() int {
	switch {
	case p.upgrade:
		p.state = sUpgraded
	case p.keepAlive || p.has(h1LenientKeepAlive):
		p.state = sStart
	default:
		p.state = sClosed
	}
	return h1EvMessageComplete
}

// finish is llhttp_finish: called at EOF. It reports whether a message
// completes now (body read to EOF) or an error code/reason.
func (p *h1Parser) finish() (complete bool, code, reason string) {
	switch p.state {
	case sStart, sClosed, sDead, sUpgraded:
		return false, "", ""
	case sBodyEOF:
		p.state = sClosed
		return true, "", ""
	}
	p.state = sDead
	return false, "HPE_INVALID_EOF_STATE", "Invalid EOF state"
}

// messageInProgress reports whether a message has begun and not ended.
func (p *h1Parser) messageInProgress() bool {
	switch p.state {
	case sStart, sClosed, sDead, sUpgraded:
		return false
	}
	return true
}

// takePairs hands the pending header pairs to the caller.
func (p *h1Parser) takePairs() []string {
	out := p.pairs
	p.pairs = nil
	return out
}
