'use strict';
// noderati-scoreboard harness shim. scripts/scoreboard/setup-node-tests.sh
// copies this file to test/common/noderati-shim.js and makes
// test/common/index.js require it first. It only fills in process members
// that test/common reads unconditionally at load time and that noderati does
// not provide yet (or reports differently), so that the suite measures the APIs under test instead of
// dying in the harness. Every entry here is a noderati gap: it is listed in
// docs/scoreboard.md and the shim prints nothing. Under real Node it is a
// no-op (every member already exists).
if (process.config === undefined) {
  // v8_enable_i18n_support: noderati does ship Intl, so let common.hasIntl
  // say so instead of skipping every Intl test.
  process.config = {
    target_defaults: {},
    variables: { v8_enable_i18n_support: typeof Intl === 'object' ? 1 : 0 },
  };
}
// test/common's hasCrypto is Boolean(process.versions.openssl). noderati
// implements node:crypto but reports no openssl version, so without this
// ~750 crypto/tls/https tests skip themselves and hide what they would find.
// The value is real Node v26.3.0's.
if (process.versions && process.versions.openssl === undefined &&
    typeof require('crypto').createHash === 'function') {
  try {
    Object.defineProperty(process.versions, 'openssl', {
      value: '3.6.4', enumerable: true, configurable: true,
    });
  } catch {
    // A frozen process.versions: leave the tests to self-skip.
  }
}
if (process.features === undefined) {
  process.features = {
    inspector: false, debug: false, uv: true, ipv6: true, tls_alpn: true,
    tls_sni: true, tls_ocsp: true, tls: true, cached_builtins: true,
    require_module: true, typescript: 'strip',
  };
}
