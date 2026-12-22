package host

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	perrors "github.com/nooga/paserati/pkg/errors"
	prt "github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
)

// worker_runtime.go is the Go half of worker_threads: real Workers, each a
// separate paserati VM (its own session) running its script on its own
// goroutine. VMs never share JS values: everything crossing a thread is a
// message (clone.go) sent through a port (message_port.go), and the only
// thing that touches a VM from outside its own goroutine is its async
// runtime, whose queues are guarded by a mutex.

// rawRuntime skips the async-context wrapper: work arriving from another
// thread starts in the root context, not whatever frame is current here.
func rawRuntime(rt prt.AsyncRuntime) prt.AsyncRuntime {
	if r, ok := rt.(*asyncContextRuntime); ok {
		return r.AsyncRuntime
	}
	return rt
}

// threadState is what each VM knows about the thread it runs on. Only that
// thread uses it, except for what is said to be safe.
type threadState struct {
	id        int
	p         *driver.Paserati
	worker    *workerState  // nil on the main thread
	root      *threadState  // the main thread this one descends from (thread 0)
	lazy      *lazyJSModule // worker_threads.js
	messaging *lazyJSModule // message_port.js

	cloneSymbol, transferSymbol, deserializeSymbol vm.Value
	untransferable, uncloneable                    vm.Value // WeakSets
	marksUncloneable                               bool
	portNative                                     vm.Value
	contexts                                       map[*vmContext]vm.Value
	ports                                          map[*messagePort]bool // of a worker, to close at its end
	children                                       map[*workerState]bool
	atEnd                                          map[any]func()
	fds                                            map[int64]bool
}

var (
	threadsByVM  sync.Map // *vm.VM -> *threadState
	workersByID  sync.Map // int -> *workerState
	nextThreadID atomic.Int64
)

func threadOf(vmInst *vm.VM) *threadState {
	if v, ok := threadsByVM.Load(vmInst); ok {
		return v.(*threadState)
	}
	return nil
}

func (ts *threadState) shim(name string) (vm.Value, error) {
	return ts.lazy.get(name)
}

func newThreadState(p *driver.Paserati, w *workerState) *threadState {
	ts := &threadState{
		p: p, worker: w,
		lazy:              &lazyJSModule{p: p, spec: workerShimSpec},
		messaging:         &lazyJSModule{p: p, spec: messagePortShimSpec},
		cloneSymbol:       vm.NewSymbol("messaging_clone_symbol"),
		transferSymbol:    vm.NewSymbol("messaging_transfer_symbol"),
		deserializeSymbol: vm.NewSymbol("messaging_deserialize_symbol"),
		untransferable:    vm.NewWeakSet(),
		uncloneable:       vm.NewWeakSet(),
		contexts:          map[*vmContext]vm.Value{},
		ports:             map[*messagePort]bool{},
		atEnd:             map[any]func(){},
		fds:               map[int64]bool{},
		children:          map[*workerState]bool{},
	}
	ts.root = ts
	if w != nil {
		ts.id, ts.root = w.id, w.parent.root
	}
	threadsByVM.Store(p.GetVM(), ts)
	return ts
}

// stopping reports whether the thread is to end without running any more
// JavaScript. Safe from any goroutine.
func (ts *threadState) stopping() bool { return ts.p.GetVM().Cancelled() }

// later runs fn on the thread when it gets to it. Safe from any goroutine.
func (ts *threadState) later(fn func()) {
	rawRuntime(ts.p.GetVM().GetAsyncRuntime()).ScheduleMacrotask(func() {
		if !ts.stopping() {
			fn()
		}
	})
}

// workerState links a Worker object in the parent with the child VM.
type workerState struct {
	id     int
	parent *threadState

	// What to run: a file, a URL, or source text.
	kind, main string
	argv       []string
	options    *sessionOptions
	env        [][2]string
	sharedEnv  *sharedEnv
	tracksFds  bool
	internal   bool // not the program's: writes to the process's own stdio
	control    *portData

	mu      sync.Mutex
	child   *threadState
	pending []func(*threadState) // for the child, once it runs
	ended   bool
	exiting bool // exitCode is decided
	code    int
	done    chan struct{}

	// Of the parent's thread.
	onExit             vm.Value
	alive, refed, held bool
	frame              *asyncFrame
}

