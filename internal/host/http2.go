package host

import _ "embed"

// http2.go registers node:http2. The module is http2.js (Node's
// lib/internal/http2/core.js) and http2_internal.js (util.js, compat.js and
// the internals they need), a port of Node's JS over the Go protocol engine in
// http2_engine.go, reached through http2_binding.go. See the top of
// http2_engine.go for why the engine is our own framer-level code rather
// than golang.org/x/net/http2's Server/Transport.
//
//go:embed http2.js
var http2Shim string

//go:embed http2_internal.js
var http2InternalShim string

func declareHTTP2() {
	registerJSShim("noderati-internal:http2", http2InternalShim)
	registerJSShim("http2", http2Shim)
}
