package host

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/nooga/paserati/pkg/driver"
)

func TestImportMetaDirnameFilename(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "mod.mjs")
	if err := os.WriteFile(file, []byte(`export const tag = "ok";`), 0644); err != nil {
		t.Fatal(err)
	}
	p := New([]string{"noderati", file})
	p.SetSkipTypeCheck(true)
	val, errs := p.RunCode(`import.meta.dirname + "|" + import.meta.filename`,
		driver.RunOptions{ModuleName: file, Filename: file})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	want := dir + "|" + file
	if got := val.ToString(); got != want {
		t.Errorf("import.meta dirname|filename = %q, want %q", got, want)
	}
}
