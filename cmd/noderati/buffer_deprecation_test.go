package main

import (
	"os"
	"path/filepath"
	"testing"
)

// Buffer() warns DEP0005 once, not for a call from inside node_modules
// (unless --pending-deprecation), and never for the Buffers that map,
// filter, slice and Buffer.of build through Buffer[Symbol.species]. The
// expected output was captured from Node v26 running the same files.
func TestBufferConstructorDeprecation(t *testing.T) {
	dir := t.TempDir()
	pkg := filepath.Join(dir, "node_modules", "pkg")
	if err := os.MkdirAll(pkg, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(pkg, "index.js"), []byte("module.exports = () => new Buffer(4).length;\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	main := filepath.Join(dir, "main.js")
	src := `process.on('warning', (w) => console.log('warning', w.name, w.code));
const b = Buffer.from('abc');
console.log(Buffer[Symbol.species].name, b.map((x) => x + 1) instanceof Buffer, b.filter(Boolean).constructor === Buffer, b.slice(1).toString(), Buffer.of(1, 2).length);
console.log('from node_modules', require('pkg')());
setTimeout(() => { console.log('direct', new Buffer(2).length, Buffer(3).length); }, 1);
`
	if err := os.WriteFile(main, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		flag, want string
	}{
		{"", "FastBuffer true true bc 2\nfrom node_modules 4\ndirect 2 3\nwarning DeprecationWarning DEP0005\n"},
		{"--pending-deprecation", "FastBuffer true true bc 2\nfrom node_modules 4\nwarning DeprecationWarning DEP0005\ndirect 2 3\n"},
	}
	for _, c := range cases {
		args := []string{main}
		if c.flag != "" {
			args = append([]string{c.flag}, args...)
		}
		if out, code := runCLI(t, args...); out != c.want || code != 0 {
			t.Errorf("%q: got %q (status %d), want %q", c.flag, out, code, c.want)
		}
	}
}
