package host

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"github.com/nooga/paserati/pkg/vm"
)

// fsNameValue is a name the file system gave, as readdir, readlink, mkdtemp
// and realpath return it under options: an encoding, or an object with one.
// "buffer" gives the bytes, another encoding the bytes read with it.
func fsNameValue(vmInst *vm.VM, name string, options vm.Value) vm.Value {
	encoding := options
	if options.IsObject() && !options.IsCallable() {
		if v, err := vmInst.GetProperty(options, "encoding"); err == nil {
			encoding = v
		}
	}
	if !encoding.IsString() {
		return vm.NewString(name)
	}
	switch e := encoding.ToString(); e {
	case "", "utf8", "utf-8":
		return vm.NewString(name)
	case "buffer":
		return wrapBuffer(vmInst, []byte(name))
	default:
		return vm.NewString(encodeBufferBytes([]byte(name), e))
	}
}

// fsRealpath is fs.realpath: ".." is taken from the path as written, then
// each symlink in what is left is followed. On failure it names the call
// and the path that failed.
func fsRealpath(path string) (resolved, syscallName, failed string, err error) {
	if path, err = filepath.Abs(path); err != nil {
		return "", "realpath", path, err
	}
	sep := string(os.PathSeparator)
	for links := 0; ; links++ {
		done := filepath.VolumeName(path) + sep
		rest := strings.TrimPrefix(path, done)
		followed := false
		for rest != "" {
			part, tail, _ := strings.Cut(rest, sep)
			next := filepath.Join(done, part)
			info, err := os.Lstat(next)
			if err != nil {
				return "", "lstat", next, err
			}
			if info.Mode()&os.ModeSymlink == 0 {
				done, rest = next, tail
				continue
			}
			// This finds a loop, which would not end below.
			if _, err := os.Stat(next); err != nil {
				return "", "stat", next, err
			}
			target, err := os.Readlink(next)
			if err != nil {
				return "", "readlink", next, err
			}
			if !filepath.IsAbs(target) {
				target = filepath.Join(done, target)
			}
			path = filepath.Join(target, tail)
			followed = true
			break
		}
		if !followed {
			return done, "", "", nil
		}
		// Only if the links are changed while they are followed.
		if links > 1000 {
			return "", "stat", path, syscall.ELOOP
		}
	}
}

// fsRealpathNative is fs.realpath.native and fs/promises' realpath, which ask
// the system: ".." is taken from what the path before it resolves to.
func fsRealpathNative(path string) (string, error) {
	named := path
	// macOS' realpath(3) accepts a file followed by a slash.
	if runtime.GOOS == "darwin" && len(named) > 1 {
		named = strings.TrimRight(named, "/")
		if named == "" {
			named = "/"
		}
	}
	if _, err := os.Stat(named); err != nil {
		return "", err
	}
	if !filepath.IsAbs(named) {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		// Not Join, which would take ".." from the path as written.
		named = cwd + string(os.PathSeparator) + named
	}
	return filepath.EvalSymlinks(named)
}
