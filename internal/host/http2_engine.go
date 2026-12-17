package host

// http2_engine.go is a frame-level HTTP/2 protocol engine: noderati's
// stand-in for the nghttp2 library that Node's src/node_http2.cc wraps.
// It owns framing, HPACK (golang.org/x/net/http2/hpack), SETTINGS/PING
// bookkeeping, stream states and both directions of flow control, and
// nothing else: it never touches a socket. Bytes come in through
// receive() and leave through the session's flush hook, so a session can
// ride on any Duplex the JS side hands it (net.Socket, tls.TLSSocket, a
// user-supplied stream), exactly as Node's JSStreamSocket path allows.
//
// http2_binding.go exposes it to JS in the shape of Node's
// internalBinding('http2'), and http2.js is a port of Node's
// lib/internal/http2/{core,compat,util}.js on top of that.
//
// Everything here runs on the VM thread (it is only ever entered from a
// native method called by JS), so there is no locking. Callbacks into JS
// can re-enter the engine; the code below never holds iteration state
// across a callback.

import (
	"bytes"
	"encoding/binary"
	"errors"
	"strings"
	"time"

	"golang.org/x/net/http2/hpack"
)

const (
	h2SessionServer = 0
	h2SessionClient = 1

	h2FrameData         = 0x0
	h2FrameHeaders      = 0x1
	h2FramePriority     = 0x2
	h2FrameRSTStream    = 0x3
	h2FrameSettings     = 0x4
	h2FramePushPromise  = 0x5
	h2FramePing         = 0x6
	h2FrameGoAway       = 0x7
	h2FrameWindowUpdate = 0x8
	h2FrameContinuation = 0x9
	h2FrameAltSvc       = 0xa
	h2FrameOrigin       = 0xc

	h2FlagEndStream  = 0x1
	h2FlagAck        = 0x1
	h2FlagEndHeaders = 0x4
	h2FlagPadded     = 0x8
	h2FlagPriority   = 0x20

	h2NoError            = 0
	h2ProtocolError      = 1
	h2InternalError      = 2
	h2FlowControlError   = 3
	h2SettingsTimeout    = 4
	h2StreamClosedErr    = 5
	h2FrameSizeError     = 6
	h2RefusedStream      = 7
	h2Cancel             = 8
	h2CompressionError   = 9
	h2EnhanceYourCalm    = 11
	h2HTTP11Required     = 13
	h2DefaultWindow      = 65535
	h2DefaultMaxFrame    = 16384
	h2MaxWindow          = 1<<31 - 1
	h2DefaultMaxHdrPairs = 128

	// nghttp2 library error codes (negative), as Node reports them.
	ngErrInvalidArgument       = -501
	ngErrProto                 = -505
	ngErrStreamIDNotAvailable  = -509
	ngErrStreamClosed          = -510
	ngErrStreamShutWr          = -512
	ngErrInvalidStreamState    = -514
	ngErrStartStreamNotAllowed = -516
	ngErrInvalidState          = -519
	ngErrFrameSizeError        = -522
	ngErrHeaderComp            = -523
	ngErrFlowControl           = -524
	ngErrPushDisabled          = -528
	ngErrDataExist             = -529
	ngErrSessionClosing        = -530
	ngErrNoMem                 = -901
	ngErrCallbackFailure       = -902
	ngErrBadClientMagic        = -903
	ngErrFlooded               = -904

	// header categories (nghttp2_headers_category)
	h2HcatRequest      = 0
	h2HcatResponse     = 1
	h2HcatPushResponse = 2
	h2HcatHeaders      = 3

	// stream options from JS
	h2OptEmptyPayload = 0x1
	h2OptGetTrailers  = 0x2
)

const h2ClientPreface = "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n"

// stream states, numbered as nghttp2_stream_proto_state / Node's constants
const (
	h2StateIdle             = 1
	h2StateOpen             = 2
	h2StateReservedLocal    = 3
	h2StateReservedRemote   = 4
	h2StateHalfClosedLocal  = 5
	h2StateHalfClosedRemote = 6
	h2StateClosed           = 7
)

type h2Settings struct {
	headerTableSize       uint32
	enablePush            uint32
	initialWindowSize     uint32
	maxFrameSize          uint32
	maxConcurrentStreams  uint32
	maxHeaderListSize     uint32
	enableConnectProtocol uint32
	custom                []h2Setting
}

type h2Setting struct {
	id  uint16
	val uint32
}

func h2DefaultSettings() h2Settings {
	return h2Settings{
		headerTableSize:      4096,
		enablePush:           1,
		initialWindowSize:    h2DefaultWindow,
		maxFrameSize:         h2DefaultMaxFrame,
		maxConcurrentStreams: 0xffffffff,
		maxHeaderListSize:    0xffffffff,
	}
}

func (s *h2Settings) apply(id uint16, v uint32) {
	switch id {
	case 1:
		s.headerTableSize = v
	case 2:
		s.enablePush = v
	case 3:
		s.maxConcurrentStreams = v
	case 4:
		s.initialWindowSize = v
	case 5:
		s.maxFrameSize = v
	case 6:
		s.maxHeaderListSize = v
	case 8:
		s.enableConnectProtocol = v
	default:
		for i := range s.custom {
			if s.custom[i].id == id {
				s.custom[i].val = v
				return
			}
		}
		s.custom = append(s.custom, h2Setting{id, v})
	}
}

// h2Hooks are the engine's calls out to its host (the JS binding).
type h2Hooks interface {
	onHeaders(st *h2Stream, cat int, flags byte, hdrs []hpack.HeaderField)
	onData(st *h2Stream, data []byte)
	onEOF(st *h2Stream)
	onStreamClose(st *h2Stream, code uint32)
	onTrailersReady(st *h2Stream)
	onSettings()
	onSettingsAck(entry *h2PendingSettings, ack bool)
	onPing(payload []byte)
	onPingAck(entry *h2PendingPing, ack bool, payload []byte)
	onGoaway(code uint32, last uint32, opaque []byte)
	onPriority(id, parent uint32, weight int, exclusive bool)
	onAltSvc(id uint32, origin, value string)
	onOrigin(origins []string)
	onFrameError(id uint32, typ byte, code uint32)
	onError(code int, custom string)
	flush(data []byte, done []h2Completion)
	scheduleSend()
}

type h2Completion struct {
	st   *h2Stream
	data any // host-owned callback
}

type h2PendingSettings struct {
	vals []h2Setting
	sent time.Time
	cb   any
}

type h2PendingPing struct {
	payload [8]byte
	sent    time.Time
	cb      any
}

type h2OutChunk struct {
	data []byte
	done any // host callback, nil for intermediate chunks
}

type h2Stream struct {
	sess  *h2Session
	id    uint32
	state int
	host  any // host-side handle

	sendWindow     int64
	recvWindow     int64 // local window remaining
	recvUnacked    int64
	pausedConsumed int64
	reading        bool

	outQ              []h2OutChunk
	outLen            int
	writableEnd       bool // JS shut down the writable side
	wantTrailers      bool
	trailersAsked     bool
	trailers          []hpack.HeaderField
	hasTrailers       bool // trailers submitted, waiting for data to drain
	headersSent       bool
	pendingHeaders    []hpack.HeaderField // client request waiting for concurrency
	pendingHeadersEnd bool
	endSent           bool
	endRecv           bool
	closed            bool
	destroyed         bool
	queuedRst         bool
	rstCode           uint32

	cat             int // category of the next header block
	weight          int
	contentLen      int64 // declared content-length, -1 if none
	deferredConsume int64
	// recvInit is the local initial window size this stream's recvWindow
	// is measured against (the newest one submitted when it opened)
	recvInit     uint32
	recvLen      int64
	isPush       bool
	maxHeaderLen int64
	local        bool // opened by us
}

