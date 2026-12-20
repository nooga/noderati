package host

import (
	"embed"
	"strings"
)

// http1.go registers node:http, node:https and Node's _http_* modules.
//
// They are Node's own lib/_http_*.js, http.js, https.js and
// internal/http.js (v26.3.0), converted to ES modules by
// scripts/httpgen/build.py, over http1/prelude.js: the Node internals they
// need and internalBinding('http_parser'), whose HTTPParser runs our Go
// HTTP/1 parser (http1_parser.go, http1_binding.go). Servers are net.Server
// and tls.Server instances with a parser per connection; clients write to
// net and tls sockets handed out by an Agent, as in Node.
//
//go:embed http1/*.js
var http1Files embed.FS

var http1Modules = []struct{ file, spec string }{
	{"prelude.js", "noderati-internal:http1-prelude"},
	{"internal_http.js", "noderati-internal:http1-internal-http"},
	{"_http_incoming.js", "_http_incoming"},
	{"_http_common.js", "_http_common"},
	{"_http_outgoing.js", "_http_outgoing"},
	{"_http_agent.js", "_http_agent"},
	{"_http_client.js", "_http_client"},
	{"_http_server.js", "_http_server"},
	{"https.js", "https"},
	{"http.js", "http"},
}

func declareHTTP() {
	for _, m := range http1Modules {
		src, err := http1Files.ReadFile("http1/" + m.file)
		if err != nil {
			panic(err)
		}
		registerJSShim(m.spec, string(src))
		if strings.HasPrefix(m.spec, "_http_") {
			registerBuiltinName(m.spec)
		}
	}
}
