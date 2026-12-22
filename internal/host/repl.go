package host

import _ "embed"

// node:repl (repl.js) and its tab completion (repl_completion.js).

//go:embed repl.js
var replShim string

//go:embed repl_completion.js
var replCompletionShim string

func declareREPL() {
	registerJSShim("noderati-internal:repl-completion", replCompletionShim)
	registerJSShim("repl", replShim)
	registerBuiltinName("repl")
}
