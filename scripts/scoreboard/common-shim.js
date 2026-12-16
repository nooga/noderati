'use strict';
// noderati-scoreboard harness shim. scripts/scoreboard/setup-node-tests.sh
// copies this file to test/common/noderati-shim.js and makes
// test/common/index.js require it first. It only fills in process members
// that test/common reads unconditionally at load time and that noderati does
// not provide yet, so that the suite measures the APIs under test instead of
// dying in the harness. Every entry here is a noderati gap: it is listed in
// docs/scoreboard.md and the shim prints nothing. Under real Node it is a
// no-op (every member already exists).
if (process.config === undefined) {
  process.config = { target_defaults: {}, variables: {} };
}
if (process.features === undefined) {
  process.features = {
    inspector: false, debug: false, uv: true, ipv6: true, tls_alpn: true,
    tls_sni: true, tls_ocsp: true, tls: true, cached_builtins: true,
    require_module: true, typescript: 'strip',
  };
}