type h2Session struct {
	typ   int
	hooks h2Hooks

	in                []byte
	prefaceLeft       int // server: bytes of client magic still expected
	gotSettings       bool
	recvInitWindow    uint32
	gotRemoteSettings bool
	enc               *hpack.Encoder
	encBuf            bytes.Buffer
	dec               *hpack.Decoder
	hdrStream         uint32
	hdrType           byte
	hdrFlags          byte
	hdrPromised       uint32
	hdrBlock          []byte
	inHeaderBlock     bool

	local        h2Settings // acknowledged local settings
	remote       h2Settings
	pendingLocal []*h2PendingSettings
	pings        []*h2PendingPing
	maxPings     int
	maxSettingsQ int

	sendWindow  int64
	recvWindow  int64 // local connection window remaining
	recvTarget  int64 // local connection window size
	recvUnacked int64

	streams      map[uint32]*h2Stream
	order        []*h2Stream // streams with pending data, round robin
	waiting      []*h2Stream // client requests waiting on concurrency
	nextStreamID uint32
	lastProcID   uint32
	lastRecvID   uint32

	out  bytes.Buffer
	done []h2Completion

	goawaySent     bool
	goawayLast     uint32
	goawayRecv     bool
	goawayRecvLast uint32
	terminated     bool // a terminating GOAWAY has been queued
	destroyed      bool
	graceful       bool
	sendScheduled  bool
	sending        bool

	maxHeaderPairs     int
	maxSendHeaderBlock int
	maxReservedRemote  int
	maxInvalidFrames   uint32
	maxRejectedStreams uint32
	invalidFrames      uint32
	rejectedStreams    uint32
	maxSettingsEntries int
	maxSessionMemory   int64
	streamResetRate    int
	streamResetBurst   int
	strictFieldWS      bool
	resetTokens        float64
	resetLast          time.Time

	chunksSent         int
	internalGoaway     bool
	internalGoawayCode int
	// pendingRst holds RST_STREAM frames until the next send, as Node's
	// pending_rst_streams_: a GOAWAY that terminates the session first
	// supersedes them.
	pendingRst [][2]uint32
	// deferredConsume lists reading streams with data consumed during the
	// current receive(), credited to their windows when it returns
	deferredConsume []*h2Stream
	// refusedHeaders are requests whose header block was too big to send
	refusedHeaders []*h2Stream
}

func newH2Session(typ int, hooks h2Hooks) *h2Session {
	s := &h2Session{
		typ:                typ,
		hooks:              hooks,
		local:              h2DefaultSettings(),
		remote:             h2DefaultSettings(),
		sendWindow:         h2DefaultWindow,
		recvWindow:         h2DefaultWindow,
		recvTarget:         h2DefaultWindow,
		streams:            map[uint32]*h2Stream{},
		maxPings:           10,
		maxSettingsQ:       10,
		maxHeaderPairs:     h2DefaultMaxHdrPairs,
		maxReservedRemote:  200,
		maxInvalidFrames:   1000,
		maxRejectedStreams: 100,
		maxSettingsEntries: 32,
		maxSessionMemory:   10 << 20,
		streamResetRate:    1000,
		streamResetBurst:   1000,
		strictFieldWS:      true,
	}
	s.remote.maxConcurrentStreams = 100
	s.recvInitWindow = h2DefaultWindow
	s.enc = hpack.NewEncoder(&s.encBuf)
	s.dec = hpack.NewDecoder(4096, nil)
	if typ == h2SessionServer {
		s.prefaceLeft = len(h2ClientPreface)
		s.nextStreamID = 2
	} else {
		s.nextStreamID = 1
		s.out.WriteString(h2ClientPreface)
	}
	return s
}

// ---- outbound framing ----------------------------------------------

func (s *h2Session) writeFrame(typ, flags byte, id uint32, payload []byte) {
	var hdr [9]byte
	n := len(payload)
	hdr[0], hdr[1], hdr[2] = byte(n>>16), byte(n>>8), byte(n)
	hdr[3] = typ
	hdr[4] = flags
	binary.BigEndian.PutUint32(hdr[5:], id&0x7fffffff)
	s.out.Write(hdr[:])
	s.out.Write(payload)
}

// headerBlockFits applies nghttp2's max_send_header_block_length to its
// own size estimate (nghttp2_hd_deflate_bound): a block over it is not
// sent and the stream gets a frameError instead.
func (s *h2Session) headerBlockFits(st *h2Stream, typ byte, fields []hpack.HeaderField) bool {
	limit := s.maxSendHeaderBlock
	if limit <= 0 {
		limit = 65536
	}
	n := 12
	for _, f := range fields {
		n += 6 + len(f.Name) + len(f.Value)
	}
	if n <= limit {
		return true
	}
	if st.local && !st.headersSent && !st.isPush {
		// a request: nghttp2 reports it when the frame would have gone
		// out and closes the stream it opened with REFUSED_STREAM
		s.refusedHeaders = append(s.refusedHeaders, st)
		return false
	}
	s.hooks.onFrameError(st.id, typ, h2FrameSizeError)
	return false
}

func (s *h2Session) encodeHeaders(fields []hpack.HeaderField) []byte {
	s.encBuf.Reset()
	for _, f := range fields {
		if f.Name == "cookie" && len(f.Value) < 20 {
			f.Sensitive = true // nghttp2 never indexes short cookies
		}
		_ = s.enc.WriteField(f)
	}
	return append([]byte(nil), s.encBuf.Bytes()...)
}

// writeHeaderBlock emits HEADERS/PUSH_PROMISE + CONTINUATION frames.
func (s *h2Session) writeHeaderBlock(typ byte, id uint32, flags byte, prefix []byte, block []byte) {
	max := int(s.remote.maxFrameSize) - len(prefix)
	if max <= 0 {
		max = h2DefaultMaxFrame
	}
	first := block
	if len(first) > max {
		first = block[:max]
	}
	rest := block[len(first):]
	f := flags
	if len(rest) == 0 {
		f |= h2FlagEndHeaders
	}
	payload := append(append([]byte(nil), prefix...), first...)
	s.writeFrame(typ, f, id, payload)
	for len(rest) > 0 {
		chunk := rest
		max := int(s.remote.maxFrameSize)
		if len(chunk) > max {
			chunk = rest[:max]
		}
		rest = rest[len(chunk):]
		var cf byte
		if len(rest) == 0 {
			cf = h2FlagEndHeaders
		}
		s.writeFrame(h2FrameContinuation, cf, id, chunk)
	}
}

func (s *h2Session) writeSettingsFrame(vals []h2Setting) {
	payload := make([]byte, 0, 6*len(vals))
	for _, v := range vals {
		payload = binary.BigEndian.AppendUint16(payload, v.id)
		payload = binary.BigEndian.AppendUint32(payload, v.val)
	}
	s.writeFrame(h2FrameSettings, 0, 0, payload)
}

func (s *h2Session) writeRst(id uint32, code uint32) {
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], code)
	s.writeFrame(h2FrameRSTStream, 0, id, p[:])
}

func (s *h2Session) writeWindowUpdate(id uint32, n uint32) {
	var p [4]byte
	binary.BigEndian.PutUint32(p[:], n&0x7fffffff)
	s.writeFrame(h2FrameWindowUpdate, 0, id, p[:])
}

func (s *h2Session) writeGoaway(code uint32, last uint32, opaque []byte) {
	p := make([]byte, 8, 8+len(opaque))
	binary.BigEndian.PutUint32(p[0:], last&0x7fffffff)
	binary.BigEndian.PutUint32(p[4:], code)
	p = append(p, opaque...)
	s.writeFrame(h2FrameGoAway, 0, 0, p)
	s.goawaySent = true
	s.goawayLast = last
}

func (s *h2Session) markDirty() {
	if s.destroyed || s.sendScheduled {
		return
	}
	s.sendScheduled = true
	s.hooks.scheduleSend()
}

// ---- local API -----------------------------------------------------

// submitSettings queues a SETTINGS frame; false if too many are in flight.
func (s *h2Session) submitSettings(vals []h2Setting, cb any) bool {
	if len(s.pendingLocal) >= s.maxSettingsQ {
		return false
	}
	s.pendingLocal = append(s.pendingLocal, &h2PendingSettings{vals: vals, sent: time.Now(), cb: cb})
	s.writeSettingsFrame(vals)
	for _, v := range vals {
		// Node records custom (non-standard) local settings when it sends
		// them; standard ones take effect on the peer's ACK.
		if v.id == 7 || v.id > 8 {
			s.local.apply(v.id, v.val)
		}
		// nghttp2 opens new streams with the newest initial window size,
		// acknowledged or not.
		if v.id == 4 {
			s.recvInitWindow = v.val
		}
	}
	s.markDirty()
	return true
}

