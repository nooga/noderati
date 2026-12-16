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

// fs.mkdtemp's warning for a template ending in X, once per process, and
// module.parent's DEP0144, only with --pending-deprecation. Output
// captured from Node v26.
func TestMkdtempAndModuleParentWarnings(t *testing.T) {
	script := filepath.Join(t.TempDir(), "mw.js")
	src := `const fs = require('fs');
const os = require('os');
const path = require('path');
process.on('warning', (w) => console.log(w.name, w.code, w.message.slice(0, 20)));
const base = fs.mkdtempSync(path.join(os.tmpdir(), 'mw-'));
fs.mkdtempSync(path.join(base, 'a-'));
fs.mkdtempSync(path.join(base, 'b.X'));
fs.mkdtempSync(path.join(base, 'c.X'));
module.parent;
module.parent = null;
fs.rmSync(base, { recursive: true });
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct{ flag, want string }{
		{"", "Warning undefined mkdtemp() templates \n"},
		{"--pending-deprecation", "Warning undefined mkdtemp() templates \nDeprecationWarning DEP0144 module.parent is dep\n"},
	}
	for _, c := range cases {
		args := []string{script}
		if c.flag != "" {
			args = append([]string{c.flag}, args...)
		}
		if out, code := runCLI(t, args...); out != c.want || code != 0 {
			t.Errorf("%q: got %q (status %d), want %q", c.flag, out, code, c.want)
		}
	}
}

// vm.measureMemory warns ExperimentalWarning once. Captured from Node v26.
func TestMeasureMemoryExperimentalWarning(t *testing.T) {
	script := filepath.Join(t.TempDir(), "mm.js")
	src := `const vm = require("vm");
const warnings = [];
const results = [];
process.on("warning", (w) => warnings.push(w.name + ": " + w.message));
vm.measureMemory({ execution: "eager" }).then((r) => results.push(typeof r.total.jsMemoryEstimate));
vm.measureMemory({ mode: "detailed", execution: "eager" }).then((r) => results.push(Array.isArray(r.other)));
process.on("exit", () => console.log(warnings.join("\n") + "\n" + results.join(" ")));
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := "ExperimentalWarning: vm.measureMemory is an experimental feature and might change at any time\nnumber true\n"
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}
