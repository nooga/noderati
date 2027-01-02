package host

import (
	_ "embed"
	"errors"
	"io/fs"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/fsnotify/fsnotify"
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// fs_watch.go is the change notification (fsnotify: inotify on Linux,
// kqueue on macOS) and the stat polling (libuv's uv_fs_poll) under
// fs.watch and fs.watchFile. fs_watch.js has Node's objects and options.

//go:embed fs_watch.js
var fsWatchShim string

// keepAlive is a ref/unref-able hold on the event loop, the same
// ref-count-collapsed-to-a-bool model spawnHandle uses for child processes.
type keepAlive struct {
	mu sync.Mutex
	rt interface {
		BeginExternalOp()
		EndExternalOp()
	}
	refed  bool
	closed bool
}

func newKeepAlive(vmInst *vm.VM, persistent bool) *keepAlive {
	k := &keepAlive{rt: vmInst.GetAsyncRuntime()}
	if persistent {
		k.refed = true
		k.rt.BeginExternalOp()
	}
	return k
}

func (k *keepAlive) ref() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.refed && !k.closed {
		k.refed = true
		k.rt.BeginExternalOp()
	}
}

func (k *keepAlive) unref() {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.refed && !k.closed {
		k.refed = false
		k.rt.EndExternalOp()
	}
}

func (k *keepAlive) isClosed() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.closed
}

// release drops the hold for good; reports whether it was the first call.
func (k *keepAlive) release() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.closed {
		return false
	}
	k.closed = true
	if k.refed {
		k.refed = false
		k.rt.EndExternalOp()
	}
	return true
}

func installRefUnref(obj *vm.PlainObject, k *keepAlive) {
	self := vm.NewValueFromPlainObject(obj)
	obj.SetOwn("ref", vm.NewNativeFunction(0, false, "ref", func(_ []vm.Value) (vm.Value, error) {
		k.ref()
		return self, nil
	}))
	obj.SetOwn("unref", vm.NewNativeFunction(0, false, "unref", func(_ []vm.Value) (vm.Value, error) {
		k.unref()
		return self, nil
	}))
}

// newWatchHandle is what the JS side holds of a watcher or a poller:
// close(), ref() and unref(). stop frees what it holds.
func newWatchHandle(vmInst *vm.VM, persistent bool, stop func()) (vm.Value, *keepAlive) {
	obj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	hold := newKeepAlive(vmInst, persistent)
	installRefUnref(obj, hold)
	atThreadEnd(vmInst, hold, stop)
	obj.SetOwn("close", vm.NewNativeFunction(0, false, "close", func(_ []vm.Value) (vm.Value, error) {
		if hold.release() {
			stop()
			forgetAtThreadEnd(vmInst, hold)
		}
		return vm.Undefined, nil
	}))
	return vm.NewValueFromPlainObject(obj), hold
}

func newJSError(vmInst *vm.VM, message string) vm.Value {
	if ctor, ok := vmInst.GetGlobal("Error"); ok {
		if v, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(message)}); err == nil {
			return v
		}
	}
	return vm.NewString(message)
}

// fsEvent is one of Node's fs.watch events: "rename" when an entry appears,
// disappears or moves, "change" when its contents or attributes change. The
// name is relative to the watched directory.
type fsEvent struct{ kind, name string }

// treeWatcher turns what fsnotify reports of a watched path into Node's
// events. It runs on one goroutine.
type treeWatcher struct {
	w         *fsnotify.Watcher
	root      string
	isDir     bool
	recursive bool
}

// addTree watches root and every directory under it. Symbolic links are
// not followed, as in Node.
func (t *treeWatcher) addTree(root string) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || !d.IsDir() {
			return nil
		}
		return t.w.Add(p)
	})
}

// dropTree forgets the directories watched at and under path, which has
// been moved or removed: their names are stale.
func (t *treeWatcher) dropTree(path string) {
	under := path + string(filepath.Separator)
	for _, p := range t.w.WatchList() {
		if p != t.root && (p == path || strings.HasPrefix(p, under)) {
			_ = t.w.Remove(p)
		}
	}
}

