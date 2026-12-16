package host

import (
	"context"
	"crypto/tls"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
)

// http_server.go implements node:http's server-side API (createServer/
// Server/IncomingMessage[server-side]/ServerResponse) on top of Go's own
// net/http.Server, the same deliberate deviation from Node's own
// architecture that http.go's client half already documents at its top:
// Node builds http.Server on net.Server's raw sockets it manages itself;
// this builds it on Go's net/http, which already gets HTTP/1.1 framing
// right, rather than re-parsing that protocol by hand over our own
// net.Server (net.go), which stays client-only. The two server halves
// (this file and a future net.createServer) are independent
// implementations, not layered on each other - matching the client side's
// existing http-on-net/http.Client vs net-on-net.Dial split.
//
// Added to get real Connect/Koa apps (`app.listen(port)`) running - see
// docs/real-node-plan.md's real-node-plan entry for this round.

// headerValuesFromValue reads a header value passed to setHeader()/
// writeHead() - a plain string in the common case, or an array of strings
// for a multi-value header like Set-Cookie, real Node's own contract for
// both. v.IsArray() is checked before ever calling v.AsArray() - unlike
// AsTypedArray's own nil-safe check, AsArray() panics on anything but
// TypeArray exactly, and setHeader("X-Test", "yes")'s plain-string value
// is by far the more common call shape, not the exceptional one.
func headerValuesFromValue(v vm.Value) []string {
	if !v.IsArray() {
		return []string{v.ToString()}
	}
	arr := v.AsArray()
	vals := make([]string, arr.Length())
	for i := 0; i < arr.Length(); i++ {
		vals[i] = arr.Get(i).ToString()
	}
	return vals
}

// srvWriteItem is one entry in a ServerResponse's write queue: enqueued
// synchronously by write()/end()/flushHeaders() (native calls running on
// the VM's own thread) and drained by the one background goroutine
// net/http spawned to run this request's handler - mirroring http.go's
// doHTTPRequest bodyCh pattern in reverse, for the same reason: a native
// call must never block the VM thread on network I/O it doesn't control
// the pace of.
type srvWriteItem struct {
	data  []byte
	isEnd bool
	cb    vm.Value

	// headerSnapshot/status are set only on the one item that transitions
	// headersSent from false to true (see markHeadersSent) - a full copy
	// of whatever the Go-side header map held at that instant, so a caller
	// that (incorrectly, post-send) mutates headers afterwards can't race
	// with what the draining goroutine is about to write.
	headerSnapshot http.Header
	status         int
}

// httpServerState is the Go-side half of a Server - obj (the JS-visible
// EventEmitter) never reaches back into this except through the native
// closures buildHTTPServerObject installs, matching socketState's own
// contract in net.go.
type httpServerState struct {
	vmInst *vm.VM
	rt     runtime.AsyncRuntime
	obj    *vm.PlainObject
	self   vm.Value

	mu        sync.Mutex
	listener  net.Listener
	goSrv     *http.Server
	listening bool

	tlsConf  *tls.Config                 // non-nil for https.Server
	conns    map[net.Conn]http.ConnState // live connections (ConnState hook)
	maxHdr   int
	unrefed  bool
	opHeld   bool
	pipeName string
	// diagnostics is the shim's object of diagnostics_channel publishers
	// (requestStart, responseFinish), called with request, response,
	// socket and server.
	diagnostics vm.Value
}

// publishDiagnostics calls one of the shim's diagnostics_channel
// publishers, if the shim passed them.
func (s *httpServerState) publishDiagnostics(name string, req, res, sock vm.Value) {
	if s.diagnostics.Type() != vm.TypeObject {
		return
	}
	fn, err := s.vmInst.GetProperty(s.diagnostics, name)
	if err != nil || !fn.IsCallable() {
		return
	}
	if _, err := s.vmInst.Call(fn, vm.Undefined, []vm.Value{req, res, sock, s.self}); err != nil {
		reportUncaughtCallbackException(s.vmInst, err)
	}
}

func (s *httpServerState) trackConn(c net.Conn, st http.ConnState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns == nil {
		s.conns = map[net.Conn]http.ConnState{}
	}
	switch st {
	case http.StateClosed, http.StateHijacked:
		delete(s.conns, c)
	default:
		s.conns[c] = st
	}
}

func (s *httpServerState) closeConns(idleOnly bool) {
	s.mu.Lock()
	var victims []net.Conn
	for c, st := range s.conns {
		if !idleOnly || st == http.StateIdle || st == http.StateNew {
			if idleOnly && st == http.StateNew {
				continue
			}
			victims = append(victims, c)
		}
	}
	s.mu.Unlock()
	for _, c := range victims {
		_ = c.Close()
	}
}