// exit has the thread end with this status, unless it is ending already.
// Safe from any goroutine.
func (w *workerState) exit(code int) {
	w.mu.Lock()
	if !w.exiting {
		w.exiting, w.code = true, code
	}
	child := w.child
	w.mu.Unlock()
	if child != nil {
		child.p.GetVM().Cancel()
		// It may be waiting in its event loop.
		rawRuntime(child.p.GetVM().GetAsyncRuntime()).ScheduleMacrotask(func() {})
	}
}

// do runs fn on the worker's thread. It returns false if that has ended.
func (w *workerState) do(fn func(*threadState)) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.ended || w.exiting {
		return false
	}
	if w.child == nil {
		w.pending = append(w.pending, fn)
	} else {
		child := w.child
		child.later(func() { fn(child) })
	}
	return true
}

func (w *workerState) updateHold() {
	want := w.alive && w.refed
	rt := rawRuntime(w.parent.p.GetVM().GetAsyncRuntime())
	if want && !w.held {
		rt.BeginExternalOp()
	} else if !want && w.held {
		rt.EndExternalOp()
	}
	w.held = want
}

// reportWorkerError hands an exception that ends the thread to its Worker
// object, if vmInst is a worker's.
func reportWorkerError(vmInst *vm.VM, exc vm.Value) bool {
	ts := threadOf(vmInst)
	if ts == nil || ts.worker == nil {
		return false
	}
	if fn, err := ts.shim("reportError"); err == nil {
		_, _ = vmInst.Call(fn, vm.Undefined, []vm.Value{exc})
	}
	return true
}

func workerExecPath() string {
	if exe, err := os.Executable(); err == nil {
		return exe
	}
	return os.Args[0]
}

// run is the worker thread itself.
func (w *workerState) run() {
	var ts *threadState
	defer func() {
		if r := recover(); r != nil {
			fmt.Fprintf(os.Stderr, "noderati: worker %d crashed: %v\n", w.id, r)
			w.exit(1)
		}
		w.finish(ts)
	}()
	name := w.main
	if w.kind == "eval" {
		name = "[worker eval]"
	}
	child := newSession(append([]string{workerExecPath(), name}, w.argv...), w.options)
	child.SetSkipTypeCheck(true)
	ts = threadOf(child.GetVM())

	w.mu.Lock()
	w.child = ts
	pending, exiting := w.pending, w.exiting
	w.pending = nil
	w.mu.Unlock()
	if exiting {
		return
	}
	source, errs := w.runMain(ts, pending)
	if ts.stopping() {
		return
	}
	if carryOn, status := ReportFatal(child, errs, source); !carryOn {
		w.exit(status)
		return
	}
	w.exit(Finish(child))
}

func (w *workerState) runMain(ts *threadState, pending []func(*threadState)) (string, []perrors.PaseratiError) {
	p := ts.p
	failed := func(err error) []perrors.PaseratiError { return []perrors.PaseratiError{newModuleThrow(err)} }
	control, err := ts.newPort(w.control, nil)
	if err != nil {
		return "", failed(err)
	}
	contextRuntime(p.GetVM()).startLoopClock()
	call := func(name string, args ...vm.Value) error {
		fn, err := ts.shim(name)
		if err == nil {
			_, err = p.GetVM().Call(fn, vm.Undefined, args)
		}
		return err
	}
	if err := call("initChild", control.obj, vm.BooleanValue(w.internal)); err != nil {
		return "", failed(err)
	}
	for _, fn := range pending {
		ts.later(func() { fn(ts) })
	}
	if errs := Preload(p, w.preloads(0), w.preloads(1), w.preloads(2)); len(errs) > 0 {
		return "", errs
	}
	if err := call("online"); err != nil {
		return "", failed(err)
	}
	switch w.kind {
	case "file":
		return RunEntryFile(p, w.main)
	case "url":
		return "", RunEntryURL(p, w.main)
	}
	esm := IsESMEntry("[worker eval].js", w.main)
	name := "[worker eval]"
	for _, a := range w.options.all() {
		if a == "--input-type=module" {
			esm = true
		}
	}
	if esm {
		name = "[worker eval1]"
	}
	_, errs := RunEvalSource(p, name, w.main, esm)
	return w.main, errs
}

