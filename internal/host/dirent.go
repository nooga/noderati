package host

import (
	"os"
	"path/filepath"

	"github.com/nooga/paserati/pkg/vm"
)

// Real Node's readdir(Sync) returns Dirent objects (fs_classes.go)
// instead of plain name strings when called with { withFileTypes: true }
// - real packages that walk a tree (path-scurry, glob's real filesystem
// dependency, is what surfaced this) use that option specifically so
// they don't need a second stat() call per entry just to tell files from
// directories.

// readdirOption reports whether a readdir options argument sets name.
func readdirOption(vmInst *vm.VM, options vm.Value, name string) bool {
	if !options.IsObject() || options.IsCallable() {
		return false
	}
	v, err := vmInst.GetProperty(options, name)
	return err == nil && v.IsTruthy()
}

// readdirEntries lists path's entries as vm.Values — plain name strings
// normally, real Dirent objects when withFileTypes was requested. With
// recursive it walks breadth-first like real Node, naming nested entries
// by their path relative to `path` (Dirents keep the basename and carry
// the containing directory as parentPath).
func readdirEntries(vmInst *vm.VM, path string, options vm.Value) ([]vm.Value, error) {
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	withTypes := readdirOption(vmInst, options, "withFileTypes")
	recursive := readdirOption(vmInst, options, "recursive")
	var out []vm.Value
	type pending struct {
		rel     string
		entries []os.DirEntry
	}
	queue := []pending{{"", entries}}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		parent := path
		if cur.rel != "" {
			parent = filepath.Join(path, cur.rel)
		}
		for _, e := range cur.entries {
			rel := e.Name()
			if cur.rel != "" {
				rel = filepath.Join(cur.rel, e.Name())
			}
			if withTypes {
				out = append(out, newDirentTyped(vmInst, fsNameValue(vmInst, e.Name(), options),
					vm.NewString(parent), vm.NumberValue(float64(direntTypeOf(e.Type())))))
			} else {
				out = append(out, fsNameValue(vmInst, rel, options))
			}
			if recursive && e.IsDir() {
				if sub, err := os.ReadDir(filepath.Join(path, rel)); err == nil {
					queue = append(queue, pending{rel, sub})
				}
			}
		}
	}
	if out == nil {
		out = []vm.Value{}
	}
	return out, nil
}
