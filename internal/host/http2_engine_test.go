package host

import (
	"bytes"
	"encoding/binary"
	"testing"

	"golang.org/x/net/http2/hpack"
)

// recHooks records what the engine reports, with no JS behind it.
type recHooks struct {
	out        bytes.Buffer
	errs       []int
	readOnOpen bool // start reading a stream as soon as its headers arrive
	streams    []*h2Stream
}

func (h *recHooks) onHeaders(st *h2Stream, cat int, flags byte, hdrs []hpack.HeaderField) {
	h.streams = append(h.streams, st)
	if h.readOnOpen {
		st.reading = true
	}
}
func (h *recHooks) onData(st *h2Stream, data []byte)                         {}
func (h *recHooks) onEOF(st *h2Stream)                                       {}
func (h *recHooks) onStreamClose(st *h2Stream, code uint32)                  {}
func (h *recHooks) onTrailersReady(st *h2Stream)                             {}
func (h *recHooks) onSettings()                                              {}
func (h *recHooks) onSettingsAck(entry *h2PendingSettings, ack bool)         {}
func (h *recHooks) onPing(payload []byte)                                    {}
func (h *recHooks) onPingAck(entry *h2PendingPing, ack bool, payload []byte) {}
func (h *recHooks) onGoaway(code uint32, last uint32, opaque []byte)         {}
func (h *recHooks) onPriority(id, parent uint32, weight int, exclusive bool) {}
func (h *recHooks) onAltSvc(id uint32, origin, value string)                 {}
func (h *recHooks) onOrigin(origins []string)                                {}
func (h *recHooks) onFrameError(id uint32, typ byte, code uint32)            {}
func (h *recHooks) onError(code int, custom string)                          { h.errs = append(h.errs, code) }
func (h *recHooks) flush(data []byte, done []h2Completion)                   { h.out.Write(data) }
func (h *recHooks) scheduleSend()                                            {}

// frames splits flushed output into (type, flags, id, payload) records.
type rawFrame struct {
	typ, flags byte
	id         uint32
	payload    []byte
}

func parseFrames(b []byte) []rawFrame {
	var out []rawFrame
	for len(b) >= 9 {
		n := int(b[0])<<16 | int(b[1])<<8 | int(b[2])
		if len(b) < 9+n {
			break
		}
		out = append(out, rawFrame{b[3], b[4], binary.BigEndian.Uint32(b[5:9]) & 0x7fffffff, b[9 : 9+n]})
		b = b[9+n:]
	}
	return out
}

func h2frame(typ, flags byte, id uint32, payload []byte) []byte {
	b := []byte{byte(len(payload) >> 16), byte(len(payload) >> 8), byte(len(payload)), typ, flags, 0, 0, 0, 0}
	binary.BigEndian.PutUint32(b[5:], id)
	return append(b, payload...)
}

func requestHeaders(t *testing.T, id uint32) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := hpack.NewEncoder(&buf)
	for _, f := range []hpack.HeaderField{{Name: ":method", Value: "POST"}, {Name: ":path", Value: "/"},
		{Name: ":scheme", Value: "http"}, {Name: ":authority", Value: "x"}} {
		_ = enc.WriteField(f)
	}
	return h2frame(h2FrameHeaders, h2FlagEndHeaders, id, buf.Bytes())
}

// The shape of test-http2-misbehaving-flow-control: the server's stream
// window is 18 and a peer that ignores it sends six 18-byte DATA frames
// in one write. Whether the application had already started reading the
// stream (an earlier read delivered the HEADERS) used to decide the
// outcome: consuming per frame refilled the window between frames of the
// same buffer, so the overrun went unseen and the session hung. It must
// be a FLOW_CONTROL GOAWAY either way.
func TestH2FlowControlOverrunInOneRead(t *testing.T) {
	for _, reading := range []bool{false, true} {
		h := &recHooks{readOnOpen: reading}
		s := newH2Session(h2SessionServer, h)
		s.submitSettings([]h2Setting{{id: 4, val: 18}}, nil)
		s.send()
		h.out.Reset()

		first := append([]byte(h2ClientPreface), h2frame(h2FrameSettings, 0, 0, nil)...)
		first = append(first, requestHeaders(t, 13)...)
		if rc := s.receive(first); rc != 0 {
			t.Fatalf("reading=%v: receive headers: %d", reading, rc)
		}
		if len(h.streams) != 1 {
			t.Fatalf("reading=%v: want one stream, got %d", reading, len(h.streams))
		}
		var data []byte
		for i := 0; i < 6; i++ {
			data = append(data, h2frame(h2FrameData, 0, 13, []byte("hello\nhello\nhello\n"))...)
		}
		s.receive(data)

		goaway := false
		for _, f := range parseFrames(h.out.Bytes()) {
			if f.typ == h2FrameGoAway && binary.BigEndian.Uint32(f.payload[4:8]) == h2FlowControlError {
				goaway = true
			}
		}
		if !goaway {
			t.Errorf("reading=%v: no FLOW_CONTROL_ERROR GOAWAY sent", reading)
		}
		if len(h.errs) != 1 || h.errs[0] != ngErrProto {
			t.Errorf("reading=%v: session errors %v, want [%d] (Node's 'Protocol error')", reading, h.errs, ngErrProto)
		}
	}
}

// A stream opened after SETTINGS_INITIAL_WINDOW_SIZE was sent already
// uses the new size; the peer's ACK must not shift it a second time
// (test-http2-window-size with a small initialWindowSize).
func TestH2InitialWindowAckDoesNotShiftNewStreamsTwice(t *testing.T) {
	h := &recHooks{}
	s := newH2Session(h2SessionServer, h)
	s.submitSettings([]h2Setting{{id: 4, val: 16}}, nil)
	s.send()
	in := append([]byte(h2ClientPreface), h2frame(h2FrameSettings, 0, 0, nil)...)
	in = append(in, requestHeaders(t, 1)...)
	in = append(in, h2frame(h2FrameSettings, h2FlagAck, 0, nil)...)
	if rc := s.receive(in); rc != 0 {
		t.Fatalf("receive: %d", rc)
	}
	if len(h.streams) != 1 {
		t.Fatalf("want one stream, got %d", len(h.streams))
	}
	if got := h.streams[0].recvWindow; got != 16 {
		t.Errorf("stream window after ACK = %d, want 16", got)
	}
	s.receive(h2frame(h2FrameData, 0, 1, make([]byte, 16)))
	if len(h.errs) != 0 {
		t.Errorf("a full-window DATA frame raised %v", h.errs)
	}
}