func (w *workerState) preloads(kind int) []string {
	if w.internal {
		return nil
	}
	requires, loaders, imports := w.options.preloads()
	return [][]string{requires, loaders, imports}[kind]
}

// finish frees what the thread had, then tells the parent it has ended.
func (w *workerState) finish(ts *threadState) {
	if ts != nil {
		vmInst := ts.p.GetVM()
		vmInst.Cancel()
		for child := range ts.children {
			child.exit(1)
		}
		for child := range ts.children {
			select {
			case <-child.done:
			case <-time.After(5 * time.Second): // it is stuck in a system call
			}
		}
		for p := range ts.ports {
			p.end()
		}
		for _, free := range ts.atEnd {
			free()
		}
		for fd := range ts.fds {
			_ = fsClose(fd)
		}
		releaseVM(vmInst)
	} else {
		w.control.disentangle()
	}
	w.mu.Lock()
	w.ended = true
	w.child = nil // the VM is garbage now
	w.pending = nil
	w.mu.Unlock()
	workersByID.Delete(w.id)
	close(w.done)
	w.parent.later(func() {
		delete(w.parent.children, w)
		vmInst := w.parent.p.GetVM()
		rt := contextRuntime(vmInst)
		rt.runIn(w.frame, func() {
			if _, err := vmInst.Call(w.onExit, vm.Undefined, []vm.Value{vm.NumberValue(float64(w.code))}); err != nil {
				reportUncaughtCallbackException(vmInst, err)
			}
		})
		w.alive = false
		w.updateHold()
		rt.destroyResource(w.frame)
	})
}

func mustCwd() string {
	wd, err := os.Getwd()
	if err != nil {
		return "/"
	}
	return wd
}

// thrownValue recovers the JS value behind an error RunCode/RunCJS
// reported, building a real Error for compile errors.
func thrownValue(vmInst *vm.VM, perr perrors.PaseratiError) vm.Value {
	// RunCJS reports what the module threw (a *moduleThrow) with the
	// value itself attached; its message is only an inspected copy.
	if ex, ok := perr.(vm.ExceptionError); ok {
		if v := ex.GetExceptionValue(); v.Type() != vm.TypeUndefined {
			return v
		}
	}
	if rt, ok := perr.(*perrors.RuntimeError); ok && rt.Thrown != nil {
		if v, ok := rt.Thrown.(vm.Value); ok {
			return v
		}
	}
	ctorName := "Error"
	if _, ok := perr.(*perrors.SyntaxError); ok {
		ctorName = "SyntaxError"
	}
	if ctor, ok := vmInst.GetGlobal(ctorName); ok {
		if v, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(perr.Message())}); err == nil {
			return v
		}
	}
	return newJSError(vmInst, perr.Message())
}

// postToThread has another thread emit 'workerMessage' with m. reply gets
// "ok", "failed" (no such thread, or nobody listens) or "errored", on this
// thread, at most once.
func (ts *threadState) postToThread(id int, m *message, reply func(status string)) bool {
	source := ts.id
	deliver := func(target *threadState) {
		status := target.receiveThreadMessage(m, source)
		ts.later(func() { reply(status) })
	}
	if id == 0 {
		ts.root.later(func() { deliver(ts.root) })
		return true
	}
	w, ok := workersByID.Load(id)
	return ok && w.(*workerState).parent.root == ts.root && w.(*workerState).do(deliver)
}

func (ts *threadState) receiveThreadMessage(m *message, source int) string {
	vmInst := ts.p.GetVM()
	fn, err := ts.shim("receiveThreadMessage")
	if err != nil {
		return "failed"
	}
	value, _, err := ts.materialize(m, nil)
	if err != nil {
		return "errored"
	}
	status, err := vmInst.Call(fn, vm.Undefined, []vm.Value{value, vm.NumberValue(float64(source))})
	if err != nil {
		return "errored"
	}
	return status.ToString()
}

// --- the native object the shim talks to ---

