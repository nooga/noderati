package host

// http2_binding.go exposes http2_engine.go to JS as
// globalThis.__noderatiHttp2Binding, shaped after Node's
// internalBinding('http2') so that http2.js (a port of Node's
// lib/internal/http2/core.js) needs few changes:
//
//	binding.Session(type, options)     -> session handle
//	binding.setCallbackFunctions(...)  -> the eleven JS callbacks core.js
//	                                      registers, called with `this` set
//	                                      to a session or stream handle
//	binding.packSettings(entries)      -> Buffer
//	binding.nghttp2ErrorString(code)   -> string
//
// The session handle never touches a socket: it calls this.onflush(buf)
// with bytes to write and expects this.afterWrite() once they have been
// written, and gets the peer's bytes through receive(buf). Outbound
// frames are serialized lazily, in a send() that the handle asks JS to
// schedule through this.onschedule() (Node's MaybeScheduleWrite, which
// also defers to setImmediate).

import (
	"strings"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
	"golang.org/x/net/http2/hpack"
)

var h2CallbackNames = []string{
	"onSessionInternalError", "onPriority", "onSettings", "onPing",
	"onSessionHeaders", "onFrameError", "onGoawayData", "onAltSvc",
	"onOrigin", "onStreamTrailers", "onStreamClose",
}

type h2Binding struct {
	vm  *vm.VM
	rt  runtime.AsyncRuntime
	cbs map[string]vm.Value
}

type h2Host struct {
	b           *h2Binding
	s           *h2Session
	obj         *vm.PlainObject
	inflight    int
	pendingDone [][]h2Completion
	graceful    bool
}

func (h *h2Host) self() vm.Value { return vm.NewValueFromPlainObject(h.obj) }

func (h *h2Host) call(name string, this vm.Value, args ...vm.Value) vm.Value {
	fn, ok := h.b.cbs[name]
	if !ok || !fn.IsCallable() {
		return vm.Undefined
	}
	r, err := h.b.vm.Call(fn, this, args)
	if err != nil {
		reportUncaughtCallbackException(h.b.vm, err)
		return vm.Undefined
	}
	return r
}

func (h *h2Host) method(name string, args ...vm.Value) {
	fn, ok := h.obj.Get(name)
	if !ok || !fn.IsCallable() {
		return
	}
	if _, err := h.b.vm.Call(fn, h.self(), args); err != nil {
		reportUncaughtCallbackException(h.b.vm, err)
	}
}

func callValue(vmInst *vm.VM, cb any, args ...vm.Value) {
	v, ok := cb.(vm.Value)
	if !ok || !v.IsCallable() {
		return
	}
	if _, err := vmInst.Call(v, vm.Undefined, args); err != nil {
		reportUncaughtCallbackException(vmInst, err)
	}
}

func (h *h2Host) streamObj(st *h2Stream) *vm.PlainObject {
	if st.host == nil {
		st.host = h.newStreamObject(st)
	}
	return st.host.(*vm.PlainObject)
}

func strArray(vals []string) vm.Value {
	out := make([]vm.Value, len(vals))
	for i, v := range vals {
		out[i] = vm.NewString(v)
	}
	return vm.NewArrayWithArgs(out)
}

// ---- h2Hooks -------------------------------------------------------

func (h *h2Host) onHeaders(st *h2Stream, cat int, flags byte, hdrs []hpack.HeaderField) {
	pairs := make([]string, 0, 2*len(hdrs))
	var sensitive []string
	for _, f := range hdrs {
		if f.Name == "" {
			continue
		}
		pairs = append(pairs, fromLatin1(f.Name), fromLatin1(f.Value))
		if f.Sensitive {
			sensitive = append(sensitive, f.Name)
		}
	}
	so := h.streamObj(st)
	h.call("onSessionHeaders", h.self(), vm.NewValueFromPlainObject(so),
		vm.NumberValue(float64(st.id)), vm.NumberValue(float64(cat)),
		vm.NumberValue(float64(flags)), strArray(pairs), strArray(sensitive))
}