func (s *httpServerState) setOpLocked(want bool) {
	if want == s.opHeld {
		return
	}
	s.opHeld = want
	if want {
		s.rt.BeginExternalOp()
	} else {
		s.rt.EndExternalOp()
	}
}

func numProp(obj *vm.PlainObject, name string) (float64, bool) {
	v, ok := obj.Get(name)
	if !ok || !v.IsNumber() {
		return 0, false
	}
	return v.ToFloat(), true
}

func doHTTPCreateServer(vmInst *vm.VM, requestListener vm.Value, opts *vm.PlainObject) vm.Value {
	obj := newEventEmitterObject(vmInst)
	self := vm.NewValueFromPlainObject(obj)
	srv := &httpServerState{vmInst: vmInst, rt: vmInst.GetAsyncRuntime(), obj: obj, self: self}
	srv.maxHdr = getIntOpt(opts, "maxHeaderSize", 0)
	if opts != nil {
		srv.diagnostics, _ = opts.GetOwn("__diagnostics")
		if v, ok := opts.GetOwn("secureContext"); ok {
			if ctx := secureCtxFromValue(v); ctx != nil {
				conf := &tls.Config{Certificates: ctx.certs, NextProtos: []string{"http/1.1"}}
				if getBoolOpt(opts, "requestCert", false) {
					conf.ClientAuth = tls.RequestClientCert
					if getBoolOpt(opts, "rejectUnauthorized", true) {
						conf.ClientAuth = tls.RequireAndVerifyClientCert
						conf.ClientCAs = ctx.roots
					}
				}
				srv.tlsConf = conf
			}
		}
	}
	obj.SetOwn("getConnections", vm.NewNativeFunction(1, false, "getConnections", func(args []vm.Value) (vm.Value, error) {
		srv.mu.Lock()
		n := len(srv.conns)
		srv.mu.Unlock()
		if len(args) > 0 && args[0].IsCallable() {
			cb := args[0]
			srv.rt.ScheduleNextTick(func() { callJSCallback(vmInst, cb, vm.Null, vm.NumberValue(float64(n))) })
		}
		return self, nil
	}))
	obj.SetOwn("closeAllConnections", vm.NewNativeFunction(0, false, "closeAllConnections", func(_ []vm.Value) (vm.Value, error) {
		srv.closeConns(false)
		return vm.Undefined, nil
	}))
	obj.SetOwn("closeIdleConnections", vm.NewNativeFunction(0, false, "closeIdleConnections", func(_ []vm.Value) (vm.Value, error) {
		srv.closeConns(true)
		return vm.Undefined, nil
	}))

	if requestListener.IsCallable() {
		addListener(vmInst, obj, "request", requestListener, false, false)
	}

	obj.SetOwn("listening", vm.False)
	obj.SetOwn("maxHeadersCount", vm.NumberValue(2000))

	obj.SetOwn("listen", vm.NewNativeFunction(0, true, "listen", func(args []vm.Value) (vm.Value, error) {
		return srv.doListen(args), nil
	}))
	obj.SetOwn("close", vm.NewNativeFunction(1, true, "close", func(args []vm.Value) (vm.Value, error) {
		var cb vm.Value = vm.Undefined
		for _, a := range args {
			if a.IsCallable() {
				cb = a
				break
			}
		}
		srv.doClose(cb)
		return self, nil
	}))
	obj.SetOwn("address", vm.NewNativeFunction(0, false, "address", func(_ []vm.Value) (vm.Value, error) {
		srv.mu.Lock()
		l := srv.listener
		pipe := srv.pipeName
		srv.mu.Unlock()
		if l == nil {
			return vm.Null, nil
		}
		if pipe != "" {
			return vm.NewString(pipe), nil
		}
		return addrObject(vmInst, l.Addr()), nil
	}))
	// setTimeout/ref/unref: real Node's Server exposes these too (undici's
	// own test harnesses and most app frameworks never call them), kept as
	// honest no-ops/self-returns rather than left missing entirely, same
	// spirit as socketObj's cork/uncork in net.go.
	obj.SetOwn("setTimeout", vm.NewNativeFunction(2, false, "setTimeout", func(args []vm.Value) (vm.Value, error) {
		for _, a := range args {
			if a.IsNumber() {
				obj.SetOwn("timeout", a)
			} else if a.IsCallable() {
				addListener(vmInst, obj, "timeout", a, false, false)
			}
		}
		return self, nil
	}))
	obj.SetOwn("ref", vm.NewNativeFunction(0, false, "ref", func(_ []vm.Value) (vm.Value, error) {
		srv.mu.Lock()
		srv.unrefed = false
		srv.setOpLocked(srv.listening)
		srv.mu.Unlock()
		return self, nil
	}))
	obj.SetOwn("unref", vm.NewNativeFunction(0, false, "unref", func(_ []vm.Value) (vm.Value, error) {
		srv.mu.Lock()
		srv.unrefed = true
		srv.setOpLocked(false)
		srv.mu.Unlock()
		return self, nil
	}))

	return self
}