func installWorkerNative(p *driver.Paserati) {
	vmInst := p.GetVM()
	ts := threadOf(vmInst)
	native := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	native.SetOwn("SHARE_ENV", workerShareEnvSymbol(vmInst))
	native.SetOwn("threadId", vm.NumberValue(float64(ts.id)))
	native.SetOwn("spawn", vm.NewNativeFunction(1, false, "spawn", func(args []vm.Value) (vm.Value, error) {
		return ts.spawnWorker(argAt(args, 0))
	}))
	native.SetOwn("optionErrors", vm.NewNativeFunction(1, false, "optionErrors", func(args []vm.Value) (vm.Value, error) {
		return stringArray(workerOptionErrors(stringList(argAt(args, 0)))), nil
	}))
	native.SetOwn("splitNodeOptions", vm.NewNativeFunction(1, false, "splitNodeOptions", func(args []vm.Value) (vm.Value, error) {
		return stringArray(SplitNodeOptions(argAt(args, 0).ToString())), nil
	}))
	native.SetOwn("postToThread", vm.NewNativeFunction(4, false, "postToThread", func(args []vm.Value) (vm.Value, error) {
		m, err := ts.serialize(argAt(args, 1), transferItems(argAt(args, 2)), nil)
		if err != nil {
			return vm.Undefined, err
		}
		reply := argAt(args, 3)
		if !ts.postToThread(int(argAt(args, 0).ToFloat()), m, func(status string) {
			if _, err := vmInst.Call(reply, vm.Undefined, []vm.Value{vm.NewString(status)}); err != nil {
				reportUncaughtCallbackException(vmInst, err)
			}
		}) {
			m.discard()
			return vm.False, nil
		}
		return vm.True, nil
	}))
	vmInst.GlobalObject.SetOwn("__noderatiWorkerNative", vm.NewValueFromPlainObject(native))
}

func stringList(v vm.Value) []string {
	if v.Type() != vm.TypeArray {
		return nil
	}
	list := make([]string, 0, v.AsArray().Length())
	for _, a := range arrayValues(v.AsArray()) {
		list = append(list, a.ToString())
	}
	return list
}

var shareEnvSymbols sync.Map // *vm.VM -> vm.Value

func workerShareEnvSymbol(vmInst *vm.VM) vm.Value {
	if v, ok := shareEnvSymbols.Load(vmInst); ok {
		return v.(vm.Value)
	}
	sym := vm.NewSymbol("nodejs.worker_threads.SHARE_ENV")
	v, _ := shareEnvSymbols.LoadOrStore(vmInst, sym)
	return v.(vm.Value)
}

// spawnWorker starts a thread as opts says and returns its handle.
func (ts *threadState) spawnWorker(opts vm.Value) (vm.Value, error) {
	vmInst := ts.p.GetVM()
	opt := func(name string) vm.Value {
		v, _ := objOption(opts, name)
		return v
	}
	own := optionsOf(vmInst)
	w := &workerState{
		id: int(nextThreadID.Add(1)), parent: ts,
		kind: opt("kind").ToString(), main: opt("main").ToString(),
		argv:     stringList(opt("argv")),
		internal: opt("internal").IsTruthy(), tracksFds: opt("trackUnmanagedFds").IsTruthy(),
		control: portOf(opt("control")).detach(),
		options: &sessionOptions{execArgv: own.execArgv, nodeOptions: own.nodeOptions},
		done:    make(chan struct{}),
		onExit:  opt("onExit"),
		alive:   true, refed: true,
	}
	w.options.worker = w
	if v := opt("execArgv"); v.Type() == vm.TypeArray {
		w.options.execArgv = stringList(v)
	}
	if v := opt("nodeOptions"); v.Type() == vm.TypeArray {
		w.options.nodeOptions = stringList(v)
	}
	env := opt("env")
	if proc, ok := vmInst.GetGlobal("process"); ok && env.Type() == vm.TypeSymbol {
		vars, err := vmInst.GetProperty(proc, "env")
		if err != nil {
			return vm.Undefined, err
		}
		w.sharedEnv = shareEnv(envVariables(vars))
	} else {
		names := ownStringKeys(vmInst, env)
		for _, name := range names {
			v, err := vmInst.GetProperty(env, name)
			if err != nil {
				return vm.Undefined, err
			}
			w.env = append(w.env, [2]string{name, v.ToString()})
		}
	}

	h := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	fn := func(name string, f func() vm.Value) {
		h.SetOwn(name, vm.NewNativeFunction(0, false, name, func([]vm.Value) (vm.Value, error) { return f(), nil }))
	}
	h.SetOwn("threadId", vm.NumberValue(float64(w.id)))
	fn("terminate", func() vm.Value { w.exit(1); return vm.Undefined })
	// join waits for the thread to end, without running the event loop.
	fn("join", func() vm.Value { <-w.done; return vm.NumberValue(float64(w.code)) })
	fn("ref", func() vm.Value { w.refed = true; w.updateHold(); return vm.Undefined })
	fn("unref", func() vm.Value { w.refed = false; w.updateHold(); return vm.Undefined })
	fn("hasRef", func() vm.Value {
		if !w.alive {
			return vm.Undefined
		}
		return vm.BooleanValue(w.refed)
	})
	// loopTimes is [idle, active] in milliseconds, of the event loop.
	fn("loopTimes", func() vm.Value {
		w.mu.Lock()
		child := w.child
		w.mu.Unlock()
		var idle, active float64
		if child != nil {
			idle, active = contextRuntime(child.p.GetVM()).loopTimes()
		}
		return vm.NewArrayWithArgs([]vm.Value{vm.NumberValue(idle), vm.NumberValue(active)})
	})
	w.updateHold()
	handle := vm.NewValueFromPlainObject(h)
	w.frame = contextRuntime(vmInst).newResource("WORKER", handle)
	ts.children[w] = true
	workersByID.Store(w.id, w)
	go w.run()
	return handle, nil
}