func (h *h2Host) streamCall(st *h2Stream, name string, args ...vm.Value) vm.Value {
	if st.host == nil {
		return vm.Undefined
	}
	so := st.host.(*vm.PlainObject)
	fn, ok := so.Get(name)
	if !ok || !fn.IsCallable() {
		return vm.Undefined
	}
	r, err := h.b.vm.Call(fn, vm.NewValueFromPlainObject(so), args)
	if err != nil {
		reportUncaughtCallbackException(h.b.vm, err)
	}
	return r
}

func (h *h2Host) onData(st *h2Stream, data []byte) {
	h.streamCall(st, "onread", wrapBuffer(h.b.vm, data))
}

func (h *h2Host) onEOF(st *h2Stream) {
	h.streamCall(st, "onread", vm.Null)
}

func (h *h2Host) onStreamClose(st *h2Stream, code uint32) {
	if st.host == nil || st.destroyed {
		h.s.destroyStream(st)
		return
	}
	r := h.call("onStreamClose", vm.NewValueFromPlainObject(st.host.(*vm.PlainObject)), vm.NumberValue(float64(code)))
	if r.Type() == vm.TypeBoolean && !r.IsTruthy() {
		h.s.destroyStream(st)
	}
}

func (h *h2Host) onTrailersReady(st *h2Stream) {
	if st.host == nil {
		return
	}
	h.call("onStreamTrailers", vm.NewValueFromPlainObject(st.host.(*vm.PlainObject)))
}

func (h *h2Host) onSettings() { h.call("onSettings", h.self()) }

func (h *h2Host) onSettingsAck(e *h2PendingSettings, ack bool) {
	d := float64(time.Since(e.sent).Nanoseconds()) / 1e6
	callValue(h.b.vm, e.cb, vm.BooleanValue(ack), vm.NumberValue(d))
}

func (h *h2Host) onPing(payload []byte) {
	h.call("onPing", h.self(), wrapBuffer(h.b.vm, payload))
}

func (h *h2Host) onPingAck(p *h2PendingPing, ack bool, payload []byte) {
	d := float64(time.Since(p.sent).Nanoseconds()) / 1e6
	pv := vm.Undefined
	if payload != nil {
		pv = wrapBuffer(h.b.vm, payload)
	}
	callValue(h.b.vm, p.cb, vm.BooleanValue(ack), vm.NumberValue(d), pv)
}

func (h *h2Host) onGoaway(code uint32, last uint32, opaque []byte) {
	ov := vm.Undefined
	if len(opaque) > 0 {
		ov = wrapBuffer(h.b.vm, opaque)
	}
	h.call("onGoawayData", h.self(), vm.NumberValue(float64(code)), vm.NumberValue(float64(last)), ov)
}

func (h *h2Host) onPriority(id, parent uint32, weight int, exclusive bool) {
	h.call("onPriority", h.self(), vm.NumberValue(float64(id)), vm.NumberValue(float64(parent)),
		vm.NumberValue(float64(weight)), vm.BooleanValue(exclusive))
}

func (h *h2Host) onAltSvc(id uint32, origin, value string) {
	h.call("onAltSvc", h.self(), vm.NumberValue(float64(id)), vm.NewString(origin), vm.NewString(value))
}

func (h *h2Host) onOrigin(origins []string) {
	h.call("onOrigin", h.self(), strArray(origins))
}

func (h *h2Host) onFrameError(id uint32, typ byte, code uint32) {
	h.call("onFrameError", h.self(), vm.NumberValue(float64(id)), vm.NumberValue(float64(typ)), vm.NumberValue(float64(code)))
}

func (h *h2Host) onError(code int, custom string) {
	cv := vm.Null
	if custom != "" {
		cv = vm.NewString(custom)
	}
	// noderati: report in the I/O phase, as Node does after the read
	// callback returns, so 'stream' events already queued on nextTick run
	// before the session is destroyed.
	scheduleIO(h.b.rt, func() {
		h.call("onSessionInternalError", h.self(), vm.NumberValue(float64(code)), cv)
	})
}

func (h *h2Host) flush(data []byte, done []h2Completion) {
	h.inflight++
	h.pendingDone = append(h.pendingDone, done)
	h.method("onflush", wrapBuffer(h.b.vm, data))
}

func (h *h2Host) scheduleSend() {
	h.method("onschedule")
}