func (t *treeWatcher) translate(ev fsnotify.Event, emit func(fsEvent)) {
	moved := ev.Op.Has(fsnotify.Create) || ev.Op.Has(fsnotify.Remove) || ev.Op.Has(fsnotify.Rename)
	kind := "change"
	if moved {
		kind = "rename"
	}
	if !t.isDir {
		emit(fsEvent{kind, filepath.Base(t.root)})
		return
	}
	rel, err := filepath.Rel(t.root, ev.Name)
	if err != nil {
		return
	}
	if rel == "." {
		// Of the directory itself, only its going away is told.
		if ev.Op.Has(fsnotify.Remove) || ev.Op.Has(fsnotify.Rename) {
			emit(fsEvent{"rename", filepath.Base(t.root)})
		}
		return
	}
	if !t.recursive && strings.ContainsRune(rel, filepath.Separator) {
		return
	}
	if !moved {
		// kqueue watches a link's target, and may still hold the old name of a
		// moved file: Node reports neither.
		info, err := os.Lstat(ev.Name)
		if err != nil || info.Mode()&os.ModeSymlink != 0 {
			return
		}
	}
	emit(fsEvent{kind, rel})
	if !t.recursive || !moved {
		return
	}
	info, err := os.Lstat(ev.Name)
	if err != nil {
		t.dropTree(ev.Name)
		return
	}
	if !info.IsDir() || !ev.Op.Has(fsnotify.Create) {
		return
	}
	// A new directory: watch it, then tell of what it already holds, which was
	// made before the watch was there to see it.
	_ = t.addTree(ev.Name)
	_ = filepath.WalkDir(ev.Name, func(p string, d fs.DirEntry, err error) error {
		if err == nil && p != ev.Name {
			if rel, err := filepath.Rel(t.root, p); err == nil {
				emit(fsEvent{"rename", rel})
			}
		}
		return nil
	})
}

// fsWatchNative is watch(path, recursive, persistent, onEvent) of
// noderati-internal:fs-watch-native. onEvent gets an event's type and name,
// or null and an error.
func fsWatchNative(vmInst *vm.VM, args []vm.Value) (vm.Value, error) {
	path := argAt(args, 0).ToString()
	recursive, persistent := argAt(args, 1).IsTruthy(), argAt(args, 2).IsTruthy()
	onEvent := argAt(args, 3)
	info, err := os.Stat(path)
	if err != nil {
		return vm.Undefined, watchError(vmInst, path, err)
	}
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return vm.Undefined, watchError(vmInst, path, err)
	}
	t := &treeWatcher{w: w, root: filepath.Clean(path), isDir: info.IsDir(), recursive: recursive && info.IsDir()}
	if t.recursive {
		// A link to a directory is followed at the root only.
		if real, err := filepath.EvalSymlinks(t.root); err == nil {
			t.root = real
		}
		err = t.addTree(t.root)
	} else {
		err = w.Add(t.root)
	}
	if err != nil {
		_ = w.Close()
		return vm.Undefined, watchError(vmInst, path, err)
	}

	handle, hold := newWatchHandle(vmInst, persistent, func() { _ = w.Close() })
	deliver := resourceCallbacks(vmInst, "FSEVENTWRAP")
	emit := func(kind, value vm.Value) {
		if !hold.isClosed() {
			callFSCallback(vmInst, onEvent, kind, value)
		}
	}
	go func() {
		for {
			select {
			case ev, ok := <-w.Events:
				if !ok {
					return
				}
				t.translate(ev, func(e fsEvent) {
					deliver(func() { emit(vm.NewString(e.kind), vm.NewString(e.name)) })
				})
			case werr, ok := <-w.Errors:
				if !ok {
					return
				}
				msg := werr.Error()
				deliver(func() { emit(vm.Null, newJSError(vmInst, msg)) })
			}
		}
	}()
	return handle, nil
}

// watchError is the error of a path that cannot be watched, which Node also
// names "filename".
func watchError(vmInst *vm.VM, path string, cause error) error {
	err := wrapFsErr(vmInst, "watch", path, cause)
	var sys *fsSystemError
	if errors.As(err, &sys) {
		if obj := sys.exception.AsPlainObject(); obj != nil {
			obj.SetOwn("filename", vm.NewString(path))
		}
	}
	return err
}

// pollStat is one uv_fs_poll sample: either a FileInfo or an errno.
type pollStat struct {
	info  os.FileInfo
	errno syscall.Errno
}