// doListen parses listen()'s several real-Node overloads - listen(port),
// listen(port, cb), listen(port, host, cb), listen({port, host}, cb),
// listen(cb) (random port) - deliberately not supporting a pipe/UDS path
// argument (nothing in Connect/Koa's own listen() calls ever passes one).
// Binds synchronously, before returning, matching a real Go net.Listen
// call's own synchronous failure mode - EADDRINUSE must surface as an
// 'error' event, not a thrown exception, since Connect/Koa's own
// `app.listen(port)` callers never wrap that call in try/catch.
func (s *httpServerState) doListen(args []vm.Value) vm.Value {
	port := 0
	host := ""
	path := ""
	var cb vm.Value = vm.Undefined
	for i, a := range args {
		switch {
		case a.IsNumber():
			if i == 0 {
				port = int(a.ToFloat())
			}
		case a.IsCallable():
			cb = a
		case a.IsString():
			str := a.ToString()
			if n, err := strconv.Atoi(str); err == nil && i == 0 {
				port = n
			} else if i == 0 {
				path = str
			} else {
				host = str
			}
		default:
			if a.Type() == vm.TypeObject && i == 0 {
				o := a.AsPlainObject()
				if v, ok := o.GetOwn("port"); ok && v.IsNumber() {
					port = int(v.ToFloat())
				} else if ok && v.IsString() {
					port, _ = strconv.Atoi(v.ToString())
				}
				if v, ok := o.GetOwn("host"); ok && v.IsString() {
					host = v.ToString()
				}
				if v, ok := o.GetOwn("path"); ok && v.IsString() {
					path = v.ToString()
				}
			}
		}
	}

	if cb.IsCallable() {
		addListener(s.vmInst, s.obj, "listening", cb, true, false)
	}

	var ln net.Listener
	var err error
	errAddr := host
	if path != "" {
		ln, err = net.Listen("unix", path)
		errAddr = path
	} else {
		// Like Node, a hostname is resolved with dns.lookup (verbatim
		// order) and the server binds the first address: "localhost" is
		// ::1 where the system lists it first.
		if host != "" && net.ParseIP(host) == nil {
			if ips, lerr := net.DefaultResolver.LookupIP(context.Background(), "ip", host); lerr == nil && len(ips) > 0 {
				host = ips[0].String()
			}
		}
		ln, err = net.Listen("tcp", net.JoinHostPort(host, strconv.Itoa(port)))
		if errAddr == "" {
			errAddr = "::"
		}
	}
	if err != nil {
		info := netErrInfo(err, "listen")
		if info.code == "UNKNOWN" && strings.Contains(err.Error(), "address already in use") {
			info = &netErrorInfo{code: "EADDRINUSE", errno: -int(syscall.EADDRINUSE), syscall: "listen"}
		}
		s.rt.ScheduleNextTick(func() {
			var ev vm.Value
			if fn := jsNetInternal(s.vmInst, "uvExceptionWithHostPort"); fn.IsCallable() {
				ev, _ = s.vmInst.Call(fn, vm.Undefined, []vm.Value{info.toValue(s.vmInst), vm.NewString("listen"), vm.NewString(errAddr), vm.NumberValue(float64(port))})
			}
			if ev.IsUndefined() {
				ev = errorValueFromGo(s.vmInst, err)
			}
			emitOnObject(s.vmInst, s.obj, "error", ev)
		})
		return s.self
	}
	if s.tlsConf != nil {
		ln = tls.NewListener(ln, s.tlsConf)
	}

	goSrv := &http.Server{Handler: http.HandlerFunc(s.handleRequest), ConnState: s.trackConn, ErrorLog: log.New(io.Discard, "", 0)}
	if ms, ok := numProp(s.obj, "headersTimeout"); ok && ms > 0 {
		goSrv.ReadHeaderTimeout = time.Duration(ms) * time.Millisecond
	}
	if ms, ok := numProp(s.obj, "requestTimeout"); ok && ms > 0 {
		goSrv.ReadTimeout = time.Duration(ms) * time.Millisecond
	}
	if ms, ok := numProp(s.obj, "keepAliveTimeout"); ok {
		if ms > 0 {
			goSrv.IdleTimeout = time.Duration(ms) * time.Millisecond
		} else {
			goSrv.SetKeepAlivesEnabled(false)
		}
	}
	if s.maxHdr > 0 {
		goSrv.MaxHeaderBytes = s.maxHdr
	}
	s.mu.Lock()
	s.listener = ln
	s.goSrv = goSrv
	s.listening = true
	s.pipeName = path
	s.setOpLocked(!s.unrefed)
	s.mu.Unlock()

	go func() { _ = goSrv.Serve(ln) }()

	s.obj.SetOwn("listening", vm.True)
	s.rt.ScheduleNextTick(func() {
		emitOnObject(s.vmInst, s.obj, "listening")
	})
	return s.self
}