// perProcessOptions are options of Node that belong to the process or to V8:
// a worker cannot have its own.
var perProcessOptions = map[string]bool{}

func init() {
	for _, name := range strings.Fields(`--node-memory-debug --perf-basic-prof --perf-prof-unwinding-info --max-heap-size
		--experimental-shadow-realm --tls-cipher-list --disable-proto --max-semi-space-size --stack-trace-limit --jitless --perf-prof
		--disable-wasm-trap-handler --expose-gc --disallow-code-generation-from-strings --enable-etw-stack-walking
		--abort-on-uncaught-exception --inspect-publish-uid --report-compact --perf-basic-prof-only-functions
		--trace-event-categories --trace-sigint --use-largepages --max-old-space-size --interpreted-frames-native-stack --title
		--snapshot-blob --secure-heap-min --openssl-legacy-provider --enable-fips --use-openssl-ca --openssl-config --icu-data-dir
		--v8-pool-size --report-on-fatalerror --secure-heap --openssl-shared-config --zero-fill-buffers --use-bundled-ca --report-dir
		--force-fips --report-filename --node-snapshot --debug-arraybuffer-allocations --trace-event-file-pattern
		--report-directory --trace-events-enabled`) {
		perProcessOptions[name] = true
	}
}

// workerOptionErrors is what is wrong with a worker's own execArgv.
func workerOptionErrors(args []string) []string {
	var wrong []string
	for i := 0; i < len(args); i++ {
		if !strings.HasPrefix(args[i], "-") {
			break
		}
		name, _, hasValue := cutOption(args[i])
		plain := name
		if strings.HasPrefix(name, "--no-") {
			plain = "--" + name[len("--no-"):]
		}
		switch {
		case perProcessOptions[plain] || !knownNodeOption(name) && !knownNodeOption(plain):
			wrong = append(wrong, args[i])
		case !hasValue && nodeOptionTakesValue[name]:
			if i++; i == len(args) {
				wrong = append(wrong, name+" requires an argument")
			}
		}
	}
	return wrong
}

// nodeOptionTakesValue are the options of a thread whose value may be the
// next argument.
var nodeOptionTakesValue = map[string]bool{
	"-C": true, "--conditions": true, "-r": true, "--require": true, "--import": true, "--loader": true,
	"--experimental-loader": true, "--input-type": true, "--redirect-warnings": true, "--unhandled-rejections": true,
	"--diagnostic-dir": true, "--max-http-header-size": true, "--dns-result-order": true, "--trace-require-module": true,
}
