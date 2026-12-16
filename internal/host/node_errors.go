package host

import _ "embed"

// node_errors.js and node_validators.js are the shared error and argument
// validation layer every JS shim should throw through: ports of Node's
// lib/internal/errors.js and lib/internal/validators.js, so error classes,
// codes and messages (with the exact "Received ..." tail) match real Node.

//go:embed node_errors.js
var nodeErrorsShim string

//go:embed node_validators.js
var nodeValidatorsShim string

//go:embed node_legacy.js
var nodeLegacyShim string

func init() {
	registerJSShim("noderati-internal:errors", nodeErrorsShim)
	registerJSShim("noderati-internal:validators", nodeValidatorsShim)
	registerJSShim("noderati-internal:legacy", nodeLegacyShim)
}