// jsNetInternal fetches a helper the net shim publishes (error shaping).
func jsNetInternal(vmInst *vm.VM, name string) vm.Value {
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok {
		return vm.Undefined
	}
	iv, ok := gt.AsPlainObject().Get("__noderatiNetInternals")
	if !ok || iv.Type() != vm.TypeObject {
		return vm.Undefined
	}
	fn, _ := iv.AsPlainObject().Get(name)
	return fn
}

func (s *httpServerState) doClose(cb vm.Value) {
	s.mu.Lock()
	goSrv := s.goSrv
	wasListening := s.listening
	s.listening = false
	s.mu.Unlock()
	s.obj.SetOwn("listening", vm.False)

	if goSrv == nil || !wasListening {
		s.rt.ScheduleNextTick(func() {
			emitOnObject(s.vmInst, s.obj, "close")
			if cb.IsCallable() {
				_, _ = s.vmInst.Call(cb, s.self, nil)
			}
		})
		return
	}

	go func() {
		err := goSrv.Shutdown(context.Background())
		s.mu.Lock()
		s.setOpLocked(false)
		s.mu.Unlock()
		s.rt.ScheduleNextTick(func() {
			emitOnObject(s.vmInst, s.obj, "close")
			if cb.IsCallable() {
				errArg := vm.Undefined
				if err != nil {
					errArg = errorValueFromGo(s.vmInst, err)
				}
				_, _ = s.vmInst.Call(cb, s.self, []vm.Value{errArg})
			}
		})
	}()
}

// handleRequest runs on one of Go's own net/http request goroutines - not
// the VM thread - for the whole lifetime of one HTTP request/response. It
// blocks (draining writeCh) until the JS side actually calls
// ServerResponse.end(), exactly mirroring how a real Node request handler
// keeps `res` alive until end() is called; the JS-visible 'request' event
// itself is only ever dispatched via ScheduleNextTick, never called
// directly from this goroutine, so it still only ever touches VM state on
// the VM's own thread.
func (s *httpServerState) handleRequest(w http.ResponseWriter, r *http.Request) {
	vmInst := s.vmInst
	rt := s.rt

	sockObj := newEventEmitterObject(vmInst)
	sockObj.SetOwn("writable", vm.True)
	sockObj.SetOwn("readable", vm.True)
	sockObj.SetOwn("destroyed", vm.False)
	if host, portStr, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		sockObj.SetOwn("remoteAddress", vm.NewString(host))
		if p, perr := strconv.Atoi(portStr); perr == nil {
			sockObj.SetOwn("remotePort", vm.NumberValue(float64(p)))
		}
	}
	sockSelf := vm.NewValueFromPlainObject(sockObj)

	reqObj, reqSelf := buildServerIncomingMessage(vmInst, r, sockSelf)
	if isUpgradeRequest(r) && s.handleUpgrade(w, r, reqObj, reqSelf) {
		return
	}
	writeCh := make(chan srvWriteItem, 64)
	resObj, resSelf := buildServerResponse(vmInst, sockSelf, writeCh)

	rt.ScheduleNextTick(func() {
		s.publishDiagnostics("responseCreated", reqSelf, resSelf, sockSelf)
		s.publishDiagnostics("requestStart", reqSelf, resSelf, sockSelf)
		emitOnObject(vmInst, s.obj, "request", reqSelf, resSelf)
	})

	go pumpServerRequestBody(vmInst, r, reqObj)

	for {
		var item srvWriteItem
		var open bool
		select {
		case item, open = <-writeCh:
		case <-r.Context().Done():
			// the client went away before end(): Node closes the
			// response; returning lets server.close() finish
			go func() {
				for range writeCh {
				}
			}()
			rt.ScheduleNextTick(func() {
				emitOnObject(vmInst, reqObj, "aborted")
				emitOnObject(vmInst, resObj, "close")
			})
			return
		}
		if !open {
			break
		}
		if item.headerSnapshot != nil {
			maps.Copy(w.Header(), item.headerSnapshot)
			if _, ok := w.Header()["Content-Type"]; !ok {
				// Node sends no Content-Type it was not given; a nil
				// value stops net/http sniffing one from the body.
				w.Header()["Content-Type"] = nil
			}
			w.WriteHeader(item.status)
		}
		if len(item.data) > 0 {
			_, _ = w.Write(item.data)
		}
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if item.cb.IsCallable() {
			cb := item.cb
			rt.ScheduleNextTick(func() {
				_, _ = vmInst.Call(cb, resSelf, nil)
			})
		}
		if item.isEnd {
			break
		}
	}

	rt.ScheduleNextTick(func() {
		emitOnObject(vmInst, resObj, "finish")
		s.publishDiagnostics("responseFinish", reqSelf, resSelf, sockSelf)
	})
}