func (s *h2Session) submitPing(payload []byte, cb any) bool {
	if len(s.pings) >= s.maxPings {
		return false
	}
	p := &h2PendingPing{sent: time.Now(), cb: cb}
	if len(payload) == 8 {
		copy(p.payload[:], payload)
	} else {
		binary.BigEndian.PutUint64(p.payload[:], uint64(time.Now().UnixNano()))
	}
	s.pings = append(s.pings, p)
	s.writeFrame(h2FramePing, 0, 0, p.payload[:])
	s.markDirty()
	return true
}

func (s *h2Session) submitGoaway(code uint32, last int64, opaque []byte) {
	if s.destroyed || s.terminated {
		return
	}
	l := uint32(s.lastProcID)
	if last > 0 {
		l = uint32(last)
	}
	s.writeGoaway(code, l, opaque)
	s.markDirty()
}

func (s *h2Session) submitAltSvc(id uint32, origin, value string) {
	if id != 0 {
		if st := s.streams[id]; st == nil || st.closed {
			return
		}
	}
	p := binary.BigEndian.AppendUint16(nil, uint16(len(origin)))
	p = append(p, origin...)
	p = append(p, value...)
	s.writeFrame(h2FrameAltSvc, 0, id, p)
	s.markDirty()
}

func (s *h2Session) submitOrigin(origins []string) {
	var p []byte
	for _, o := range origins {
		p = binary.BigEndian.AppendUint16(p, uint16(len(o)))
		p = append(p, o...)
	}
	s.writeFrame(h2FrameOrigin, 0, 0, p)
	s.markDirty()
}

func (s *h2Session) activeLocalStreams() int {
	n := 0
	for _, st := range s.streams {
		if st.local && !st.isPush && st.headersSent && st.state != h2StateClosed {
			n++
		}
	}
	return n
}

func (s *h2Session) activeRemoteStreams() int {
	n := 0
	for _, st := range s.streams {
		if !st.local && st.state != h2StateClosed && st.state != h2StateReservedRemote {
			n++
		}
	}
	return n
}

func (s *h2Session) newStream(id uint32, local bool) *h2Stream {
	st := &h2Stream{
		sess:         s,
		id:           id,
		state:        h2StateIdle,
		sendWindow:   int64(s.remote.initialWindowSize),
		recvWindow:   int64(s.recvInitWindow),
		recvInit:     s.recvInitWindow,
		weight:       16,
		contentLen:   -1,
		local:        local,
		maxHeaderLen: int64(s.local.maxHeaderListSize),
	}
	s.streams[id] = st
	return st
}

// submitRequest opens a client stream. It returns the stream or a negative
// nghttp2 error code.
func (s *h2Session) submitRequest(fields []hpack.HeaderField, opts int) (*h2Stream, int) {
	if s.goawayRecv || s.goawaySent && s.terminated {
		return nil, ngErrStartStreamNotAllowed
	}
	if s.nextStreamID > 0x7fffffff {
		return nil, ngErrStreamIDNotAvailable
	}
	id := s.nextStreamID
	s.nextStreamID += 2
	st := s.newStream(id, true)
	st.cat = h2HcatResponse
	if opts&h2OptGetTrailers != 0 {
		st.wantTrailers = true
	}
	end := opts&h2OptEmptyPayload != 0
	if end {
		st.writableEnd = true
	}
	st.pendingHeaders = fields
	st.pendingHeadersEnd = end
	if end {
		st.wantTrailers = false
	}
	s.waiting = append(s.waiting, st)
	s.startWaiting()
	s.markDirty()
	return st, 0
}

// startWaiting sends queued client requests while the peer's
// SETTINGS_MAX_CONCURRENT_STREAMS allows.
func (s *h2Session) startWaiting() {
	for len(s.waiting) > 0 {
		st := s.waiting[0]
		if st.destroyed || st.closed {
			s.waiting = s.waiting[1:]
			continue
		}
		if uint32(s.activeLocalStreams()) >= s.remote.maxConcurrentStreams {
			return
		}
		s.waiting = s.waiting[1:]
		s.sendStreamHeaders(st, st.pendingHeaders, st.pendingHeadersEnd)
		st.pendingHeaders = nil
		if st.writableEnd && !st.pendingHeadersEnd {
			s.scheduleData(st)
		}
	}
}

func (s *h2Session) sendStreamHeaders(st *h2Stream, fields []hpack.HeaderField, end bool) {
	if !s.headerBlockFits(st, h2FrameHeaders, fields) {
		return
	}
	block := s.encodeHeaders(fields)
	var flags byte
	if end {
		flags |= h2FlagEndStream
	}
	s.writeHeaderBlock(h2FrameHeaders, st.id, flags, nil, block)
	st.headersSent = true
	switch st.state {
	case h2StateIdle:
		st.state = h2StateOpen
	case h2StateReservedLocal:
		st.state = h2StateHalfClosedRemote
	}
	if end {
		s.localEnd(st)
	}
}

// submitResponse sends response HEADERS on a server stream.
func (s *h2Session) submitResponse(st *h2Stream, fields []hpack.HeaderField, opts int) int {
	if st.closed || st.destroyed {
		return ngErrStreamClosed
	}
	if st.headersSent {
		return ngErrDataExist
	}
	if opts&h2OptGetTrailers != 0 {
		st.wantTrailers = true
	}
	// Node's SubmitResponse: a stream whose writable side is already shut
	// gets EMPTY_PAYLOAD, and an empty payload means no data provider at
	// all: END_STREAM rides on the HEADERS and trailers are never asked for.
	end := opts&h2OptEmptyPayload != 0 || (st.writableEnd && st.outLen == 0 && len(st.outQ) == 0)
	if end {
		st.wantTrailers = false
		st.writableEnd = true
	}
	s.sendStreamHeaders(st, fields, end)
	if !end && (len(st.outQ) > 0 || st.writableEnd) {
		s.scheduleData(st)
	}
	s.markDirty()
	return 0
}

func (s *h2Session) submitInfo(st *h2Stream, fields []hpack.HeaderField) int {
	if st.closed || st.destroyed {
		return ngErrStreamClosed
	}
	block := s.encodeHeaders(fields)
	s.writeHeaderBlock(h2FrameHeaders, st.id, 0, nil, block)
	s.markDirty()
	return 0
}

func (s *h2Session) submitTrailers(st *h2Stream, fields []hpack.HeaderField) int {
	if st.closed || st.destroyed || st.endSent {
		return ngErrStreamClosed
	}
	st.trailers = fields
	st.hasTrailers = true
	st.wantTrailers = false
	s.scheduleData(st)
	s.markDirty()
	return 0
}

func (s *h2Session) submitPushPromise(parent *h2Stream, fields []hpack.HeaderField, opts int) (*h2Stream, int) {
	if s.remote.enablePush == 0 {
		return nil, ngErrPushDisabled
	}
	if parent.closed || parent.destroyed || parent.state == h2StateClosed || parent.state == h2StateHalfClosedLocal {
		return nil, ngErrStreamClosed
	}
	if s.goawayRecv {
		return nil, ngErrStartStreamNotAllowed
	}
	if s.nextStreamID > 0x7fffffff {
		return nil, ngErrStreamIDNotAvailable
	}
	id := s.nextStreamID
	s.nextStreamID += 2
	st := s.newStream(id, true)
	st.isPush = true
	st.state = h2StateReservedLocal
	if opts&h2OptEmptyPayload != 0 {
		st.writableEnd = true
	}
	block := s.encodeHeaders(fields)
	var prefix [4]byte
	binary.BigEndian.PutUint32(prefix[:], id)
	s.writeHeaderBlock(h2FramePushPromise, parent.id, 0, prefix[:], block)
	s.markDirty()
	return st, 0
}

func (s *h2Session) submitPriority(st *h2Stream, parent uint32, weight int, exclusive bool) {
	p := make([]byte, 5)
	dep := parent & 0x7fffffff
	if exclusive {
		dep |= 0x80000000
	}
	binary.BigEndian.PutUint32(p, dep)
	if weight < 1 {
		weight = 1
	}
	p[4] = byte(weight - 1)
	s.writeFrame(h2FramePriority, 0, st.id, p)
	st.weight = weight
	s.markDirty()
}