// afterWrite runs when JS reports that one flushed buffer hit the socket.
func (h *h2Host) afterWrite() {
	if h.inflight > 0 {
		h.inflight--
	}
	if len(h.pendingDone) > 0 {
		done := h.pendingDone[0]
		h.pendingDone = h.pendingDone[1:]
		for _, c := range done {
			callValue(h.b.vm, c.data)
		}
	}
	h.maybeGracefulDone()
}

func (h *h2Host) hasPendingData() bool {
	return h.inflight > 0 || h.s.out.Len() > 0 || len(h.s.order) > 0 || h.s.sendScheduled
}

func (h *h2Host) maybeGracefulDone() {
	if !h.graceful || h.s.destroyed {
		return
	}
	if h.hasPendingData() || len(h.s.streams) > 0 {
		return
	}
	h.graceful = false
	h.method("ongracefulclosecomplete")
}

// ---- header lists --------------------------------------------------

// parseNgHeaders decodes the "name\0value\0flags" list built by
// util.js's buildNgHeaderString.
func parseNgHeaders(v vm.Value) []hpack.HeaderField {
	var s string
	if v.IsArray() {
		arr := v.AsArray()
		if arr.Length() > 0 {
			s = arr.Get(0).ToString()
		}
	} else if v.IsString() {
		s = v.ToString()
	}
	if s == "" {
		return nil
	}
	// name \0 value \0 flag-byte, repeated: the flag is one raw char
	// (NGHTTP2_NV_FLAG_NONE is itself \0), not a \0-terminated field
	var out []hpack.HeaderField
	for len(s) > 0 {
		i := strings.IndexByte(s, 0)
		if i < 0 {
			break
		}
		name := s[:i]
		s = s[i+1:]
		j := strings.IndexByte(s, 0)
		if j < 0 {
			break
		}
		f := hpack.HeaderField{Name: toLatin1(name), Value: toLatin1(s[:j])}
		s = s[j+1:]
		if len(s) > 0 {
			f.Sensitive = s[0] == 1
			s = s[1:]
		}
		out = append(out, f)
	}
	return out
}

// toLatin1 narrows a JS string to one byte per UTF-16 unit, as V8's
// WriteOneByte does when Node hands header strings to nghttp2.
func toLatin1(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return s
	}
	b := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xffff {
			// a surrogate pair: two UTF-16 units
			r -= 0x10000
			b = append(b, byte(0xd800+(r>>10)), byte(0xdc00+(r&0x3ff)))
			continue
		}
		b = append(b, byte(r))
	}
	return string(b)
}

// fromLatin1 widens received header bytes into a JS string, one code
// point per byte (Node's OneByteString).
func fromLatin1(s string) string {
	ascii := true
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return s
	}
	r := make([]rune, len(s))
	for i := 0; i < len(s); i++ {
		r[i] = rune(s[i])
	}
	return string(r)
}

func settingsEntries(v vm.Value) []h2Setting {
	if !v.IsArray() {
		return nil
	}
	arr := v.AsArray()
	var out []h2Setting
	for i := 0; i+1 < arr.Length(); i += 2 {
		out = append(out, h2Setting{id: uint16(arr.Get(i).ToFloat()), val: uint32(arr.Get(i + 1).ToFloat())})
	}
	return out
}

func settingsArray(s *h2Settings) vm.Value {
	vals := []vm.Value{
		vm.NumberValue(float64(s.headerTableSize)),
		vm.NumberValue(float64(s.enablePush)),
		vm.NumberValue(float64(s.initialWindowSize)),
		vm.NumberValue(float64(s.maxFrameSize)),
		vm.NumberValue(float64(s.maxConcurrentStreams)),
		vm.NumberValue(float64(s.maxHeaderListSize)),
		vm.NumberValue(float64(s.enableConnectProtocol)),
	}
	for _, c := range s.custom {
		vals = append(vals, vm.NumberValue(float64(c.id)), vm.NumberValue(float64(c.val)))
	}
	return vm.NewArrayWithArgs(vals)
}

func numOpt(o *vm.PlainObject, key string) (float64, bool) {
	if o == nil {
		return 0, false
	}
	v, ok := o.Get(key)
	if !ok || !v.IsNumber() {
		return 0, false
	}
	return v.ToFloat(), true
}