// statbufEqual mirrors libuv's statbuf_eq: the fields whose change makes
// uv_fs_poll report the file as changed.
func statbufEqual(a, b os.FileInfo) bool {
	if a.Size() != b.Size() || !a.ModTime().Equal(b.ModTime()) {
		return false
	}
	sa, oka := statSysFields(a)
	sb, okb := statSysFields(b)
	if !oka || !okb {
		return a.Mode() == b.Mode()
	}
	return sa.mode == sb.mode && sa.uid == sb.uid && sa.gid == sb.gid && sa.ino == sb.ino &&
		sa.dev == sb.dev && sa.ctime.Equal(sb.ctime) && sa.birthtime.Equal(sb.birthtime)
}

// zeroStatsValue is the all-zero Stats real Node reports for a missing file.
func zeroStatsValue(vmInst *vm.VM, bigint bool) vm.Value {
	classes := fsClasses(vmInst)
	proto := classes.statsProto
	if bigint {
		proto = classes.bigStatsProto
	}
	obj := vm.NewObject(vm.NewValueFromPlainObject(proto)).AsPlainObject()
	set := func(name string) {
		if bigint {
			obj.SetOwn(name, vm.NewBigInt(new(big.Int)))
		} else {
			obj.SetOwn(name, vm.NumberValue(0))
		}
	}
	for _, name := range statsNumberFields {
		set(name)
	}
	times := []string{"atime", "mtime", "ctime", "birthtime"}
	for _, t := range times {
		set(t + "Ms")
	}
	if bigint {
		for _, t := range times {
			set(t + "Ns")
		}
	}
	return vm.NewValueFromPlainObject(obj)
}

func statsOrZero(vmInst *vm.VM, info os.FileInfo, bigint bool) vm.Value {
	if info == nil {
		return zeroStatsValue(vmInst, bigint)
	}
	return fsStatsValueOpt(vmInst, info, bigint)
}

func sampleStat(path string) pollStat {
	info, err := os.Stat(path)
	if err != nil {
		var errno syscall.Errno
		if !errors.As(err, &errno) {
			errno = syscall.EIO
		}
		return pollStat{errno: errno}
	}
	return pollStat{info: info}
}

// runStatPoll follows uv_fs_poll's callback rules: the first successful
// sample is only a baseline; an error is reported once per distinct
// errno (with an all-zero current stat); after that, any sample differing
// from the last good one is reported.
func runStatPoll(path string, interval time.Duration, stop <-chan struct{}, report func(curr, prev os.FileInfo)) {
	var last os.FileInfo
	busy := 0 // 0: no sample yet, 1: last sample ok, <0: last sample's errno
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		s := sampleStat(path)
		if s.info == nil {
			if busy != -int(s.errno) {
				report(nil, last)
				busy = -int(s.errno)
			}
		} else {
			if busy < 0 || (busy != 0 && !statbufEqual(last, s.info)) {
				report(s.info, last)
			}
			last = s.info
			busy = 1
		}
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
	}
}

// fsPollNative is poll(path, interval, persistent, bigint, onChange) of
// noderati-internal:fs-watch-native.
func fsPollNative(vmInst *vm.VM, args []vm.Value) (vm.Value, error) {
	path := argAt(args, 0).ToString()
	interval := time.Duration(argAt(args, 1).ToFloat() * float64(time.Millisecond))
	if interval <= 0 {
		interval = time.Millisecond
	}
	persistent, bigint := argAt(args, 2).IsTruthy(), argAt(args, 3).IsTruthy()
	onChange := argAt(args, 4)
	stop := make(chan struct{})
	handle, hold := newWatchHandle(vmInst, persistent, func() { close(stop) })
	deliver := resourceCallbacks(vmInst, "STATWATCHER")
	go runStatPoll(path, interval, stop, func(curr, prev os.FileInfo) {
		deliver(func() {
			if !hold.isClosed() {
				callFSCallback(vmInst, onChange, statsOrZero(vmInst, curr, bigint), statsOrZero(vmInst, prev, bigint))
			}
		})
	})
	return handle, nil
}

func declareFSWatch(p *driver.Paserati) {
	vmInst := p.GetVM()
	registerJSShim("noderati-internal:fs-watch", fsWatchShim)
	p.DeclareModule("noderati-internal:fs-watch-native", func(m *driver.ModuleBuilder) {
		m.Function("watch", func(args ...vm.Value) (vm.Value, error) { return fsWatchNative(vmInst, args) })
		m.Function("poll", func(args ...vm.Value) (vm.Value, error) { return fsPollNative(vmInst, args) })
		m.Function("ignoreMatch", func(pattern, name string) bool { return matchesIgnoreGlob(name, pattern) })
	})
}