// pumpServerRequestBody streams the incoming request body into reqObj -
// mirroring pumpHTTPResponseBody's exact shape (http.go) deliberately, the
// same real gap that round already fixed (a stream that looks done before
// its data actually arrived) would recur here otherwise. A GET/HEAD
// request's body is simply an immediate EOF, so this is a fast no-op in
// the common case.
func pumpServerRequestBody(vmInst *vm.VM, r *http.Request, stream *vm.PlainObject) {
	defer r.Body.Close()
	buf := make([]byte, 32*1024)
	for {
		n, err := r.Body.Read(buf)
		if n > 0 {
			chunk := make([]byte, n)
			copy(chunk, buf[:n])
			scheduleEmit(vmInst, stream, "data", wrapBuffer(vmInst, chunk))
		}
		if err != nil {
			stream.SetOwn("complete", vm.True)
			scheduleEmit(vmInst, stream, "end")
			return
		}
	}
}

// buildServerIncomingMessage builds the request-side IncomingMessage
// handed to a Server's 'request' listener. Built on newReadableStream
// (emitter.go) for the same reason buildIncomingMessage (http.go, the
// client-side response object) already is: a real Node IncomingMessage is
// always a Readable, so setEncoding/pipe/destroy come along for free
// instead of a second hand-rolled copy of the same gaps.
func buildServerIncomingMessage(vmInst *vm.VM, r *http.Request, socketSelf vm.Value) (*vm.PlainObject, vm.Value) {
	obj := newReadableStream(vmInst)
	self := vm.NewValueFromPlainObject(obj)

	obj.SetOwn("method", vm.NewString(r.Method))
	// req.url is path+query only, never an absolute URL - real Node's own
	// contract (Koa's ctx.path/ctx.query parse exactly this shape; an
	// absolute URL here breaks routing silently, no thrown error at all).
	obj.SetOwn("url", vm.NewString(r.URL.RequestURI()))

	proto := strings.TrimPrefix(r.Proto, "HTTP/")
	obj.SetOwn("httpVersion", vm.NewString(proto))
	major, minor := 1, 1
	if parts := strings.SplitN(proto, ".", 2); len(parts) == 2 {
		if n, err := strconv.Atoi(parts[0]); err == nil {
			major = n
		}
		if n, err := strconv.Atoi(parts[1]); err == nil {
			minor = n
		}
	}
	obj.SetOwn("httpVersionMajor", vm.NumberValue(float64(major)))
	obj.SetOwn("httpVersionMinor", vm.NumberValue(float64(minor)))

	headersObj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	raw := vm.NewArray()
	if r.Host != "" {
		// net/http lifts Host out of the header map; node keeps it there.
		headersObj.SetOwn("host", vm.NewString(r.Host))
		raw.AsArray().Append(vm.NewString("Host"))
		raw.AsArray().Append(vm.NewString(r.Host))
	}
	for k, vs := range r.Header {
		lk := strings.ToLower(k)
		if lk == "set-cookie" {
			arr := vm.NewArray()
			for _, v := range vs {
				arr.AsArray().Append(vm.NewString(v))
			}
			headersObj.SetOwn(lk, arr)
		} else {
			headersObj.SetOwn(lk, vm.NewString(strings.Join(vs, ", ")))
		}
		for _, v := range vs {
			raw.AsArray().Append(vm.NewString(k))
			raw.AsArray().Append(vm.NewString(v))
		}
	}
	if len(r.TransferEncoding) > 0 && r.Header.Get("Transfer-Encoding") == "" {
		// net/http lifts Transfer-Encoding out of the header map too;
		// body parsers (type-is's hasBody) look for it there.
		te := strings.Join(r.TransferEncoding, ", ")
		headersObj.SetOwn("transfer-encoding", vm.NewString(te))
		raw.AsArray().Append(vm.NewString("Transfer-Encoding"))
		raw.AsArray().Append(vm.NewString(te))
	}
	obj.SetOwn("headers", vm.NewValueFromPlainObject(headersObj))
	if _, ok := obj.GetOwn("rawHeaders"); !ok {
		obj.SetOwn("rawHeaders", raw)
	}

	obj.SetOwn("socket", socketSelf)
	obj.SetOwn("connection", socketSelf)
	obj.SetOwn("complete", vm.False)

	return obj, self
}