// ---- session handle ------------------------------------------------

func (b *h2Binding) newSession(typ int, opts *vm.PlainObject) *h2Host {
	h := &h2Host{b: b}
	h.s = newH2Session(typ, h)
	s := h.s
	if v, ok := numOpt(opts, "maxDeflateDynamicTableSize"); ok {
		s.enc.SetMaxDynamicTableSizeLimit(uint32(v))
	}
	if v, ok := numOpt(opts, "maxReservedRemoteStreams"); ok {
		s.maxReservedRemote = int(v)
	}
	if v, ok := numOpt(opts, "maxSendHeaderBlockLength"); ok {
		s.maxSendHeaderBlock = int(v)
	}
	if v, ok := numOpt(opts, "peerMaxConcurrentStreams"); ok {
		s.remote.maxConcurrentStreams = uint32(v)
	}
	if v, ok := numOpt(opts, "maxHeaderListPairs"); ok {
		if v < 4 {
			v = 4
		}
		s.maxHeaderPairs = int(v)
	}
	if v, ok := numOpt(opts, "maxOutstandingPings"); ok {
		s.maxPings = int(v)
	}
	if v, ok := numOpt(opts, "maxOutstandingSettings"); ok {
		if v < 1 {
			v = 1
		}
		s.maxSettingsQ = int(v)
	}
	if v, ok := numOpt(opts, "maxSettings"); ok {
		s.maxSettingsEntries = int(v)
	}
	if v, ok := numOpt(opts, "maxSessionInvalidFrames"); ok {
		s.maxInvalidFrames = uint32(v)
	}
	if v, ok := numOpt(opts, "maxSessionRejectedStreams"); ok {
		s.maxRejectedStreams = uint32(v)
	}
	if v, ok := numOpt(opts, "streamResetRate"); ok {
		s.streamResetRate = int(v)
	}
	if v, ok := numOpt(opts, "strictFieldWhitespaceValidation"); ok {
		s.strictFieldWS = v == 0
	}
	if v, ok := numOpt(opts, "streamResetBurst"); ok {
		s.streamResetBurst = int(v)
	}
	h.obj = h.buildSessionObject()
	return h
}