// write queues outbound DATA for a stream.
func (s *h2Session) write(st *h2Stream, data []byte, done any) int {
	if st.destroyed || st.writableEnd || st.endSent {
		return -1
	}
	st.outQ = append(st.outQ, h2OutChunk{data: data, done: done})
	st.outLen += len(data)
	if st.headersSent {
		s.scheduleData(st)
	}
	s.markDirty()
	return 0
}

// shutdown ends the writable side: END_STREAM goes out after queued data.
func (s *h2Session) shutdown(st *h2Stream) {
	if st.destroyed || st.writableEnd {
		return
	}
	st.writableEnd = true
	if st.headersSent {
		s.scheduleData(st)
	}
	s.markDirty()
}

func (s *h2Session) scheduleData(st *h2Stream) {
	for _, o := range s.order {
		if o == st {
			return
		}
	}
	s.order = append(s.order, st)
}

// submitRst resets a stream.
func (s *h2Session) submitRst(st *h2Stream, code uint32) {
	if st.state == h2StateClosed && !st.queuedRst {
		if st.closed {
			return
		}
	}
	if st.queuedRst {
		return
	}
	st.queuedRst = true
	st.rstCode = code
	if !st.headersSent && st.local && !st.isPush {
		// never went out: drop it from the waiting queue, no frame needed
		st.pendingHeaders = nil
		s.closeStream(st, code)
		s.markDirty()
		return
	}
	// flush the stream's already-queued data first, as Node does
	s.serializeData(st, true)
	s.pendingRst = append(s.pendingRst, [2]uint32{st.id, code})
	s.closeStream(st, code)
	s.markDirty()
}

func (s *h2Session) destroyStream(st *h2Stream) {
	if st.destroyed {
		return
	}
	st.destroyed = true
	for _, c := range st.outQ {
		if c.done != nil {
			s.done = append(s.done, h2Completion{st: st, data: c.done})
		}
	}
	st.outQ = nil
	st.outLen = 0
	if !st.closed && st.state != h2StateClosed {
		// destroyed without a close: reset it
		if st.headersSent || !st.local {
			s.writeRst(st.id, h2Cancel)
		}
		st.state = h2StateClosed
		st.closed = true
	}
	delete(s.streams, st.id)
	s.markDirty()
	s.startWaiting()
}

func (s *h2Session) consumeStream(st *h2Stream, n int64) {
	if n <= 0 || st.destroyed {
		return
	}
	st.recvUnacked += n
	target := int64(st.recvInit)
	if st.state == h2StateClosed || st.endRecv {
		st.recvUnacked = 0
		return
	}
	if st.recvUnacked >= target/2 || st.recvWindow < target/2 {
		inc := st.recvUnacked
		st.recvUnacked = 0
		st.recvWindow += inc
		s.writeWindowUpdate(st.id, uint32(inc))
		s.markDirty()
	}
}

func (s *h2Session) consumeConnection(n int64) {
	s.recvUnacked += n
	if s.recvUnacked >= s.recvTarget/2 {
		inc := s.recvUnacked
		if s.recvWindow+inc > s.recvTarget {
			inc = s.recvTarget - s.recvWindow
		}
		s.recvUnacked = 0
		if inc > 0 {
			s.recvWindow += inc
			s.writeWindowUpdate(0, uint32(inc))
			s.markDirty()
		}
	}
}

// setLocalWindowSize is nghttp2_session_set_local_window_size for the
// connection: growing the window announces the difference at once;
// shrinking it only lowers the target, since the peer keeps what it has.
func (s *h2Session) setLocalWindowSize(n int64) {
	diff := n - s.recvTarget
	s.recvTarget = n
	if diff > 0 {
		s.recvWindow += diff
		s.writeWindowUpdate(0, uint32(diff))
		s.markDirty()
	}
}

// ---- serialization -------------------------------------------------

// send serializes pending DATA and flushes everything to the host.
func (s *h2Session) send() {
	s.sendScheduled = false
	if s.destroyed || s.sending {
		return
	}
	s.sending = true
	s.serializeAll()
	s.sending = false
	s.flushOut()
}

func (s *h2Session) flushOut() {
	if s.out.Len() == 0 && len(s.done) == 0 {
		return
	}
	data := append([]byte(nil), s.out.Bytes()...)
	s.out.Reset()
	done := s.done
	s.done = nil
	s.chunksSent++
	s.hooks.flush(data, done)
}

func (s *h2Session) serializeAll() {
	for len(s.refusedHeaders) > 0 {
		st := s.refusedHeaders[0]
		s.refusedHeaders = s.refusedHeaders[1:]
		if st.closed || st.destroyed {
			continue
		}
		s.hooks.onFrameError(st.id, h2FrameHeaders, h2FrameSizeError)
		if !st.closed && !st.destroyed {
			s.closeStream(st, h2RefusedStream)
		}
	}
	if len(s.pendingRst) > 0 {
		if !s.terminated {
			for _, r := range s.pendingRst {
				s.writeRst(r[0], r[1])
			}
		}
		s.pendingRst = nil
	}
	for i := 0; i < 64 && len(s.order) > 0; i++ {
		progressed := false
		list := s.order
		s.order = nil
		for _, st := range list {
			if st.destroyed {
				continue
			}
			if s.serializeData(st, false) {
				progressed = true
			}
			if !st.destroyed && !st.endSent && (len(st.outQ) > 0 || st.writableEnd || st.hasTrailers) {
				s.scheduleData(st)
			}
		}
		if !progressed {
			break
		}
	}
}

// serializeData writes as many DATA frames for st as the windows allow.
// It reports whether anything was written.
func (s *h2Session) serializeData(st *h2Stream, force bool) bool {
	if !st.headersSent || st.endSent || st.destroyed {
		return false
	}
	wrote := false
	maxFrame := int(s.remote.maxFrameSize)
	for {
		// drop empty chunks, completing them
		for len(st.outQ) > 0 && len(st.outQ[0].data) == 0 {
			if st.outQ[0].done != nil {
				s.done = append(s.done, h2Completion{st: st, data: st.outQ[0].done})
			}
			st.outQ = st.outQ[1:]
		}
		if len(st.outQ) == 0 {
			break
		}
		avail := int64(st.outLen)
		if avail > st.sendWindow {
			avail = st.sendWindow
		}
		if avail > s.sendWindow {
			avail = s.sendWindow
		}
		if avail > int64(maxFrame) {
			avail = int64(maxFrame)
		}
		if avail <= 0 {
			return wrote
		}
		payload := make([]byte, 0, avail)
		for int64(len(payload)) < avail {
			c := &st.outQ[0]
			need := int(avail) - len(payload)
			if len(c.data) <= need {
				payload = append(payload, c.data...)
				if c.done != nil {
					s.done = append(s.done, h2Completion{st: st, data: c.done})
				}
				st.outQ = st.outQ[1:]
			} else {
				payload = append(payload, c.data[:need]...)
				c.data = c.data[need:]
			}
		}
		st.outLen -= len(payload)
		st.sendWindow -= int64(len(payload))
		s.sendWindow -= int64(len(payload))
		var flags byte
		if st.outLen == 0 && st.writableEnd && !st.wantTrailers && !st.hasTrailers {
			flags |= h2FlagEndStream
		}
		s.writeFrame(h2FrameData, flags, st.id, payload)
		wrote = true
		if flags&h2FlagEndStream != 0 {
			s.localEnd(st)
			return true
		}
	}
	// queue drained
	if !st.writableEnd {
		return wrote
	}
	if st.wantTrailers && !st.trailersAsked {
		st.trailersAsked = true
		s.hooks.onTrailersReady(st)
		if st.destroyed || st.endSent {
			return true
		}
	}
	if st.hasTrailers {
		st.hasTrailers = false
		if len(st.trailers) == 0 {
			s.writeFrame(h2FrameData, h2FlagEndStream, st.id, nil)
		} else {
			if !s.headerBlockFits(st, h2FrameHeaders, st.trailers) {
				// not sent: no END_STREAM either, the stream stays open
				// until the application resets it (as with nghttp2)
				st.trailers = nil
				st.wantTrailers, st.trailersAsked = true, true
				return true
			}
			block := s.encodeHeaders(st.trailers)
			s.writeHeaderBlock(h2FrameHeaders, st.id, h2FlagEndStream, nil, block)
		}
		st.trailers = nil
		s.localEnd(st)
		return true
	}
	if st.wantTrailers {
		return wrote
	}
	s.writeFrame(h2FrameData, h2FlagEndStream, st.id, nil)
	s.localEnd(st)
	return true
}