// buildServerResponse builds the ServerResponse handed to a Server's
// 'request' listener. headersSent/writableEnded/finished all flip
// synchronously, on the VM thread, inside the native call that first
// triggers them (writeHead/write/end/flushHeaders) - matching real Node's
// own contract that headersSent becomes true the instant _storeHeader
// runs, not once bytes actually reach the OS socket. This is what lets
// Koa's own respond() (lib/application.js), which checks
// `res.headersSent` synchronously between successive res.end()/
// res.setHeader() calls, see consistent answers without needing to wait
// on the background goroutine that actually drains writeCh at all.
func buildServerResponse(vmInst *vm.VM, socketSelf vm.Value, writeCh chan<- srvWriteItem) (*vm.PlainObject, vm.Value) {
	obj := newEventEmitterObject(vmInst)
	self := vm.NewValueFromPlainObject(obj)

	var mu sync.Mutex
	headers := http.Header{}
	statusCode := 200
	headersSent := false
	ended := false

	obj.SetOwn("statusCode", vm.NumberValue(200))
	obj.SetOwn("statusMessage", vm.NewString(""))
	obj.SetOwn("headersSent", vm.False)
	obj.SetOwn("writableEnded", vm.False)
	obj.SetOwn("finished", vm.False)
	obj.SetOwn("socket", socketSelf)

	currentStatus := func() int {
		mu.Lock()
		defer mu.Unlock()
		if v, ok := obj.GetOwn("statusCode"); ok && v.IsNumber() {
			statusCode = int(v.ToFloat())
		}
		return statusCode
	}

	// markHeadersSent flips headersSent exactly once and returns a
	// snapshot of the Go-side header map to hand to the one writeCh item
	// that will actually apply it - nil on every later call, so write()/
	// end() calls after the first never re-copy (or re-send) headers.
	markHeadersSent := func() http.Header {
		mu.Lock()
		defer mu.Unlock()
		if headersSent {
			return nil
		}
		headersSent = true
		snapshot := headers.Clone()
		return snapshot
	}

	setEnded := func() {
		mu.Lock()
		ended = true
		mu.Unlock()
	}
	isEnded := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return ended
	}

	setHeaderValues := func(name string, vals []string) {
		mu.Lock()
		headers.Del(name)
		for _, v := range vals {
			headers.Add(name, v)
		}
		mu.Unlock()
	}

	obj.SetOwn("setHeader", vm.NewNativeFunction(2, false, "setHeader", func(args []vm.Value) (vm.Value, error) {
		if len(args) < 2 {
			return self, nil
		}
		name := args[0].ToString()
		setHeaderValues(name, headerValuesFromValue(args[1]))
		return self, nil
	}))
	obj.SetOwn("appendHeader", vm.NewNativeFunction(2, false, "appendHeader", func(args []vm.Value) (vm.Value, error) {
		if len(args) < 2 {
			return self, nil
		}
		mu.Lock()
		headers.Add(args[0].ToString(), args[1].ToString())
		mu.Unlock()
		return self, nil
	}))
	obj.SetOwn("getHeader", vm.NewNativeFunction(1, false, "getHeader", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return vm.Undefined, nil
		}
		mu.Lock()
		v := headers.Get(args[0].ToString())
		mu.Unlock()
		if v == "" {
			return vm.Undefined, nil
		}
		return vm.NewString(v), nil
	}))
	obj.SetOwn("hasHeader", vm.NewNativeFunction(1, false, "hasHeader", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return vm.False, nil
		}
		mu.Lock()
		_, ok := headers[http.CanonicalHeaderKey(args[0].ToString())]
		mu.Unlock()
		return vm.BooleanValue(ok), nil
	}))
	obj.SetOwn("removeHeader", vm.NewNativeFunction(1, false, "removeHeader", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return vm.Undefined, nil
		}
		mu.Lock()
		headers.Del(args[0].ToString())
		mu.Unlock()
		return vm.Undefined, nil
	}))
	obj.SetOwn("getHeaders", vm.NewNativeFunction(0, false, "getHeaders", func(_ []vm.Value) (vm.Value, error) {
		out := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
		mu.Lock()
		for k, vs := range headers {
			out.SetOwn(strings.ToLower(k), vm.NewString(strings.Join(vs, ", ")))
		}
		mu.Unlock()
		return vm.NewValueFromPlainObject(out), nil
	}))
	obj.SetOwn("getHeaderNames", vm.NewNativeFunction(0, false, "getHeaderNames", func(_ []vm.Value) (vm.Value, error) {
		out := vm.NewArray()
		arr := out.AsArray()
		mu.Lock()
		for k := range headers {
			arr.Append(vm.NewString(strings.ToLower(k)))
		}
		mu.Unlock()
		return out, nil
	}))

	obj.SetOwn("writeHead", vm.NewNativeFunction(1, true, "writeHead", func(args []vm.Value) (vm.Value, error) {
		if isEnded() {
			return self, nil
		}
		if len(args) > 0 && args[0].IsNumber() {
			mu.Lock()
			statusCode = int(args[0].ToFloat())
			mu.Unlock()
			obj.SetOwn("statusCode", vm.NumberValue(float64(statusCode)))
		}
		idx := 1
		if len(args) > 1 && args[1].IsString() {
			msg := args[1].ToString()
			obj.SetOwn("statusMessage", vm.NewString(msg))
			idx = 2
		}
		if len(args) > idx && args[idx].Type() == vm.TypeObject {
			hobj := args[idx].AsPlainObject()
			for _, k := range hobj.OwnKeys() {
				if v, ok := hobj.GetOwn(k); ok {
					setHeaderValues(k, headerValuesFromValue(v))
				}
			}
		}
		if snap := markHeadersSent(); snap != nil {
			obj.SetOwn("headersSent", vm.True)
			writeCh <- srvWriteItem{headerSnapshot: snap, status: currentStatus()}
		}
		return self, nil
	}))
	obj.SetOwn("flushHeaders", vm.NewNativeFunction(0, false, "flushHeaders", func(_ []vm.Value) (vm.Value, error) {
		// end() already closed writeCh once ended - sending into it here
		// would panic ("send on closed channel"). Koa exposes flushHeaders()
		// as ctx.flushHeaders() (response.js), reachable from app code, not
		// just internally, so this guard is load-bearing, not defensive
		// boilerplate: found by the advisor's review, not by any test in
		// this round's own suite.
		if isEnded() {
			return vm.Undefined, nil
		}
		if snap := markHeadersSent(); snap != nil {
			obj.SetOwn("headersSent", vm.True)
			writeCh <- srvWriteItem{headerSnapshot: snap, status: currentStatus()}
		} else {
			writeCh <- srvWriteItem{}
		}
		return vm.Undefined, nil
	}))

	obj.SetOwn("write", vm.NewNativeFunction(1, true, "write", func(args []vm.Value) (vm.Value, error) {
		if isEnded() {
			// As Node's write_: ERR_STREAM_WRITE_AFTER_END to the callback
			// on the next tick. Node also emits it as 'error' while the
			// response isn't destroyed yet; it is by the time a later
			// turn writes, and this server can't tell that moment, so no
			// 'error' is emitted (lenient for a write in end()'s own turn).
			var cb vm.Value = vm.Undefined
			for _, a := range args[1:] {
				if a.IsCallable() {
					cb = a
					break
				}
			}
			errVal := newErrorWithProps(vmInst, "Error", "write after end", "code", "ERR_STREAM_WRITE_AFTER_END").(*simpleException).exception
			vmInst.GetAsyncRuntime().ScheduleNextTick(func() {
				if cb.IsCallable() {
					if _, err := vmInst.Call(cb, self, []vm.Value{errVal}); err != nil {
						reportUncaughtCallbackException(vmInst, err)
					}
				}
			})
			return vm.False, nil
		}
		var data []byte
		if len(args) > 0 && !args[0].IsUndefined() {
			data = valueToBytes(vmInst, args[0])
		}
		var cb vm.Value = vm.Undefined
		for _, a := range args[1:] {
			if a.IsCallable() {
				cb = a
				break
			}
		}
		item := srvWriteItem{data: data, cb: cb}
		if snap := markHeadersSent(); snap != nil {
			obj.SetOwn("headersSent", vm.True)
			item.headerSnapshot = snap
			item.status = currentStatus()
		}
		writeCh <- item
		return vm.True, nil
	}))

	obj.SetOwn("end", vm.NewNativeFunction(0, true, "end", func(args []vm.Value) (vm.Value, error) {
		if isEnded() {
			return self, nil
		}
		// Real Node's end() signature is end([chunk[, encoding]][, callback])
		// - up to three positional args, with an optional chunk followed by
		// an optional encoding *string* (not more data), then an optional
		// callback. The previous version scanned every argument and took
		// whichever non-callable one came *last* as the body - which is
		// exactly wrong the moment a caller passes an encoding, since that
		// encoding string (almost always "utf8", the very default Express's
		// own res.send() passes explicitly) would then silently overwrite
		// the real chunk as "the data to send". Found via real, unmodified
		// express: every res.send()/res.json() response body came back as
		// the literal four bytes "utf8" (Content-Length still correctly
		// reflected the real body's length, computed by Express itself
		// before ever calling end() - only the bytes actually written were
		// wrong) - a silent data-corruption bug, not a crash, so it would
		// have gone unnoticed without diffing the actual response body
		// against what was sent. A non-UTF-8 encoding argument is still an
		// honest, undocumented gap (valueToBytes always assumes UTF-8 for a
		// string chunk) - real Node's own default is "utf8" too, so every
		// real call site seen so far already matches this.
		var data []byte
		var cb vm.Value = vm.Undefined
		rest := args
		if len(rest) > 0 && rest[len(rest)-1].IsCallable() {
			cb = rest[len(rest)-1]
			rest = rest[:len(rest)-1]
		}
		if len(rest) > 0 && !rest[0].IsUndefined() && rest[0].Type() != vm.TypeNull {
			data = valueToBytes(vmInst, rest[0])
		}
		setEnded()
		obj.SetOwn("writableEnded", vm.True)
		obj.SetOwn("finished", vm.True)
		item := srvWriteItem{data: data, isEnd: true, cb: cb}
		if snap := markHeadersSent(); snap != nil {
			obj.SetOwn("headersSent", vm.True)
			item.headerSnapshot = snap
			item.status = currentStatus()
		}
		writeCh <- item
		close(writeCh)
		return self, nil
	}))

	return obj, self
}