func (h *h2Host) buildSessionObject() *vm.PlainObject {
	vmInst := h.b.vm
	s := h.s
	obj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	fn := func(name string, arity int, f func(args []vm.Value) vm.Value) {
		obj.SetOwn(name, vm.NewNativeFunction(arity, true, name, func(args []vm.Value) (vm.Value, error) {
			return f(args), nil
		}))
	}
	fn("receive", 1, func(args []vm.Value) vm.Value {
		data := append([]byte(nil), valueToBytes(vmInst, argAt(args, 0))...)
		rc := s.receive(data)
		if rc < 0 && !s.destroyed {
			h.onError(rc, "")
		}
		return vm.NumberValue(float64(rc))
	})
	fn("send", 0, func(args []vm.Value) vm.Value {
		s.send()
		h.maybeGracefulDone()
		return vm.Undefined
	})
	fn("afterWrite", 0, func(args []vm.Value) vm.Value {
		h.afterWrite()
		return vm.Undefined
	})
	fn("settings", 2, func(args []vm.Value) vm.Value {
		if s.destroyed {
			return vm.BooleanValue(true)
		}
		return vm.BooleanValue(s.submitSettings(settingsEntries(argAt(args, 1)), argAt(args, 0)))
	})
	fn("ping", 2, func(args []vm.Value) vm.Value {
		var payload []byte
		if p := argAt(args, 0); p.AsTypedArray() != nil {
			payload = append([]byte(nil), valueToBytes(vmInst, p)...)
		}
		cb := argAt(args, 1)
		if !s.submitPing(payload, cb) {
			// Node: too many outstanding pings → canceled on next tick
			scheduleIO(h.b.rt, func() { callValue(vmInst, cb, vm.BooleanValue(false), vm.NumberValue(0)) })
			return vm.BooleanValue(false)
		}
		return vm.BooleanValue(true)
	})
	fn("goaway", 3, func(args []vm.Value) vm.Value {
		var opaque []byte
		if p := argAt(args, 2); p.AsTypedArray() != nil {
			opaque = append([]byte(nil), valueToBytes(vmInst, p)...)
		}
		s.submitGoaway(uint32(argAt(args, 0).ToFloat()), int64(argAt(args, 1).ToFloat()), opaque)
		return vm.Undefined
	})
	fn("request", 5, func(args []vm.Value) vm.Value {
		fields := parseNgHeaders(argAt(args, 0))
		opts := int(argAt(args, 1).ToFloat())
		st, rc := s.submitRequest(fields, opts)
		if rc < 0 {
			return vm.NumberValue(float64(rc))
		}
		parent := uint32(argAt(args, 2).ToFloat())
		if parent == st.id {
			// self dependency
			s.destroyStream(st)
			return vm.NumberValue(ngErrInvalidArgument)
		}
		return vm.NewValueFromPlainObject(h.streamObj(st))
	})
	fn("altsvc", 3, func(args []vm.Value) vm.Value {
		s.submitAltSvc(uint32(argAt(args, 0).ToFloat()), argAt(args, 1).ToString(), argAt(args, 2).ToString())
		return vm.Undefined
	})
	fn("origin", 2, func(args []vm.Value) vm.Value {
		str := argAt(args, 0).ToString()
		parts := strings.Split(strings.TrimSuffix(str, "\x00"), "\x00")
		s.submitOrigin(parts)
		return vm.Undefined
	})
	fn("setNextStreamID", 1, func(args []vm.Value) vm.Value {
		id := uint32(argAt(args, 0).ToFloat())
		if id < s.nextStreamID || (id%2 == 0) != (s.typ == h2SessionServer) {
			return vm.BooleanValue(false)
		}
		s.nextStreamID = id
		return vm.BooleanValue(true)
	})
	fn("setLocalWindowSize", 1, func(args []vm.Value) vm.Value {
		s.setLocalWindowSize(int64(argAt(args, 0).ToFloat()))
		return vm.NumberValue(0)
	})
	fn("localSettings", 0, func(args []vm.Value) vm.Value { return settingsArray(&s.local) })
	fn("remoteSettings", 0, func(args []vm.Value) vm.Value { return settingsArray(&s.remote) })
	fn("refreshState", 0, func(args []vm.Value) vm.Value {
		vals := []vm.Value{
			vm.NumberValue(float64(s.recvTarget)),  // effectiveLocalWindowSize
			vm.NumberValue(float64(s.recvUnacked)), // effectiveRecvDataLength
			vm.NumberValue(float64(s.nextStreamID)),
			vm.NumberValue(float64(s.recvWindow)), // localWindowSize
			vm.NumberValue(float64(s.lastProcID)),
			vm.NumberValue(float64(s.sendWindow)),
			vm.NumberValue(float64(s.out.Len())),
			vm.NumberValue(float64(s.local.headerTableSize)),
			vm.NumberValue(float64(s.local.headerTableSize)),
		}
		return vm.NewArrayWithArgs(vals)
	})
	fn("destroy", 2, func(args []vm.Value) vm.Value {
		if s.destroyed {
			return vm.Undefined
		}
		code := uint32(argAt(args, 0).ToFloat())
		socketClosed := argAt(args, 1).IsTruthy()
		if !socketClosed {
			s.terminate(code)
			s.sendScheduled = false
			s.serializeAll()
			s.flushOut()
		}
		s.destroyed = true
		pings := s.pings
		s.pings = nil
		for _, p := range pings {
			p := p
			scheduleIO(h.b.rt, func() { callValue(vmInst, p.cb, vm.BooleanValue(false), vm.NumberValue(0)) })
		}
		h.method("ondone")
		return vm.Undefined
	})
	fn("setGracefulClose", 0, func(args []vm.Value) vm.Value {
		h.graceful = true
		return vm.Undefined
	})
	fn("hasPendingData", 0, func(args []vm.Value) vm.Value {
		return vm.BooleanValue(h.hasPendingData())
	})
	fn("updateChunksSent", 0, func(args []vm.Value) vm.Value {
		return vm.NumberValue(float64(s.chunksSent))
	})
	return obj
}

// ---- stream handle -------------------------------------------------

