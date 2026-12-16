package main

import (
	"os"
	"path/filepath"
	"testing"
)

// node:crypto's deprecation warnings, each once: DEP0203 (a CryptoKey
// passed to a node:crypto function), DEP0204 (KeyObject.from() of a
// non-extractable CryptoKey), DEP0198 (a SHAKE digest without
// outputLength) and DEP0031 (ecdh.setPublicKey()). Output captured from
// Node v26.
func TestCryptoDeprecationWarnings(t *testing.T) {
	script := filepath.Join(t.TempDir(), "cw.js")
	src := `const crypto = require('crypto');
process.on('warning', (w) => console.log(w.name, w.code));
(async () => {
  const k = await crypto.subtle.generateKey({ name: 'AES-CBC', length: 128 }, false, ['encrypt']);
  crypto.createCipheriv('aes-128-cbc', k, Buffer.alloc(16));
  crypto.createCipheriv('aes-128-cbc', k, Buffer.alloc(16));
  crypto.KeyObject.from(k);
  crypto.createHash('shake256').digest();
  crypto.createHash('sha256').digest();
  crypto.createHash('shake128', { outputLength: 8 }).digest();
  const e = crypto.createECDH('prime256v1'); e.generateKeys();
  e.setPublicKey(e.getPublicKey()); e.setPublicKey(e.getPublicKey());
})();
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := `DeprecationWarning DEP0203
DeprecationWarning DEP0204
DeprecationWarning DEP0198
DeprecationWarning DEP0031
`
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}