func declareHTTPCreateServerNative(vmInst *vm.VM, obj *vm.PlainObject) {
	obj.SetOwn("__noderatiHTTPCreateServer", vm.NewNativeFunction(1, true, "__noderatiHTTPCreateServer", func(args []vm.Value) (vm.Value, error) {
		var requestListener vm.Value = vm.Undefined
		for _, a := range args {
			if a.IsCallable() {
				requestListener = a
				break
			}
		}
		var opts *vm.PlainObject
		for _, a := range args {
			if a.Type() == vm.TypeObject && !a.IsCallable() {
				opts = a.AsPlainObject()
				break
			}
		}
		return doHTTPCreateServer(vmInst, requestListener, opts), nil
	}))
}

func installHTTPServerNatives(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok {
		return
	}
	obj := gt.AsPlainObject()
	if obj == nil {
		return
	}
	declareHTTPCreateServerNative(vmInst, obj)
}

// handleUpgrade asks the server (shouldUpgradeCallback, by default "has
// an 'upgrade' listener") whether to take an upgrade request over, and
// if so hijacks the conn and emits 'upgrade'(req, socket, head) with a
// real net.Socket. false leaves the request to the 'request' path.
func (s *httpServerState) handleUpgrade(w http.ResponseWriter, r *http.Request, reqObj *vm.PlainObject, reqSelf vm.Value) bool {
	vmInst := s.vmInst
	decide := make(chan bool, 1)
	scheduleIO(s.rt, func() {
		ok := false
		if fn, has := s.obj.Get("shouldUpgradeCallback"); has && fn.IsCallable() {
			v, err := vmInst.Call(fn, s.self, []vm.Value{reqSelf})
			if err != nil {
				reportUncaughtCallbackException(vmInst, err)
			} else {
				ok = v.IsTruthy()
			}
		} else {
			ok = listenerCount(s.obj, "upgrade") > 0
		}
		decide <- ok
	})
	if !<-decide {
		return false
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return false
	}
	conn, brw, err := hj.Hijack()
	if err != nil {
		return false
	}
	var head []byte
	if n := brw.Reader.Buffered(); n > 0 {
		head, _ = brw.Reader.Peek(n)
		head = append([]byte(nil), head...)
	}
	scheduleIO(s.rt, func() {
		sock := wrapConnAsSocket(vmInst, conn)
		reqObj.SetOwn("socket", sock)
		reqObj.SetOwn("connection", sock)
		reqObj.SetOwn("upgrade", vm.True)
		emitOnObject(vmInst, s.obj, "upgrade", reqSelf, sock, wrapBuffer(vmInst, head))
	})
	return true
}