func (h *h2Host) newStreamObject(st *h2Stream) *vm.PlainObject {
	vmInst := h.b.vm
	s := h.s
	obj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	fn := func(name string, arity int, f func(args []vm.Value) vm.Value) {
		obj.SetOwn(name, vm.NewNativeFunction(arity, true, name, func(args []vm.Value) (vm.Value, error) {
			return f(args), nil
		}))
	}
	fn("id", 0, func(args []vm.Value) vm.Value { return vm.NumberValue(float64(st.id)) })
	fn("getAsyncId", 0, func(args []vm.Value) vm.Value { return vm.NumberValue(-1) })
	fn("destroy", 0, func(args []vm.Value) vm.Value {
		s.destroyStream(st)
		h.maybeGracefulDone()
		return vm.Undefined
	})
	fn("rstStream", 1, func(args []vm.Value) vm.Value {
		if st.destroyed {
			return vm.Undefined
		}
		s.submitRst(st, uint32(argAt(args, 0).ToFloat()))
		return vm.Undefined
	})
	fn("respond", 2, func(args []vm.Value) vm.Value {
		if st.destroyed {
			return vm.NumberValue(ngErrStreamClosed)
		}
		return vm.NumberValue(float64(s.submitResponse(st, parseNgHeaders(argAt(args, 0)), int(argAt(args, 1).ToFloat()))))
	})
	fn("info", 1, func(args []vm.Value) vm.Value {
		if st.destroyed {
			return vm.NumberValue(ngErrStreamClosed)
		}
		return vm.NumberValue(float64(s.submitInfo(st, parseNgHeaders(argAt(args, 0)))))
	})
	fn("trailers", 1, func(args []vm.Value) vm.Value {
		if st.destroyed {
			return vm.NumberValue(ngErrStreamClosed)
		}
		return vm.NumberValue(float64(s.submitTrailers(st, parseNgHeaders(argAt(args, 0)))))
	})
	fn("pushPromise", 2, func(args []vm.Value) vm.Value {
		if st.destroyed {
			return vm.NumberValue(ngErrStreamClosed)
		}
		ns, rc := s.submitPushPromise(st, parseNgHeaders(argAt(args, 0)), int(argAt(args, 1).ToFloat()))
		if rc < 0 {
			return vm.NumberValue(float64(rc))
		}
		return vm.NewValueFromPlainObject(h.streamObj(ns))
	})
	fn("priority", 4, func(args []vm.Value) vm.Value {
		if st.destroyed {
			return vm.NumberValue(0)
		}
		parent := uint32(argAt(args, 0).ToFloat())
		if parent == st.id {
			return vm.NumberValue(ngErrInvalidArgument)
		}
		if !argAt(args, 3).IsTruthy() {
			s.submitPriority(st, parent, int(argAt(args, 1).ToFloat()), argAt(args, 2).IsTruthy())
		}
		return vm.NumberValue(0)
	})
	fn("refreshState", 0, func(args []vm.Value) vm.Value {
		localClose, remoteClose := 0, 0
		if st.endSent || st.state == h2StateClosed {
			localClose = 1
		}
		if st.endRecv || st.state == h2StateClosed {
			remoteClose = 1
		}
		vals := []vm.Value{
			vm.NumberValue(float64(st.state)),
			vm.NumberValue(float64(st.weight)),
			vm.NumberValue(0),
			vm.NumberValue(float64(localClose)),
			vm.NumberValue(float64(remoteClose)),
			vm.NumberValue(float64(st.recvWindow)),
		}
		return vm.NewArrayWithArgs(vals)
	})
	fn("readStart", 0, func(args []vm.Value) vm.Value {
		if st.destroyed {
			return vm.NumberValue(0)
		}
		st.reading = true
		n := st.pausedConsumed
		st.pausedConsumed = 0
		s.consumeStream(st, n)
		return vm.NumberValue(0)
	})
	fn("readStop", 0, func(args []vm.Value) vm.Value {
		st.reading = false
		return vm.NumberValue(0)
	})
	fn("writeData", 2, func(args []vm.Value) vm.Value {
		data := append([]byte(nil), valueToBytes(vmInst, argAt(args, 0))...)
		cb := argAt(args, 1)
		if s.write(st, data, cb) < 0 {
			return vm.NumberValue(-4095) // UV_EOF
		}
		return vm.NumberValue(0)
	})
	fn("shutdown", 0, func(args []vm.Value) vm.Value {
		if st.destroyed {
			return vm.NumberValue(-32) // UV_EPIPE
		}
		s.shutdown(st)
		return vm.NumberValue(1)
	})
	fn("writeQueueSize", 0, func(args []vm.Value) vm.Value { return vm.NumberValue(float64(st.outLen)) })
	return obj
}