// localEnd records that END_STREAM was sent.
func (s *h2Session) localEnd(st *h2Stream) {
	st.endSent = true
	switch st.state {
	case h2StateOpen, h2StateIdle:
		st.state = h2StateHalfClosedLocal
	case h2StateHalfClosedRemote, h2StateReservedLocal:
		s.closeStream(st, h2NoError)
	}
}

func (s *h2Session) remoteEnd(st *h2Stream) {
	st.endRecv = true
	switch st.state {
	case h2StateOpen:
		st.state = h2StateHalfClosedRemote
	case h2StateHalfClosedLocal, h2StateReservedRemote:
		s.closeStream(st, h2NoError)
	}
}

func (s *h2Session) closeStream(st *h2Stream, code uint32) {
	if st.closed {
		return
	}
	st.closed = true
	st.state = h2StateClosed
	for i, o := range s.order {
		if o == st {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	s.hooks.onStreamClose(st, code)
	s.startWaiting()
	s.maybeGracefulDone()
}

func (s *h2Session) maybeGracefulDone() {}

// ---- termination ---------------------------------------------------

// terminate queues a GOAWAY that ends the session (nghttp2's
// terminate_session).
func (s *h2Session) terminate(code uint32) {
	if s.terminated {
		return
	}
	s.terminated = true
	s.writeGoaway(code, s.lastProcID, nil)
}

// connError handles a connection error detected while receiving: GOAWAY
// with code, then report lib error to the host.
func (s *h2Session) connError(code uint32, libErr int) {
	if s.terminated {
		return
	}
	s.terminate(code)
	s.internalGoaway = true
	s.internalGoawayCode = libErr
}

func (s *h2Session) streamError(id uint32, code uint32) {
	s.writeRst(id, code)
	if st := s.streams[id]; st != nil && !st.closed {
		s.closeStream(st, code)
	}
	s.markDirty()
}

func (s *h2Session) invalidFrame(libErr int) bool {
	// Node: invalid_frame_count_++ > max_invalid_frames
	n := s.invalidFrames
	s.invalidFrames++
	if n > s.maxInvalidFrames {
		s.hooks.onError(ngErrCallbackFailure, "ERR_HTTP2_TOO_MANY_INVALID_FRAMES")
		return false
	}
	return true
}

// ---- inbound -------------------------------------------------------

var errH2Fatal = errors.New("http2: fatal")

// receive consumes bytes from the peer. It returns a negative nghttp2
// error code when the session must be torn down, else 0.
func (s *h2Session) receive(data []byte) int {
	if s.destroyed {
		return 0
	}
	s.in = append(s.in, data...)
	if s.prefaceLeft > 0 {
		n := len(s.in)
		if n > s.prefaceLeft {
			n = s.prefaceLeft
		}
		off := len(h2ClientPreface) - s.prefaceLeft
		if string(s.in[:n]) != h2ClientPreface[off:off+n] {
			s.in = nil
			return ngErrBadClientMagic
		}
		s.prefaceLeft -= n
		s.in = s.in[n:]
	}
	for !s.destroyed && !s.terminated {
		if len(s.in) < 9 {
			break
		}
		length := int(s.in[0])<<16 | int(s.in[1])<<8 | int(s.in[2])
		typ := s.in[3]
		flags := s.in[4]
		id := binary.BigEndian.Uint32(s.in[5:9]) & 0x7fffffff
		if length > int(s.local.maxFrameSize) {
			s.connError(h2FrameSizeError, ngErrProto)
			break
		}
		if len(s.in) < 9+length {
			break
		}
		payload := s.in[9 : 9+length]
		s.in = s.in[9+length:]
		if rc := s.handleFrame(typ, flags, id, payload); rc < 0 {
			s.in = nil
			s.applyDeferredConsume()
			return rc
		}
	}
	if len(s.in) == 0 {
		s.in = nil
	} else {
		s.in = append([]byte(nil), s.in...)
	}
	s.applyDeferredConsume()
	if !s.destroyed {
		s.send()
	}
	if s.internalGoaway && !s.destroyed {
		s.internalGoaway = false
		code := s.internalGoawayCode
		s.hooks.onError(code, "")
	}
	return 0
}

func (s *h2Session) handleFrame(typ, flags byte, id uint32, p []byte) int {
	if !s.gotSettings {
		if typ != h2FrameSettings || flags&h2FlagAck != 0 {
			s.connError(h2ProtocolError, ngErrProto)
			return 0
		}
		s.gotSettings = true
	}
	if s.inHeaderBlock && typ != h2FrameContinuation {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	switch typ {
	case h2FrameData:
		return s.handleData(flags, id, p)
	case h2FrameHeaders:
		return s.handleHeaders(flags, id, p)
	case h2FramePriority:
		if id == 0 || len(p) != 5 {
			if len(p) != 5 {
				s.connError(h2FrameSizeError, ngErrFrameSizeError)
			} else {
				s.connError(h2ProtocolError, ngErrProto)
			}
			return 0
		}
		dep := binary.BigEndian.Uint32(p) & 0x7fffffff
		excl := p[0]&0x80 != 0
		if dep == id {
			s.streamError(id, h2ProtocolError)
			return 0
		}
		s.hooks.onPriority(id, dep, int(p[4])+1, excl)
	case h2FrameRSTStream:
		if id == 0 {
			s.connError(h2ProtocolError, ngErrProto)
			return 0
		}
		if len(p) != 4 {
			s.connError(h2FrameSizeError, ngErrFrameSizeError)
			return 0
		}
		code := binary.BigEndian.Uint32(p)
		st := s.streams[id]
		if st == nil {
			if s.isIdle(id) {
				s.connError(h2ProtocolError, ngErrProto)
			}
			return 0
		}
		if !s.rstAllowed() {
			s.connError(h2EnhanceYourCalm, ngErrFlooded)
			return 0
		}
		st.rstCode = code
		s.closeStream(st, code)
	case h2FrameSettings:
		return s.handleSettings(flags, id, p)
	case h2FramePushPromise:
		return s.handlePushPromise(flags, id, p)
	case h2FramePing:
		if id != 0 {
			s.connError(h2ProtocolError, ngErrProto)
			return 0
		}
		if len(p) != 8 {
			s.connError(h2FrameSizeError, ngErrFrameSizeError)
			return 0
		}
		if flags&h2FlagAck != 0 {
			if len(s.pings) == 0 {
				s.hooks.onError(ngErrProto, "")
				return 0
			}
			pp := s.pings[0]
			s.pings = s.pings[1:]
			s.hooks.onPingAck(pp, true, append([]byte(nil), p...))
			return 0
		}
		s.writeFrame(h2FramePing, h2FlagAck, 0, p)
		s.hooks.onPing(append([]byte(nil), p...))
	case h2FrameGoAway:
		if id != 0 {
			s.connError(h2ProtocolError, ngErrProto)
			return 0
		}
		if len(p) < 8 {
			s.connError(h2FrameSizeError, ngErrFrameSizeError)
			return 0
		}
		last := binary.BigEndian.Uint32(p) & 0x7fffffff
		code := binary.BigEndian.Uint32(p[4:])
		var opaque []byte
		if len(p) > 8 {
			opaque = append([]byte(nil), p[8:]...)
		}
		if s.goawayRecv && last > s.goawayRecvLast {
			s.connError(h2ProtocolError, ngErrProto)
			return 0
		}
		s.goawayRecv = true
		s.goawayRecvLast = last
		// streams we opened above last will never be processed
		for _, st := range s.sortedStreams() {
			if st.local && st.id > last && !st.closed {
				s.closeStream(st, h2RefusedStream)
			}
		}
		for _, st := range s.waiting {
			if !st.closed {
				s.closeStream(st, h2RefusedStream)
			}
		}
		s.waiting = nil
		s.hooks.onGoaway(code, last, opaque)
	case h2FrameWindowUpdate:
		if len(p) != 4 {
			s.connError(h2FrameSizeError, ngErrFrameSizeError)
			return 0
		}
		inc := int64(binary.BigEndian.Uint32(p) & 0x7fffffff)
		if id == 0 {
			if inc == 0 {
				s.connError(h2ProtocolError, ngErrProto)
				return 0
			}
			if s.sendWindow+inc > h2MaxWindow {
				s.connError(h2FlowControlError, ngErrFlowControl)
				return 0
			}
			s.sendWindow += inc
			s.rescheduleAll()
			return 0
		}
		st := s.streams[id]
		if st == nil {
			if s.isIdle(id) {
				s.connError(h2ProtocolError, ngErrProto)
			}
			return 0
		}
		if inc == 0 {
			s.streamError(id, h2ProtocolError)
			return 0
		}
		if st.sendWindow+inc > h2MaxWindow {
			s.streamError(id, h2FlowControlError)
			return 0
		}
		st.sendWindow += inc
		if len(st.outQ) > 0 || st.writableEnd {
			s.scheduleData(st)
		}
	case h2FrameContinuation:
		return s.handleContinuation(flags, id, p)
	case h2FrameAltSvc:
		if s.typ != h2SessionClient || len(p) < 2 {
			return 0
		}
		olen := int(binary.BigEndian.Uint16(p))
		if 2+olen > len(p) {
			return 0
		}
		origin := string(p[2 : 2+olen])
		value := string(p[2+olen:])
		if (id == 0 && origin == "") || (id != 0 && origin != "") {
			return 0
		}
		s.hooks.onAltSvc(id, origin, value)
	case h2FrameOrigin:
		if s.typ != h2SessionClient || id != 0 || flags != 0 {
			return 0
		}
		var origins []string
		for len(p) >= 2 {
			n := int(binary.BigEndian.Uint16(p))
			if 2+n > len(p) {
				return 0
			}
			origins = append(origins, string(p[2:2+n]))
			p = p[2+n:]
		}
		s.hooks.onOrigin(origins)
	default:
		// unknown extension frames are ignored
	}
	return 0
}

func (s *h2Session) rstAllowed() bool {
	now := time.Now()
	if s.resetLast.IsZero() {
		s.resetLast = now
		s.resetTokens = float64(s.streamResetBurst)
	}
	s.resetTokens += now.Sub(s.resetLast).Seconds() * float64(s.streamResetRate)
	if s.resetTokens > float64(s.streamResetBurst) {
		s.resetTokens = float64(s.streamResetBurst)
	}
	s.resetLast = now
	if s.resetTokens < 1 {
		return false
	}
	s.resetTokens--
	return true
}

func (s *h2Session) sortedStreams() []*h2Stream {
	out := make([]*h2Stream, 0, len(s.streams))
	for _, st := range s.streams {
		out = append(out, st)
	}
	for i := 1; i < len(out); i++ {
		for j := i; j > 0 && out[j].id < out[j-1].id; j-- {
			out[j], out[j-1] = out[j-1], out[j]
		}
	}
	return out
}

func (s *h2Session) rescheduleAll() {
	for _, st := range s.sortedStreams() {
		if !st.destroyed && (len(st.outQ) > 0 || st.writableEnd) && !st.endSent {
			s.scheduleData(st)
		}
	}
}

// isIdle reports whether id names a stream that was never opened.
func (s *h2Session) isIdle(id uint32) bool {
	ownParity := uint32(1)
	if s.typ == h2SessionServer {
		ownParity = 0
	}
	if id%2 == ownParity {
		return id >= s.nextStreamID
	}
	return id > s.lastRecvID
}

func stripPadding(flags byte, p []byte) ([]byte, bool) {
	if flags&h2FlagPadded == 0 {
		return p, true
	}
	if len(p) < 1 {
		return nil, false
	}
	pad := int(p[0])
	if pad >= len(p) {
		return nil, false
	}
	return p[1 : len(p)-pad], true
}

func (s *h2Session) applyDeferredConsume() {
	ds := s.deferredConsume
	s.deferredConsume = nil
	for _, st := range ds {
		n := st.deferredConsume
		st.deferredConsume = 0
		if n > 0 && !st.destroyed && !st.closed && !s.terminated {
			s.consumeStream(st, n)
		}
	}
}

func (s *h2Session) handleData(flags byte, id uint32, p []byte) int {
	if id == 0 {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	flowLen := int64(len(p))
	// flow control is charged on the whole frame, padding included
	if flowLen > s.recvWindow {
		s.connError(h2FlowControlError, ngErrFlowControl)
		return 0
	}
	s.recvWindow -= flowLen
	s.consumeConnection(flowLen)
	data, ok := stripPadding(flags, p)
	if !ok {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	st := s.streams[id]
	if st == nil {
		if s.isIdle(id) {
			s.connError(h2ProtocolError, ngErrProto)
		}
		// a stream already closed and forgotten: nghttp2 drops the
		// payload. Answering with RST_STREAM(STREAM_CLOSED) raced our
		// own pending RST_STREAM for it and reached the peer first.
		return 0
	}
	if st.state != h2StateOpen && st.state != h2StateHalfClosedLocal {
		if st.state == h2StateClosed || st.state == h2StateHalfClosedRemote {
			s.streamError(id, h2StreamClosedErr)
			if !s.invalidFrame(ngErrStreamClosed) {
				return ngErrCallbackFailure
			}
			return 0
		}
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	if flowLen > st.recvWindow {
		// nghttp2 ends the whole session here, and Node reports the
		// GOAWAY it sends as a protocol error.
		s.connError(h2FlowControlError, ngErrProto)
		return 0
	}
	st.recvWindow -= flowLen
	// padding counts as consumed immediately
	if pad := flowLen - int64(len(data)); pad > 0 {
		s.consumeStream(st, pad)
	}
	st.recvLen += int64(len(data))
	if st.contentLen >= 0 && (st.recvLen > st.contentLen ||
		(flags&h2FlagEndStream != 0 && st.recvLen != st.contentLen)) {
		s.streamError(id, h2ProtocolError)
		return 0
	}
	if len(data) > 0 && !st.destroyed {
		chunk := append([]byte(nil), data...)
		s.hooks.onData(st, chunk)
		if st.destroyed {
			return 0
		}
		if st.reading {
			// applied once the whole buffer is processed: a window
			// refill must not let later frames of the same read overrun
			// it (Node consumes after its read callback, not per frame)
			if st.deferredConsume == 0 {
				s.deferredConsume = append(s.deferredConsume, st)
			}
			st.deferredConsume += int64(len(chunk))
		} else {
			st.pausedConsumed += int64(len(chunk))
		}
	}
	if flags&h2FlagEndStream != 0 {
		if !st.destroyed {
			s.hooks.onEOF(st)
		}
		s.remoteEnd(st)
	} else if len(p) == 0 {
		n := s.invalidFrames
		s.invalidFrames++
		if n > s.maxInvalidFrames {
			return s.fatal("ERR_HTTP2_TOO_MANY_INVALID_FRAMES")
		}
	}
	return 0
}

func (s *h2Session) fatal(custom string) int {
	s.hooks.onError(ngErrCallbackFailure, custom)
	return ngErrCallbackFailure
}

func (s *h2Session) handleHeaders(flags byte, id uint32, p []byte) int {
	if id == 0 {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	p, ok := stripPadding(flags, p)
	if !ok {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	if flags&h2FlagPriority != 0 {
		if len(p) < 5 {
			s.connError(h2FrameSizeError, ngErrFrameSizeError)
			return 0
		}
		dep := binary.BigEndian.Uint32(p) & 0x7fffffff
		if dep == id {
			s.streamError(id, h2ProtocolError)
			return 0
		}
		p = p[5:]
	}
	s.hdrStream = id
	s.hdrType = h2FrameHeaders
	s.hdrFlags = flags
	s.hdrBlock = append(s.hdrBlock[:0], p...)
	if flags&h2FlagEndHeaders == 0 {
		s.inHeaderBlock = true
		return 0
	}
	return s.finishHeaderBlock()
}

func (s *h2Session) handlePushPromise(flags byte, id uint32, p []byte) int {
	if s.typ != h2SessionClient || s.local.enablePush == 0 {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	p, ok := stripPadding(flags, p)
	if !ok || len(p) < 4 {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	promised := binary.BigEndian.Uint32(p) & 0x7fffffff
	s.hdrStream = id
	s.hdrType = h2FramePushPromise
	s.hdrFlags = flags
	s.hdrPromised = promised
	s.hdrBlock = append(s.hdrBlock[:0], p[4:]...)
	if flags&h2FlagEndHeaders == 0 {
		s.inHeaderBlock = true
		return 0
	}
	return s.finishHeaderBlock()
}

func (s *h2Session) handleContinuation(flags byte, id uint32, p []byte) int {
	if !s.inHeaderBlock || id != s.hdrStream {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	s.hdrBlock = append(s.hdrBlock, p...)
	if len(s.hdrBlock) > 1<<20 {
		s.connError(h2EnhanceYourCalm, ngErrProto)
		return 0
	}
	if flags&h2FlagEndHeaders == 0 {
		return 0
	}
	s.inHeaderBlock = false
	return s.finishHeaderBlock()
}

func (s *h2Session) decodeBlock() ([]hpack.HeaderField, int64, bool) {
	var fields []hpack.HeaderField
	var size int64
	s.dec.SetEmitFunc(func(f hpack.HeaderField) {
		fields = append(fields, f)
		size += int64(len(f.Name) + len(f.Value) + 32)
	})
	if _, err := s.dec.Write(s.hdrBlock); err != nil {
		return nil, 0, false
	}
	if err := s.dec.Close(); err != nil {
		return nil, 0, false
	}
	return fields, size, true
}

func (s *h2Session) finishHeaderBlock() int {
	s.inHeaderBlock = false
	fields, size, ok := s.decodeBlock()
	if !ok {
		s.connError(h2CompressionError, ngErrHeaderComp)
		return 0
	}
	id := s.hdrStream
	flags := s.hdrFlags
	if s.hdrType == h2FramePushPromise {
		return s.finishPushPromise(id, s.hdrPromised, fields, size)
	}
	end := flags&h2FlagEndStream != 0
	st := s.streams[id]
	if st == nil {
		ownParity := uint32(1)
		if s.typ == h2SessionServer {
			ownParity = 0
		}
		if id%2 == ownParity {
			if s.isIdle(id) {
				s.connError(h2ProtocolError, ngErrProto)
			}
			return 0
		}
		if id <= s.lastRecvID {
			// a stream we already closed: STREAM_CLOSED. An nghttp2
			// client keeps no closed streams, so it just drops the
			// block (a push it refused, say).
			if s.typ == h2SessionServer {
				s.connError(h2StreamClosedErr, ngErrStreamClosed)
			}
			return 0
		}
		if s.typ == h2SessionClient {
			s.connError(h2ProtocolError, ngErrProto)
			return 0
		}
		s.lastRecvID = id
		if s.goawaySent && id > s.goawayLast {
			return 0
		}
		if s.terminated {
			return 0
		}
		if uint32(s.activeRemoteStreams()) >= s.local.maxConcurrentStreams || len(s.pendingLocal) > 0 && s.pendingMaxStreams() <= uint32(s.activeRemoteStreams()) {
			s.rejectedStreams++
			if s.rejectedStreams-1 > s.maxRejectedStreams {
				return s.fatal("")
			}
			s.writeRst(id, h2RefusedStream)
			s.markDirty()
			return 0
		}
		if !s.headersWithinLimits(nil, fields, size) {
			s.rejectedStreams++
			if s.rejectedStreams-1 > s.maxRejectedStreams {
				return s.fatal("")
			}
			s.writeRst(id, h2EnhanceYourCalm)
			s.markDirty()
			return 0
		}
		s.rejectedStreams = 0
		var ok bool
		if fields, ok = s.checkHeaders(fields, h2KindRequest); !ok {
			s.lastProcID = id
			s.writeRst(id, h2ProtocolError)
			s.markDirty()
			// nghttp2 reports a malformed request as an invalid frame
			if !s.invalidFrame(ngErrProto) {
				return ngErrCallbackFailure
			}
			return 0
		}
		if cl := contentLength(fields); end && cl > 0 {
			// nghttp2: END_STREAM before the declared body is a stream
			// error, raised before the frame reaches the application
			s.lastProcID = id
			s.writeRst(id, h2ProtocolError)
			s.markDirty()
			return 0
		}
		st = s.newStream(id, false)
		st.state = h2StateOpen
		st.contentLen = contentLength(fields)
		s.lastProcID = id
		s.hooks.onHeaders(st, h2HcatRequest, flags, fields)
		if st.destroyed {
			return 0
		}
		if end {
			s.remoteEnd(st)
		}
		return 0
	}
	if st.destroyed {
		return 0
	}
	if st.endRecv || st.state == h2StateClosed {
		s.streamError(id, h2StreamClosedErr)
		return 0
	}
	if !s.headersWithinLimits(st, fields, size) {
		s.streamError(id, h2EnhanceYourCalm)
		return 0
	}
	kind := h2KindTrailers
	if s.typ == h2SessionClient && (st.cat == h2HcatResponse || st.cat == h2HcatPushResponse) {
		kind = h2KindResponse
	}
	var hok bool
	if fields, hok = s.checkHeaders(fields, kind); !hok {
		s.streamError(id, h2ProtocolError)
		return 0
	}
	cat := h2HcatHeaders
	if s.typ == h2SessionClient && st.cat == h2HcatResponse {
		status := headerValue(fields, ":status")
		cat = h2HcatResponse
		if len(status) == 3 && status[0] == '1' && !end {
			// informational: next block is still a response
		} else {
			st.cat = h2HcatHeaders
		}
		st.contentLen = contentLength(fields)
	} else if s.typ == h2SessionClient && st.cat == h2HcatPushResponse {
		cat = h2HcatPushResponse
		st.cat = h2HcatHeaders
		st.state = h2StateHalfClosedLocal
		st.contentLen = contentLength(fields)
	} else if !end {
		// HEADERS in the middle of a message that is not trailers
		if s.typ == h2SessionServer {
			s.streamError(id, h2ProtocolError)
			return 0
		}
	}
	s.hooks.onHeaders(st, cat, flags, fields)
	if st.destroyed {
		return 0
	}
	if end {
		s.remoteEnd(st)
	}
	return 0
}

func (s *h2Session) pendingMaxStreams() uint32 {
	v := s.local.maxConcurrentStreams
	for _, p := range s.pendingLocal {
		for _, e := range p.vals {
			if e.id == 3 && e.val < v {
				v = e.val
			}
		}
	}
	return v
}

// headersWithinLimits mirrors Http2Stream::AddHeader: a block may hold at
// most maxHeaderPairs fields and maxHeaderLen octets (name + value + 32
// each), the latter fixed from the local settings when the stream opened.
func (s *h2Session) headersWithinLimits(st *h2Stream, fields []hpack.HeaderField, size int64) bool {
	if len(fields) > s.maxHeaderPairs {
		return false
	}
	limit := int64(s.local.maxHeaderListSize)
	if st != nil {
		limit = st.maxHeaderLen
	}
	if limit > 16777215 {
		limit = 16777215
	}
	return size <= limit
}

func (s *h2Session) finishPushPromise(id, promised uint32, fields []hpack.HeaderField, size int64) int {
	parent := s.streams[id]
	if parent == nil || parent.destroyed || promised%2 != 0 || promised <= s.lastRecvID {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	s.lastRecvID = promised
	if s.goawaySent {
		s.writeRst(promised, h2RefusedStream)
		s.markDirty()
		return 0
	}
	reserved := 0
	for _, st := range s.streams {
		if st.state == h2StateReservedRemote {
			reserved++
		}
	}
	if reserved >= s.maxReservedRemote {
		s.writeRst(promised, h2Cancel)
		s.markDirty()
		return 0
	}
	var pok bool
	if fields, pok = s.checkHeaders(fields, h2KindRequest); !pok {
		s.writeRst(promised, h2ProtocolError)
		s.markDirty()
		return 0
	}
	st := s.newStream(promised, false)
	st.isPush = true
	st.state = h2StateReservedRemote
	st.cat = h2HcatPushResponse
	s.hooks.onHeaders(st, h2HcatRequest, 0, fields)
	return 0
}

func headerValue(fields []hpack.HeaderField, name string) string {
	for _, f := range fields {
		if f.Name == name {
			return f.Value
		}
	}
	return ""
}

func contentLength(fields []hpack.HeaderField) int64 {
	var v int64 = -1
	for _, f := range fields {
		if f.Name == "content-length" {
			n, ok := parseUint(f.Value)
			if !ok {
				return -1
			}
			v = n
		}
	}
	return v
}

func parseUint(s string) (int64, bool) {
	if s == "" {
		return 0, false
	}
	var n int64
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			return 0, false
		}
		n = n*10 + int64(c-'0')
	}
	return n, true
}

const (
	h2KindRequest = iota
	h2KindResponse
	h2KindTrailers
)

func isTokenChar(c byte) bool {
	switch {
	case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
		return true
	case c >= 'A' && c <= 'Z':
		return true
	}
	return strings.IndexByte("!#$%&'*+-.^_`|~", c) >= 0
}

// validHeaderName is nghttp2_check_header_name: a lower-case token.
func validHeaderName(n string) bool {
	if n == "" {
		return false
	}
	for i := 0; i < len(n); i++ {
		c := n[i]
		if c >= 'A' && c <= 'Z' || !isTokenChar(c) {
			return false
		}
	}
	return true
}

// validHeaderValue is nghttp2_check_header_value(_rfc9113).
func validHeaderValue(v string, strictWS bool) bool {
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c == 0 || c == '\r' || c == '\n' || (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	if strictWS && len(v) > 0 {
		if f, l := v[0], v[len(v)-1]; f == ' ' || f == '\t' || l == ' ' || l == '\t' {
			return false
		}
	}
	return true
}

func validPath(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		if c := v[i]; c <= 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func validAuthority(v string) bool {
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' {
			continue
		}
		if strings.IndexByte("-._~!$&'()*+,;=:%@[]", c) < 0 {
			return false
		}
	}
	return true
}

func validScheme(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		c := v[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			continue
		}
		if i > 0 && (c >= '0' && c <= '9' || c == '+' || c == '-' || c == '.') {
			continue
		}
		return false
	}
	return true
}

func validMethod(v string) bool {
	if v == "" {
		return false
	}
	for i := 0; i < len(v); i++ {
		if !isTokenChar(v[i]) {
			return false
		}
	}
	return true
}

// checkHeaders applies nghttp2's HTTP messaging checks (nghttp2_http.c) to
// a received header block, with Node's lenient on_invalid_header: a
// regular field whose name or value is malformed is dropped, while a bad
// pseudo-header, an upper-case name, a connection-specific field or a
// missing mandatory pseudo-header fails the stream (RST_STREAM with
// PROTOCOL_ERROR). It returns the fields to hand to JS.
func (s *h2Session) checkHeaders(fields []hpack.HeaderField, kind int) ([]hpack.HeaderField, bool) {
	out := fields[:0:0]
	var method, path, protocol string
	var hasMethod, hasPath, hasScheme, hasAuthority, hasStatus bool
	pseudoAllowed := kind != h2KindTrailers
	for _, f := range fields {
		if strings.HasPrefix(f.Name, ":") {
			if !pseudoAllowed {
				return nil, false
			}
			switch kind {
			case h2KindRequest:
				switch f.Name {
				case ":method":
					if hasMethod || !validMethod(f.Value) {
						return nil, false
					}
					hasMethod, method = true, f.Value
				case ":path":
					if hasPath || !validPath(f.Value) {
						return nil, false
					}
					hasPath, path = true, f.Value
				case ":scheme":
					if hasScheme || !validScheme(f.Value) {
						return nil, false
					}
					hasScheme = true
				case ":authority":
					if hasAuthority || !validAuthority(f.Value) {
						return nil, false
					}
					hasAuthority = true
				case ":protocol":
					if protocol != "" || s.local.enableConnectProtocol == 0 {
						return nil, false
					}
					protocol = f.Value
				default:
					return nil, false
				}
			case h2KindResponse:
				if f.Name != ":status" || hasStatus || len(f.Value) != 3 {
					return nil, false
				}
				for i := 0; i < 3; i++ {
					if f.Value[i] < '0' || f.Value[i] > '9' {
						return nil, false
					}
				}
				hasStatus = true
			}
			out = append(out, f)
			continue
		}
		pseudoAllowed = false
		if !validHeaderName(f.Name) {
			for i := 0; i < len(f.Name); i++ {
				if c := f.Name[i]; c >= 'A' && c <= 'Z' {
					return nil, false
				}
			}
			continue // ignored, as Node's on_invalid_header does
		}
		switch f.Name {
		case "connection", "keep-alive", "proxy-connection", "transfer-encoding", "upgrade":
			return nil, false
		case "te":
			if !strings.EqualFold(f.Value, "trailers") {
				return nil, false
			}
		case "host":
			if !validAuthority(f.Value) {
				return nil, false
			}
		}
		if !validHeaderValue(f.Value, s.strictFieldWS) {
			continue
		}
		out = append(out, f)
	}
	switch kind {
	case h2KindRequest:
		if !hasMethod {
			return nil, false
		}
		if method == "CONNECT" && protocol == "" {
			if !hasAuthority || hasPath || hasScheme {
				return nil, false
			}
			break
		}
		if !hasPath || !hasScheme {
			return nil, false
		}
		if path[0] != '/' && !(method == "OPTIONS" && path == "*") {
			return nil, false
		}
	case h2KindResponse:
		if !hasStatus {
			return nil, false
		}
	}
	return out, true
}

func (s *h2Session) handleSettings(flags byte, id uint32, p []byte) int {
	if id != 0 {
		s.connError(h2ProtocolError, ngErrProto)
		return 0
	}
	if flags&h2FlagAck != 0 {
		if len(p) != 0 {
			s.connError(h2FrameSizeError, ngErrFrameSizeError)
			return 0
		}
		if len(s.pendingLocal) == 0 {
			s.connError(h2ProtocolError, ngErrProto)
			return 0
		}
		ps := s.pendingLocal[0]
		s.pendingLocal = s.pendingLocal[1:]
		for _, v := range ps.vals {
			if v.id == 4 {
				// shift each stream by what its own window started from:
				// one opened after this SETTINGS went out already has it
				for _, st := range s.streams {
					st.recvWindow += int64(v.val) - int64(st.recvInit)
					st.recvInit = v.val
				}
			}
			if v.id == 1 {
				s.dec.SetMaxDynamicTableSize(v.val)
			}
			s.local.apply(v.id, v.val)
		}
		s.hooks.onSettingsAck(ps, true)
		return 0
	}
	if len(p)%6 != 0 {
		s.connError(h2FrameSizeError, ngErrFrameSizeError)
		return 0
	}
	if len(p)/6 > s.maxSettingsEntries {
		s.connError(h2EnhanceYourCalm, ngErrFlooded)
		return 0
	}
	if !s.gotRemoteSettings {
		// nghttp2: until the peer's first SETTINGS, MAX_CONCURRENT_STREAMS
		// is assumed to be 100; the first SETTINGS resets it to unlimited
		// unless it carries a value.
		s.gotRemoteSettings = true
		s.remote.maxConcurrentStreams = 0xffffffff
	}
	for i := 0; i+6 <= len(p); i += 6 {
		sid := binary.BigEndian.Uint16(p[i:])
		v := binary.BigEndian.Uint32(p[i+2:])
		switch sid {
		case 2:
			if v > 1 || (v == 1 && s.typ == h2SessionClient && false) {
				s.connError(h2ProtocolError, ngErrProto)
				return 0
			}
			if s.typ == h2SessionClient && v != 0 {
				// servers must not send ENABLE_PUSH=1, nghttp2 tolerates 0 only
				s.connError(h2ProtocolError, ngErrProto)
				return 0
			}
		case 4:
			if v > h2MaxWindow {
				s.connError(h2FlowControlError, ngErrFlowControl)
				return 0
			}
			delta := int64(v) - int64(s.remote.initialWindowSize)
			for _, st := range s.streams {
				st.sendWindow += delta
				if st.sendWindow > h2MaxWindow {
					s.connError(h2FlowControlError, ngErrFlowControl)
					return 0
				}
			}
		case 5:
			if v < h2DefaultMaxFrame || v > 1<<24-1 {
				s.connError(h2ProtocolError, ngErrProto)
				return 0
			}
		case 8:
			if v > 1 || (s.remote.enableConnectProtocol == 1 && v == 0) {
				s.connError(h2ProtocolError, ngErrProto)
				return 0
			}
		case 1:
			s.enc.SetMaxDynamicTableSizeLimit(v)
		}
		s.remote.apply(sid, v)
	}
	s.writeFrame(h2FrameSettings, h2FlagAck, 0, nil)
	s.rescheduleAll()
	s.startWaiting()
	s.hooks.onSettings()
	return 0
}