// ---- module --------------------------------------------------------

var ngErrorStrings = map[int]string{
	-501: "Invalid argument",
	-502: "Out of buffer space",
	-503: "Unsupported SPDY version",
	-504: "Operation would block",
	-505: "Protocol error",
	-506: "Invalid frame octets",
	-507: "EOF",
	-508: "Data transfer deferred",
	-509: "No more Stream ID available",
	-510: "Stream was already closed or invalid",
	-511: "Stream is closing",
	-512: "The transmission is not allowed for this stream",
	-513: "Stream ID is invalid",
	-514: "Invalid stream state",
	-515: "Another DATA frame has already been deferred",
	-516: "request HEADERS is not allowed",
	-517: "GOAWAY has already been sent",
	-518: "Invalid header block",
	-519: "Invalid state",
	-521: "The user callback function failed due to the temporal error",
	-522: "The length of the frame is invalid",
	-523: "Header compression/decompression error",
	-524: "Flow control error",
	-525: "Insufficient buffer size given to function",
	-526: "Callback was paused by the application",
	-527: "Too many inflight SETTINGS",
	-528: "Server push is disabled by peer",
	-529: "DATA or HEADERS frame has already been submitted for the stream",
	-530: "The current session is closing",
	-531: "Invalid HTTP header field was received",
	-532: "Violation in HTTP messaging rule",
	-533: "Stream was refused",
	-534: "Internal error",
	-535: "Cancel",
	-536: "When a local endpoint expects to receive SETTINGS frame, it receives an other type of frame",
	-537: "SETTINGS frame contained more than the maximum allowed entries",
	-901: "Out of memory",
	-902: "The user callback function failed",
	-903: "Received bad client magic byte string",
	-904: "Flooding was detected in this HTTP/2 session, and it must be closed",
}

func installHTTP2Natives(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok || gt.AsPlainObject() == nil {
		return
	}
	b := &h2Binding{vm: vmInst, rt: vmInst.GetAsyncRuntime(), cbs: map[string]vm.Value{}}
	o := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	o.SetOwn("Session", vm.NewNativeFunction(2, false, "Session", func(args []vm.Value) (vm.Value, error) {
		var opts *vm.PlainObject
		if a := argAt(args, 1); a.Type() == vm.TypeObject {
			opts = a.AsPlainObject()
		}
		h := b.newSession(int(argAt(args, 0).ToFloat()), opts)
		return vm.NewValueFromPlainObject(h.obj), nil
	}))
	o.SetOwn("setCallbackFunctions", vm.NewNativeFunction(11, true, "setCallbackFunctions", func(args []vm.Value) (vm.Value, error) {
		for i, name := range h2CallbackNames {
			b.cbs[name] = argAt(args, i)
		}
		return vm.Undefined, nil
	}))
	o.SetOwn("packSettings", vm.NewNativeFunction(1, false, "packSettings", func(args []vm.Value) (vm.Value, error) {
		var out []byte
		for _, e := range settingsEntries(argAt(args, 0)) {
			out = append(out, byte(e.id>>8), byte(e.id), byte(e.val>>24), byte(e.val>>16), byte(e.val>>8), byte(e.val))
		}
		return wrapBuffer(vmInst, out), nil
	}))
	o.SetOwn("nghttp2ErrorString", vm.NewNativeFunction(1, false, "nghttp2ErrorString", func(args []vm.Value) (vm.Value, error) {
		code := int(argAt(args, 0).ToFloat())
		if msg, ok := ngErrorStrings[code]; ok {
			return vm.NewString(msg), nil
		}
		return vm.NewString("Unknown error code"), nil
	}))
	gt.AsPlainObject().SetOwn("__noderatiHttp2Binding", vm.NewValueFromPlainObject(o))
}
