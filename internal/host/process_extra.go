package host

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/signal"
	"os/user"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	perrors "github.com/nooga/paserati/pkg/errors"
	"github.com/nooga/paserati/pkg/vm"
	"golang.org/x/sys/unix"
)

// processState is the per-VM bookkeeping behind the process members
// installProcessExtras adds.
type processState struct {
	options         *sessionOptions
	emitWarning     func(warning vm.Value) // now, not on the next tick
	captureCallback vm.Value               // setUncaughtExceptionCaptureCallback
	inUncaught      bool                   // an uncaughtException handler is running
	captureExtra    []vm.Value             // addUncaughtExceptionCaptureCallback
	exitEmitted     bool
	sourceMaps      [3]bool // enabled, nodeModules, generatedCode
	moduleLoadList  *vm.ArrayObject
	finalizers      []processFinalizer
	exitCode        vm.Value // process.exitCode (undefined, null or an integer)
	rejectionID     int      // last unhandled-rejection id (Node's lastPromiseId)
	warnedMkdtempX  bool     // the non-portable mkdtemp template warning
	warnedStatsCtor bool     // DEP0180
}

type processFinalizer struct {
	ref        vm.Value // WeakRef to the object
	callback   vm.Value
	beforeExit bool
}

var processStates sync.Map // *vm.VM -> *processState

func processStateFor(vmInst *vm.VM) *processState {
	if s, ok := processStates.Load(vmInst); ok {
		return s.(*processState)
	}
	s, _ := processStates.LoadOrStore(vmInst, &processState{})
	return s.(*processState)
}

// newErrorWithProps builds an Error (or another error constructor's
// instance) carrying extra own properties in the given order.
func newErrorWithProps(vmInst *vm.VM, ctorName, message string, props ...any) error {
	exception := vm.Undefined
	if ctor, ok := vmInst.GetGlobal(ctorName); ok {
		if v, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(message)}); err == nil {
			exception = v
		}
	}
	if obj := exception.AsPlainObject(); obj != nil {
		for i := 0; i+1 < len(props); i += 2 {
			key := props[i].(string)
			switch v := props[i+1].(type) {
			case string:
				obj.SetOwn(key, vm.NewString(v))
			case int:
				obj.SetOwn(key, vm.NumberValue(float64(v)))
			case vm.Value:
				obj.SetOwn(key, v)
			}
		}
	}
	return &simpleException{exception: exception, message: message}
}

func newObject(vmInst *vm.VM) *vm.PlainObject {
	return vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
}

// installProcessExtras adds the process members that need the rest of the
// host (the module loader, timers, ...) to exist first.
func installProcessExtras(p *driver.Paserati) {
	vmInst := p.GetVM()
	procVal, ok := vmInst.GetGlobal("process")
	if !ok {
		return
	}
	proc := procVal.AsPlainObject()
	if proc == nil {
		return
	}
	state := processStateFor(vmInst)
	installProcessStdin(p, proc)
	method := func(name string, arity int, fn func(args []vm.Value) (vm.Value, error)) {
		proc.SetOwn(name, vm.NewNativeFunction(arity, false, name, fn))
	}
	typeErr := func(code, msg string) error { return newNodeTypeError(vmInst, code, msg) }

	state.exitCode = vm.Undefined
	{
		w, e, c := true, false, false
		proc.DefineOwnPropertyByKey(vm.NewSymbolKey(vmInst.SymbolToStringTag), vm.NewString("process"), &w, &e, &c)
	}
	yes := true
	proc.DefineAccessorProperty("exitCode",
		vm.NewNativeFunction(0, false, "get", func(_ []vm.Value) (vm.Value, error) { return state.exitCode, nil }), true,
		vm.NewNativeFunction(1, false, "set", func(args []vm.Value) (vm.Value, error) {
			return vm.Undefined, setProcessExitCode(vmInst, argAt(args, 0))
		}), true, &yes, &yes)
	proc.SetOwn("ppid", vm.NumberValue(float64(os.Getppid())))
	argv0 := "node"
	if len(os.Args) > 0 {
		argv0 = os.Args[0]
	}
	proc.SetOwn("argv0", vm.NewString(argv0))
	proc.SetOwn("debugPort", vm.NumberValue(9229))
	proc.SetOwn("domain", vm.Null)

	version := "v22.0.0"
	if v, ok := proc.GetOwn("version"); ok && v.IsString() {
		version = v.ToString()
	}
	release := newObject(vmInst)
	release.SetOwn("name", vm.NewString("node"))
	release.SetOwn("sourceUrl", vm.NewString("https://nodejs.org/download/release/"+version+"/node-"+version+".tar.gz"))
	release.SetOwn("headersUrl", vm.NewString("https://nodejs.org/download/release/"+version+"/node-"+version+"-headers.tar.gz"))
	proc.SetOwn("release", vm.NewValueFromPlainObject(release))
	proc.SetOwn("config", processConfig(vmInst))
	features := newObject(vmInst)
	for _, kv := range []struct {
		k string
		v vm.Value
	}{
		{"inspector", vm.False}, {"debug", vm.False}, {"uv", vm.True}, {"ipv6", vm.True},
		{"tls_alpn", vm.True}, {"tls_sni", vm.True}, {"tls_ocsp", vm.False}, {"tls", vm.True},
		{"openssl_is_boringssl", vm.False}, {"cached_builtins", vm.False}, {"require_module", vm.BooleanValue(!loaderFor(p).flags.noRequireModule)},
		{"quic", vm.False}, {"typescript", vm.NewString("strip")},
	} {
		features.SetOwn(kv.k, kv.v)
	}
	proc.SetOwn("features", vm.NewValueFromPlainObject(features))

	method("uptime", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.NumberValue(time.Since(processStartTime).Seconds()), nil
	})
	method("chdir", 1, func(args []vm.Value) (vm.Value, error) {
		dir := argAt(args, 0)
		if !dir.IsString() {
			return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
				`The "directory" argument must be of type string.`+receivedSuffix(vmInst, dir))
		}
		target := dir.ToString()
		if err := os.Chdir(target); err != nil {
			cwd, _ := os.Getwd()
			code, errno, detail := syscallErrnoInfo(err)
			return vm.Undefined, newErrorWithProps(vmInst, "Error",
				fmt.Sprintf("%s: %s, chdir '%s' -> '%s'", code, detail, cwd, target),
				"errno", errno, "code", code, "syscall", "chdir", "path", cwd, "dest", target)
		}
		if cwd, err := os.Getwd(); err == nil {
			_ = os.Setenv("PWD", cwd)
		}
		return vm.Undefined, nil
	})
	method("abort", 0, func(_ []vm.Value) (vm.Value, error) {
		signal.Reset(syscall.SIGABRT)
		_ = syscall.Kill(os.Getpid(), syscall.SIGABRT)
		time.Sleep(100 * time.Millisecond)
		osExit(134)
		return vm.Undefined, nil
	})
	method("reallyExit", 1, func(args []vm.Value) (vm.Value, error) {
		code := 0
		if c := argAt(args, 0); c.IsNumber() {
			code = int(c.ToFloat())
		}
		return vm.Undefined, endProgram(vmInst, code)
	})
	method("execve", 3, func(args []vm.Value) (vm.Value, error) {
		file := argAt(args, 0)
		if !file.IsString() {
			return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
				`The "execPath" argument must be of type string.`+receivedSuffix(vmInst, file))
		}
		argv := []string{file.ToString()}
		if a := argAt(args, 1); a.IsArray() {
			argv = nil
			for i := 0; i < a.AsArray().Length(); i++ {
				argv = append(argv, a.AsArray().Get(i).ToString())
			}
		}
		env := os.Environ()
		if e := argAt(args, 2); e.Type() == vm.TypeObject {
			env = nil
			for _, key := range ownStringKeys(vmInst, e) {
				v, _ := vmInst.GetProperty(e, key)
				env = append(env, key+"="+v.ToString())
			}
		}
		err := unix.Exec(file.ToString(), argv, env)
		code, errno, detail := syscallErrnoInfo(err)
		return vm.Undefined, newErrorWithProps(vmInst, "Error",
			fmt.Sprintf("process.execve failed with error code %s: %s", code, detail),
			"errno", errno, "code", code, "syscall", "execve")
	})
	method("resourceUsage", 0, func(_ []vm.Value) (vm.Value, error) {
		var ru syscall.Rusage
		_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
		maxRSS := float64(ru.Maxrss)
		if runtime.GOOS == "darwin" {
			maxRSS /= 1024 // bytes there, kilobytes everywhere else (and in Node)
		}
		out := newObject(vmInst)
		for _, kv := range []struct {
			k string
			v float64
		}{
			{"userCPUTime", float64(ru.Utime.Sec)*1e6 + float64(ru.Utime.Usec)},
			{"systemCPUTime", float64(ru.Stime.Sec)*1e6 + float64(ru.Stime.Usec)},
			{"maxRSS", maxRSS},
			{"sharedMemorySize", float64(ru.Ixrss)},
			{"unsharedDataSize", float64(ru.Idrss)},
			{"unsharedStackSize", float64(ru.Isrss)},
			{"minorPageFault", float64(ru.Minflt)},
			{"majorPageFault", float64(ru.Majflt)},
			{"swappedOut", float64(ru.Nswap)},
			{"fsRead", float64(ru.Inblock)},
			{"fsWrite", float64(ru.Oublock)},
			{"ipcSent", float64(ru.Msgsnd)},
			{"ipcReceived", float64(ru.Msgrcv)},
			{"signalsCount", float64(ru.Nsignals)},
			{"voluntaryContextSwitches", float64(ru.Nvcsw)},
			{"involuntaryContextSwitches", float64(ru.Nivcsw)},
		} {
			out.SetOwn(kv.k, vm.NumberValue(kv.v))
		}
		return vm.NewValueFromPlainObject(out), nil
	})
	method("threadCpuUsage", 1, func(args []vm.Value) (vm.Value, error) {
		user, system := threadCPUTimes()
		if prev := argAt(args, 0); prev.Type() == vm.TypeObject {
			if u, ok := objOption(prev, "user"); ok {
				user -= u.ToFloat()
			}
			if s, ok := objOption(prev, "system"); ok {
				system -= s.ToFloat()
			}
		}
		out := newObject(vmInst)
		out.SetOwn("user", vm.NumberValue(user))
		out.SetOwn("system", vm.NumberValue(system))
		return vm.NewValueFromPlainObject(out), nil
	})
	method("availableMemory", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.NumberValue(float64(availableMemory())), nil
	})
	method("constrainedMemory", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.NumberValue(float64(constrainedMemory())), nil
	})

	loader := loaderFor(p)
	state.moduleLoadList = vm.NewArray().AsArray()
	proc.SetOwn("moduleLoadList", vm.NewArrayWithArgs(nil))
	if v, ok := proc.GetOwn("moduleLoadList"); ok {
		state.moduleLoadList = v.AsArray()
	}
	method("getBuiltinModule", 1, func(args []vm.Value) (vm.Value, error) {
		id := argAt(args, 0)
		if !id.IsString() {
			return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
				`The "id" argument must be of type string.`+receivedSuffix(vmInst, id))
		}
		spec := id.ToString()
		name, scheme := strings.CutPrefix(spec, "node:")
		if !(nativeRequireNames[name] || (scheme && schemeOnlyBuiltins[name])) {
			return vm.Undefined, nil
		}
		return loader.requireNative(name)
	})
	method("binding", 1, func(args []vm.Value) (vm.Value, error) {
		name := argAt(args, 0).ToString()
		switch name {
		case "natives":
			return vm.NewValueFromPlainObject(newObject(vmInst)), nil
		case "constants":
			out := newObject(vmInst)
			if os, err := loader.requireNative("os"); err == nil {
				if c, err := vmInst.GetProperty(os, "constants"); err == nil {
					out.SetOwn("os", c)
				}
			}
			for _, mod := range []string{"fs", "crypto", "zlib"} {
				if m, err := loader.requireNative(mod); err == nil {
					if c, err := vmInst.GetProperty(m, "constants"); err == nil {
						out.SetOwn(mod, c)
					}
				}
			}
			return vm.NewValueFromPlainObject(out), nil
		}
		return vm.Undefined, newErrorWithProps(vmInst, "Error", "No such module: "+name)
	})
	method("dlopen", 3, func(args []vm.Value) (vm.Value, error) {
		module := argAt(args, 0)
		exports := vm.Undefined
		if module.Type() == vm.TypeObject {
			exports, _ = vmInst.GetProperty(module, "exports")
		}
		if isNullish(exports) {
			return vm.Undefined, newErrorWithProps(vmInst, "TypeError", "Cannot convert undefined or null to object")
		}
		filename := argAt(args, 1).ToString()
		detail := "noderati cannot load native (Node-API) addons"
		if _, err := os.Stat(filename); err != nil {
			detail = "tried: '" + filename + "' (no such file)"
		}
		return vm.Undefined, newErrorWithProps(vmInst, "Error",
			fmt.Sprintf("dlopen(%s, 0x0001): %s", filename, detail), "code", "ERR_DLOPEN_FAILED")
	})

	method("setUncaughtExceptionCaptureCallback", 1, func(args []vm.Value) (vm.Value, error) {
		fn := argAt(args, 0)
		if fn.Type() == vm.TypeNull {
			state.captureCallback = vm.Undefined
			return vm.Undefined, nil
		}
		if !fn.IsCallable() {
			return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
				`The "fn" argument must be of type function or null.`+receivedSuffix(vmInst, fn))
		}
		if state.captureCallback.IsCallable() {
			return vm.Undefined, newErrorWithProps(vmInst, "Error",
				"`process.setupUncaughtExceptionCapture()` was called while a capture callback was already active",
				"code", "ERR_UNCAUGHT_EXCEPTION_CAPTURE_ALREADY_SET")
		}
		state.captureCallback = fn
		return vm.Undefined, nil
	})
	method("hasUncaughtExceptionCaptureCallback", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.BooleanValue(state.captureCallback.IsCallable()), nil
	})
	method("addUncaughtExceptionCaptureCallback", 1, func(args []vm.Value) (vm.Value, error) {
		fn := argAt(args, 0)
		if !fn.IsCallable() {
			return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
				`The "fn" argument must be of type function.`+receivedSuffix(vmInst, fn))
		}
		state.captureExtra = append(state.captureExtra, fn)
		return vm.Undefined, nil
	})

	installCredentialSetters(vmInst, proc)

	refUnref := func(name, symbolKey string) {
		method(name, 1, func(args []vm.Value) (vm.Value, error) {
			obj := argAt(args, 0)
			if obj.Type() != vm.TypeObject && !obj.IsCallable() {
				return vm.Undefined, nil
			}
			if fn, err := jsReflectGet(vmInst, obj, jsSymbolFor(vmInst, symbolKey)); err == nil && fn.IsCallable() {
				_, err := vmInst.Call(fn, obj, nil)
				return vm.Undefined, err
			}
			if fn, err := vmInst.GetProperty(obj, name); err == nil && fn.IsCallable() {
				_, err := vmInst.Call(fn, obj, nil)
				return vm.Undefined, err
			}
			return vm.Undefined, nil
		})
	}
	refUnref("ref", "nodejs.ref")
	refUnref("unref", "nodejs.unref")
	method("getActiveResourcesInfo", 0, func(_ []vm.Value) (vm.Value, error) {
		return vm.NewArrayWithArgs(nil), nil
	})

	finalization := newObject(vmInst)
	register := func(name string, beforeExit bool) {
		warned := false
		finalization.SetOwn(name, vm.NewNativeFunction(2, false, name, func(args []vm.Value) (vm.Value, error) {
			if !warned {
				warned = true
				emitProcessWarning(vmInst, "process.finalization."+name+" is an experimental feature and might change at any time", "ExperimentalWarning")
			}
			obj, cb := argAt(args, 0), argAt(args, 1)
			if obj.Type() != vm.TypeObject && !obj.IsCallable() {
				return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
					`The "obj" argument must be of type object.`+receivedSuffix(vmInst, obj))
			}
			if !cb.IsCallable() {
				return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
					`The "callback" argument must be of type function.`+receivedSuffix(vmInst, cb))
			}
			ref := obj
			if ctor, ok := vmInst.GetGlobal("WeakRef"); ok {
				if w, err := vmInst.Construct(ctor, []vm.Value{obj}); err == nil {
					ref = w
				}
			}
			state.finalizers = append(state.finalizers, processFinalizer{ref: ref, callback: cb, beforeExit: beforeExit})
			return vm.Undefined, nil
		}))
	}
	register("register", false)
	register("registerBeforeExit", true)
	finalization.SetOwn("unregister", vm.NewNativeFunction(1, false, "unregister", func(args []vm.Value) (vm.Value, error) {
		obj := argAt(args, 0)
		kept := state.finalizers[:0]
		for _, f := range state.finalizers {
			if derefFinalizer(vmInst, f) != obj {
				kept = append(kept, f)
			}
		}
		state.finalizers = kept
		return vm.Undefined, nil
	}))
	proc.SetOwn("finalization", vm.NewValueFromPlainObject(finalization))

	proc.SetOwn("report", processReport(vmInst, proc))

	flags := make([]vm.Value, len(nodeEnvironmentFlags))
	for i, f := range nodeEnvironmentFlags {
		flags[i] = vm.NewString(f)
	}
	if setCtor, ok := vmInst.GetGlobal("Set"); ok {
		if set, err := vmInst.Construct(setCtor, []vm.Value{vm.NewArrayWithArgs(flags)}); err == nil {
			proc.SetOwn("allowedNodeEnvironmentFlags", set)
		}
	}

	method("openStdin", 0, func(_ []vm.Value) (vm.Value, error) {
		stdin, err := vmInst.GetProperty(vm.NewValueFromPlainObject(proc), "stdin")
		if err != nil {
			return vm.Undefined, err
		}
		if resume, err := vmInst.GetProperty(stdin, "resume"); err == nil && resume.IsCallable() {
			if _, err := vmInst.Call(resume, stdin, nil); err != nil {
				return vm.Undefined, err
			}
		}
		return stdin, nil
	})

	yes = true
	proc.DefineAccessorProperty("sourceMapsEnabled",
		vm.NewNativeFunction(0, false, "get sourceMapsEnabled", func(_ []vm.Value) (vm.Value, error) {
			return vm.BooleanValue(state.sourceMaps[0]), nil
		}), true, vm.Undefined, false, &yes, &yes)
	method("setSourceMapsEnabled", 1, func(args []vm.Value) (vm.Value, error) {
		v := argAt(args, 0)
		if v.Type() != vm.TypeBoolean {
			return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
				`The "enabled" argument must be of type boolean.`+receivedSuffix(vmInst, v))
		}
		state.sourceMaps = [3]bool{v.IsTruthy(), false, false}
		return vm.Undefined, nil
	})

	method("loadEnvFile", 1, func(args []vm.Value) (vm.Value, error) {
		path := ".env"
		if a := argAt(args, 0); !a.IsUndefined() {
			if fileURL, ok := urlHref(vmInst, a); ok {
				a = vm.NewString(fileURL)
			}
			if !a.IsString() {
				return vm.Undefined, typeErr("ERR_INVALID_ARG_TYPE",
					`The "path" argument must be of type string or an instance of Buffer or URL.`+receivedSuffix(vmInst, a))
			}
			path = a.ToString()
			if strings.HasPrefix(path, "file:") {
				if p, err := fileURLStringToPath(path); err == nil {
					path = p
				}
			}
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return vm.Undefined, wrapFsErr(vmInst, "open", path, err)
		}
		envVal, _ := proc.GetOwn("env")
		env := envVariables(envVal)
		for _, kv := range parseDotenv(string(data)) {
			if _, exists := os.LookupEnv(kv[0]); exists {
				continue
			}
			_ = os.Setenv(kv[0], kv[1])
			if env != nil {
				env.SetOwn(kv[0], vm.NewString(kv[1]))
			}
		}
		return vm.Undefined, nil
	})

	installEmitWarning(vmInst, proc)
	installFatalException(vmInst, proc)

	// process.exit(code): records the code, emits 'exit' once, then exits.
	method("exit", 1, func(args []vm.Value) (vm.Value, error) {
		if c := argAt(args, 0); !c.IsUndefined() {
			if err := setProcessExitCode(vmInst, c); err != nil {
				return vm.Undefined, err
			}
		}
		code := ProcessExitCodeVM(vmInst)
		emitProcessExit(vmInst, code)
		return vm.Undefined, endProgram(vmInst, ProcessExitCodeVM(vmInst))
	})
}

// installFatalException is process._fatalException, which Node calls with an
// exception nothing caught, and which says whether a handler took it.
func installFatalException(vmInst *vm.VM, proc *vm.PlainObject) {
	proc.SetOwnNonEnumerable("_fatalException", vm.NewNativeFunction(1, false, "_fatalException", func(args []vm.Value) (vm.Value, error) {
		return vm.BooleanValue(handleUncaught(vmInst, argAt(args, 0), "uncaughtException")), vmInst.CheckCancelled()
	}))
}

// fatalExceptionRemoved reports that the program has replaced
// process._fatalException with something that is no function: Node then
// ends with status 6, without a word.
func fatalExceptionRemoved(vmInst *vm.VM) bool {
	proc, ok := vmInst.GetGlobal("process")
	if !ok || proc.AsPlainObject() == nil {
		return false
	}
	fn, ok := proc.AsPlainObject().GetOwn("_fatalException")
	return ok && !fn.IsCallable()
}

// emitProcessWarning calls process.emitWarning(message, type).
func emitProcessWarning(vmInst *vm.VM, message, typ string, code ...string) {
	proc, ok := vmInst.GetGlobal("process")
	if !ok {
		return
	}
	fn, err := vmInst.GetProperty(proc, "emitWarning")
	if err != nil || !fn.IsCallable() {
		return
	}
	args := []vm.Value{vm.NewString(message), vm.NewString(typ)}
	if len(code) > 0 {
		args = append(args, vm.NewString(code[0]))
	}
	_, _ = vmInst.Call(fn, proc, args)
}

// emitWarningSync is Node's: the warning is out before a fatal error can end
// the program.
func emitWarningSync(vmInst *vm.VM, message string) {
	ctor, _ := vmInst.GetGlobal("Error")
	w, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(message)})
	if emit := processStateFor(vmInst).emitWarning; err == nil && emit != nil {
		if obj := w.AsPlainObject(); obj != nil {
			obj.SetOwn("name", vm.NewString("Warning"))
		}
		emit(w)
	}
}

// installEmitWarning is process.emitWarning: builds the warning Error,
// emits 'warning' on the next tick and prints it to stderr the way Node's
// default handler does (unless --no-warnings).
func installEmitWarning(vmInst *vm.VM, proc *vm.PlainObject) {
	rt := vmInst.GetAsyncRuntime()
	hinted := false
	emit := func(w vm.Value) {
		if !hasExecArg(vmInst, "--no-warnings") {
			msg, _ := vmInst.GetProperty(w, "message")
			n, _ := vmInst.GetProperty(w, "name")
			c, _ := vmInst.GetProperty(w, "code")
			d, _ := vmInst.GetProperty(w, "detail")
			line := fmt.Sprintf("(node:%d) ", os.Getpid())
			if c.IsString() {
				line += "[" + c.ToString() + "] "
			}
			line += n.ToString() + ": " + msg.ToString()
			if hasExecArg(vmInst, "--trace-warnings") {
				if st, err := vmInst.GetProperty(w, "stack"); err == nil && st.IsString() {
					line = fmt.Sprintf("(node:%d) %s", os.Getpid(), st.ToString())
				}
			}
			if d.IsString() {
				line += "\n" + d.ToString()
			}
			line += "\n"
			// One hint per process, naming the flag for the first
			// warning shown (Node's traceWarningHelperShown).
			if !hinted {
				flag := "--trace-warnings"
				if n.ToString() == "DeprecationWarning" {
					flag = "--trace-deprecation"
				}
				if !hasExecArg(vmInst, flag) {
					hinted = true
					line += "(Use `node " + flag + " ...` to show where the warning was created)\n"
				}
			}
			// Node prints through console.error, so one
			// process.stderr.write call that a program may replace.
			writeProcessStderr(vmInst, proc, line)
		}
		emitOnObject(vmInst, proc, "warning", w)
	}
	processStateFor(vmInst).emitWarning = emit
	proc.SetOwn("emitWarning", vm.NewNativeFunction(4, false, "emitWarning", func(args []vm.Value) (vm.Value, error) {
		warning := argAt(args, 0)
		typ, code, detail := "Warning", vm.Undefined, vm.Undefined
		if opts := argAt(args, 1); opts.Type() == vm.TypeObject {
			if v, err := vmInst.GetProperty(opts, "type"); err == nil && v.IsString() {
				typ = v.ToString()
			}
			code, _ = vmInst.GetProperty(opts, "code")
			detail, _ = vmInst.GetProperty(opts, "detail")
		} else {
			if opts.IsString() {
				typ = opts.ToString()
			}
			if c := argAt(args, 2); c.IsString() {
				code = c
			}
		}
		if warning.IsString() {
			ctor, _ := vmInst.GetGlobal("Error")
			w, err := vmInst.Construct(ctor, []vm.Value{warning})
			if err != nil {
				return vm.Undefined, err
			}
			if obj := w.AsPlainObject(); obj != nil {
				obj.SetOwn("name", vm.NewString(typ))
				if code.IsString() {
					obj.SetOwn("code", code)
				}
				if detail.IsString() {
					obj.SetOwn("detail", detail)
				}
			}
			warning = w
		} else if warning.Type() != vm.TypeObject {
			return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
				`The "warning" argument must be of type string or an instance of Error.`+receivedSuffix(vmInst, warning))
		}
		name, _ := vmInst.GetProperty(warning, "name")
		if name.ToString() == "DeprecationWarning" {
			if nd, ok := proc.GetOwn("noDeprecation"); (ok && nd.IsTruthy()) || hasExecArg(vmInst, "--no-deprecation") {
				return vm.Undefined, nil
			}
			if td, ok := proc.GetOwn("throwDeprecation"); (ok && td.IsTruthy()) || hasExecArg(vmInst, "--throw-deprecation") {
				return vm.Undefined, &simpleException{exception: warning, message: name.ToString()}
			}
		}
		rt.ScheduleNextTick(func() { emit(warning) })
		return vm.Undefined, nil
	}))
}

// urlHref returns v.href for a URL object.
func urlHref(vmInst *vm.VM, v vm.Value) (string, bool) {
	if v.Type() != vm.TypeObject {
		return "", false
	}
	href, err := vmInst.GetProperty(v, "href")
	if err != nil || !href.IsString() {
		return "", false
	}
	return href.ToString(), true
}

func ownStringKeys(vmInst *vm.VM, obj vm.Value) []string {
	keys, err := vmInst.Call(jsGlobalMethod(vmInst, "Object", "keys"), vm.Undefined, []vm.Value{obj})
	if err != nil || !keys.IsArray() {
		return nil
	}
	arr := keys.AsArray()
	out := make([]string, arr.Length())
	for i := range out {
		out[i] = arr.Get(i).ToString()
	}
	return out
}

func derefFinalizer(vmInst *vm.VM, f processFinalizer) vm.Value {
	if deref, err := vmInst.GetProperty(f.ref, "deref"); err == nil && deref.IsCallable() {
		if v, err := vmInst.Call(deref, f.ref, nil); err == nil {
			return v
		}
		return vm.Undefined
	}
	return f.ref
}

// runFinalizers calls the process.finalization callbacks registered for
// this phase whose objects are still alive.
func runFinalizers(vmInst *vm.VM, beforeExit bool) {
	state := processStateFor(vmInst)
	event := "exit"
	if beforeExit {
		event = "beforeExit"
	}
	var keep []processFinalizer
	for _, f := range state.finalizers {
		if f.beforeExit != beforeExit {
			keep = append(keep, f)
			continue
		}
		if obj := derefFinalizer(vmInst, f); !obj.IsUndefined() {
			if _, err := vmInst.Call(f.callback, vm.Undefined, []vm.Value{obj, vm.NewString(event)}); err != nil {
				reportUncaughtCallbackException(vmInst, err)
			}
		}
	}
	state.finalizers = keep
}

// syscallErrnoInfo is (code, negative errno, description) for a syscall error.
func syscallErrnoInfo(err error) (string, int, string) {
	var errno syscall.Errno
	if errors.As(err, &errno) {
		code := errnoToCode[errno]
		if code == "" {
			code = strings.ToUpper(unix.ErrnoName(errno))
		}
		return code, -int(errno), errno.Error()
	}
	return "UNKNOWN", -1, err.Error()
}

// installCredentialSetters adds process.setuid/setgid/seteuid/setegid/
// setgroups/initgroups. Failures are thrown the way Node's
// ErrnoException is: "EPERM, Operation not permitted" with a positive
// errno.
func installCredentialSetters(vmInst *vm.VM, proc *vm.PlainObject) {
	errnoErr := func(syscallName string, err error) error {
		var errno syscall.Errno
		if !errors.As(err, &errno) {
			return newErrorWithProps(vmInst, "Error", err.Error())
		}
		code := errnoToCode[errno]
		if code == "" {
			code = unix.ErrnoName(errno)
		}
		desc := errno.Error()
		if desc != "" {
			desc = strings.ToUpper(desc[:1]) + desc[1:]
		}
		return newErrorWithProps(vmInst, "Error", code+", "+desc,
			"errno", int(errno), "code", code, "syscall", syscallName)
	}
	idArg := func(v vm.Value, name string, lookup func(string) (int, bool)) (int, error) {
		switch {
		case v.IsNumber():
			return int(v.ToFloat()), nil
		case v.IsString():
			if id, ok := lookup(v.ToString()); ok {
				return id, nil
			}
			kind := "User"
			if name == "gid" || name == "group" {
				kind = "Group"
			}
			return 0, newErrorWithProps(vmInst, "Error",
				kind+" identifier does not exist: "+v.ToString(), "code", "ERR_UNKNOWN_CREDENTIAL")
		}
		return 0, newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
			`The "id" argument must be one of type number or string.`+receivedSuffix(vmInst, v))
	}
	lookupUser := func(name string) (int, bool) {
		u, err := user.Lookup(name)
		if err != nil {
			return 0, false
		}
		id, err := strconv.Atoi(u.Uid)
		return id, err == nil
	}
	lookupGroup := func(name string) (int, bool) {
		g, err := user.LookupGroup(name)
		if err != nil {
			return 0, false
		}
		id, err := strconv.Atoi(g.Gid)
		return id, err == nil
	}
	setter := func(name, kind string, lookup func(string) (int, bool), set func(int) error) {
		proc.SetOwn(name, vm.NewNativeFunction(1, false, name, func(args []vm.Value) (vm.Value, error) {
			id, err := idArg(argAt(args, 0), kind, lookup)
			if err != nil {
				return vm.Undefined, err
			}
			if err := set(id); err != nil {
				return vm.Undefined, errnoErr(name, err)
			}
			return vm.Undefined, nil
		}))
	}
	setter("setuid", "uid", lookupUser, unix.Setuid)
	setter("setgid", "gid", lookupGroup, unix.Setgid)
	setter("seteuid", "uid", lookupUser, sysSeteuid)
	setter("setegid", "gid", lookupGroup, sysSetegid)
	proc.SetOwn("setgroups", vm.NewNativeFunction(1, false, "setgroups", func(args []vm.Value) (vm.Value, error) {
		list := argAt(args, 0)
		if !list.IsArray() {
			return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
				`The "groups" argument must be an instance of Array.`+receivedSuffix(vmInst, list))
		}
		var gids []int
		for i := 0; i < list.AsArray().Length(); i++ {
			gid, err := idArg(list.AsArray().Get(i), "group", lookupGroup)
			if err != nil {
				return vm.Undefined, err
			}
			gids = append(gids, gid)
		}
		if err := unix.Setgroups(gids); err != nil {
			return vm.Undefined, errnoErr("setgroups", err)
		}
		return vm.Undefined, nil
	}))
	proc.SetOwn("initgroups", vm.NewNativeFunction(2, false, "initgroups", func(args []vm.Value) (vm.Value, error) {
		u := argAt(args, 0)
		var account *user.User
		var err error
		switch {
		case u.IsNumber():
			account, err = user.LookupId(strconv.Itoa(int(u.ToFloat())))
		case u.IsString():
			account, err = user.Lookup(u.ToString())
		default:
			return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
				`The "user" argument must be one of type number or string.`+receivedSuffix(vmInst, u))
		}
		if err != nil {
			return vm.Undefined, newErrorWithProps(vmInst, "Error",
				"User identifier does not exist: "+u.ToString(), "code", "ERR_UNKNOWN_CREDENTIAL")
		}
		extra, err := idArg(argAt(args, 1), "group", lookupGroup)
		if err != nil {
			return vm.Undefined, err
		}
		gids := []int{extra}
		if ids, err := account.GroupIds(); err == nil {
			for _, s := range ids {
				if id, err := strconv.Atoi(s); err == nil && id != extra {
					gids = append(gids, id)
				}
			}
		}
		if len(gids) > maxSupplementaryGroups {
			gids = gids[:maxSupplementaryGroups]
		}
		if err := unix.Setgroups(gids); err != nil {
			return vm.Undefined, errnoErr("initgroups", err)
		}
		return vm.Undefined, nil
	}))
}

// parseDotenv parses .env content the way Node's process.loadEnvFile /
// util.parseEnv do: KEY=value lines, optional "export ", # comments,
// single/double/backtick quotes (double quotes expand \n), multi-line
// quoted values.
func parseDotenv(content string) [][2]string {
	var out [][2]string
	content = strings.ReplaceAll(content, "\r\n", "\n")
	lines := strings.Split(content, "\n")
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(lines[i])
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		key, value, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key = strings.TrimSpace(key)
		value = strings.TrimSpace(value)
		if key == "" {
			continue
		}
		if len(value) > 0 && (value[0] == '"' || value[0] == '\'' || value[0] == '`') {
			quote := value[0]
			rest := value[1:]
			// Gather following lines until the closing quote.
			for !strings.Contains(rest, string(quote)) && i+1 < len(lines) {
				i++
				rest += "\n" + lines[i]
			}
			if end := strings.IndexByte(rest, quote); end >= 0 {
				value = rest[:end]
				if quote == '"' {
					value = strings.ReplaceAll(value, `\n`, "\n")
				}
				out = append(out, [2]string{key, value})
				continue
			}
			value = string(quote) + rest
		}
		if hash := strings.Index(value, " #"); hash >= 0 {
			value = value[:hash]
		} else if strings.HasPrefix(value, "#") {
			value = ""
		}
		out = append(out, [2]string{key, strings.TrimSpace(value)})
	}
	return out
}

// emitProcessExit emits process 'exit' once (finalizers first).
func emitProcessExit(vmInst *vm.VM, code int) {
	state := processStateFor(vmInst)
	if state.exitEmitted {
		return
	}
	state.exitEmitted = true
	procVal, ok := vmInst.GetGlobal("process")
	if !ok {
		return
	}
	proc := procVal.AsPlainObject()
	if proc == nil {
		return
	}
	proc.SetOwn("_exiting", vm.True)
	// Listeners see the final status in process.exitCode too (an uncaught
	// exception's 1, process.exit(n)'s n).
	if code != 0 {
		processStateFor(vmInst).exitCode = vm.NumberValue(float64(code))
	}
	sweepNativeExportGlobals(vmInst, true)
	if listenerCount(proc, "exit") > 0 {
		emitOnObject(vmInst, proc, "exit", vm.NumberValue(float64(code)))
	}
	runFinalizers(vmInst, false)
}

// ProcessExitCodeVM is process.exitCode as an exit status.
func ProcessExitCodeVM(vmInst *vm.VM) int {
	if vmInst == nil || vmInst.GlobalObject == nil {
		return 0
	}
	procVal, ok := vmInst.GlobalObject.GetOwn("process")
	if !ok {
		return 0
	}
	proc := procVal.AsPlainObject()
	if proc == nil {
		return 0
	}
	code := processStateFor(vmInst).exitCode
	switch {
	case code.IsNumber():
		return int(code.ToFloat())
	case code.IsString():
		if n, err := strconv.Atoi(code.ToString()); err == nil {
			return n
		}
	}
	return 0
}

// Finish runs the event loop to completion the way Node ends a process:
// drain, emit 'beforeExit' (looping while its listeners schedule more
// work), then emit 'exit'. Returns the exit status.
func Finish(p *driver.Paserati) int {
	vmInst := p.GetVM()
	if vmInst == nil {
		return 0
	}
	rt := vmInst.GetAsyncRuntime()
	procVal, _ := vmInst.GetGlobal("process")
	proc := procVal.AsPlainObject()
	for i := 0; i < 1000; i++ {
		vmInst.DrainUntilIdle()
		if proc == nil {
			break
		}
		hasFinalizers := false
		for _, f := range processStateFor(vmInst).finalizers {
			hasFinalizers = hasFinalizers || f.beforeExit
		}
		if listenerCount(proc, "beforeExit") == 0 && !hasFinalizers {
			break
		}
		emitOnObject(vmInst, proc, "beforeExit", vm.NumberValue(float64(ProcessExitCodeVM(vmInst))))
		runFinalizers(vmInst, true)
		// Like Node's callback scope around the emit: ticks and microtasks
		// the listeners queued (console.log's stream write queues one)
		// run now and don't count as keeping the loop alive.
		for i := 0; i < 1000 && (rt.RunNextTicks() || rt.RunUntilIdle()); i++ {
		}
		if !rt.HasPendingWork() && !rt.HasPendingTimers() && !rt.HasPendingExternalOps() {
			vmInst.DrainUntilIdle()
			break
		}
	}
	code := ProcessExitCodeVM(vmInst)
	emitProcessExit(vmInst, code)
	return ProcessExitCodeVM(vmInst)
}

// IsESMEntry reports whether the entry script filename should run as an
// ES module (Node's format rules: extension, package.json "type", then
// syntax detection).
func IsESMEntry(filename, source string) bool {
	return cjsFormat(filename, source) == "module"
}

// HandleTopLevelErrors gives a thrown top-level exception to the
// uncaught-exception machinery; true means it was handled and the
// process carries on.
func HandleTopLevelErrors(p *driver.Paserati, errs []perrors.PaseratiError) bool {
	if len(errs) == 0 {
		return true
	}
	if ee, ok := errs[0].(vm.ExceptionError); ok {
		return HandleUncaughtException(p.GetVM(), ee.GetExceptionValue())
	}
	// Code given as a string (-e, an eval worker) reports what it threw so.
	if rt, ok := errs[0].(*perrors.RuntimeError); ok && rt.Thrown != nil {
		if thrown, ok := rt.Thrown.(vm.Value); ok {
			return HandleUncaughtException(p.GetVM(), thrown)
		}
	}
	return false
}

// ExitAfterUncaught emits 'exit' with code 1 after an unhandled
// top-level exception has been reported, returning the status to exit with.
func ExitAfterUncaught(p *driver.Paserati) int {
	vmInst := p.GetVM()
	processStateFor(vmInst).exitCode = vm.NumberValue(1)
	emitProcessExit(vmInst, 1)
	return ProcessExitCodeVM(vmInst)
}

// HandleUncaughtException routes an exception that reached the top level
// to the uncaught-exception capture callback or process 'uncaughtException'
// listeners. Returns false when nothing handled it (the process should
// then print it and exit 1).
func HandleUncaughtException(vmInst *vm.VM, exception vm.Value) bool {
	return handleUncaught(vmInst, exception, "uncaughtException")
}

// handleUncaught is HandleUncaughtException with the origin Node passes
// as the listeners' second argument ("unhandledRejection" for a rejection
// raised as an uncaught exception).
func handleUncaught(vmInst *vm.VM, exception vm.Value, origin string) bool {
	state := processStateFor(vmInst)
	if fatalExceptionRemoved(vmInst) {
		_ = endProgram(vmInst, 6)
		return true
	}
	// As Node: an exception thrown by the handler itself is fatal, exit
	// code 7, rather than going back to the handler.
	if state.inUncaught {
		printFatalException(vmInst, exception)
		if ts := threadOf(vmInst); ts != nil && ts.worker != nil {
			emitProcessExit(vmInst, exitCodeOfHandler(vmInst)) // a process ends without 'exit'
		}
		_ = endProgram(vmInst, exitCodeOfHandler(vmInst))
		return true
	}
	state.inUncaught = true
	defer func() { state.inUncaught = false }()
	if state.captureCallback.IsCallable() || len(state.captureExtra) > 0 {
		handled := false
		for _, cb := range append([]vm.Value{state.captureCallback}, state.captureExtra...) {
			if !cb.IsCallable() {
				continue
			}
			res, err := vmInst.Call(cb, vm.Undefined, []vm.Value{exception})
			if err != nil {
				// As in Node, a handler that throws is fatal: report what
				// it threw and exit 7 (abort under the flag).
				if ee, ok := err.(vm.ExceptionError); ok {
					exception = ee.GetExceptionValue()
				}
				printFatalException(vmInst, exception)
				if abortOnUncaught(vmInst) {
					_ = endProgram(vmInst, 134)
				}
				_ = endProgram(vmInst, exitCodeOfHandler(vmInst))
				return true
			}
			// An explicit false (node:domain's handler with no active
			// domain) passes the exception on.
			if res.Type() != vm.TypeBoolean || res.IsTruthy() {
				handled = true
			}
		}
		if handled {
			return true
		}
	}
	// --abort-on-uncaught-exception aborts where V8 would, at the throw:
	// 'uncaughtException' listeners do not prevent it, a capture callback
	// (or a domain with an 'error' listener, above) does.
	if abortOnUncaught(vmInst) && !state.captureCallback.IsCallable() {
		printFatalException(vmInst, exception)
		_ = endProgram(vmInst, 134)
		return true
	}
	procVal, ok := vmInst.GetGlobal("process")
	if !ok {
		return false
	}
	proc := procVal.AsPlainObject()
	if proc == nil || listenerCount(proc, "uncaughtException") == 0 {
		return false
	}
	emitOnObject(vmInst, proc, "uncaughtException", exception, vm.NewString(origin))
	return true
}

// printFatalException writes an exception that ends the process to stderr.
func printFatalException(vmInst *vm.VM, exception vm.Value) {
	if reportWorkerError(vmInst, exception) {
		return
	}
	shown := exception.Inspect()
	if exception.IsObject() {
		if st, err := vmInst.GetProperty(exception, "stack"); err == nil && st.IsString() {
			shown = st.ToString()
		}
	}
	fmt.Fprintln(os.Stderr, shown)
}

func abortOnUncaught(vmInst *vm.VM) bool {
	if ts := threadOf(vmInst); ts != nil && ts.worker != nil {
		return false // the flag is about the program, not its workers
	}
	for _, a := range optionsOf(vmInst).execArgv {
		if a == "--abort-on-uncaught-exception" || a == "--abort_on_uncaught_exception" {
			return true
		}
	}
	return false
}

// setProcessExitCode is process.exitCode's setter: like Node, an integer
// (or a string of one), null or undefined.
func setProcessExitCode(vmInst *vm.VM, v vm.Value) error {
	if !isNullish(v) {
		n := v
		if v.IsString() {
			f, err := strconv.ParseFloat(strings.TrimSpace(v.ToString()), 64)
			if err != nil || strings.TrimSpace(v.ToString()) == "" {
				return newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
					`The "code" argument must be of type number.`+receivedSuffix(vmInst, v))
			}
			n = vm.NumberValue(f)
		} else if !v.IsNumber() {
			return newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
				`The "code" argument must be of type number.`+receivedSuffix(vmInst, v))
		}
		if f := n.ToFloat(); f != math.Trunc(f) || math.IsInf(f, 0) {
			return newErrorWithProps(vmInst, "RangeError",
				fmt.Sprintf(`The value of "code" is out of range. It must be an integer. Received %s`, n.ToString()),
				"code", "ERR_OUT_OF_RANGE")
		}
	}
	processStateFor(vmInst).exitCode = v
	return nil
}

// writeProcessStderr writes s with process.stderr.write, as Node's console
// does, or straight to the stderr file when that is missing or throws.
func writeProcessStderr(vmInst *vm.VM, proc *vm.PlainObject, s string) {
	if stderr, ok := proc.Get("stderr"); ok && stderr.IsObject() {
		if write, err := vmInst.GetProperty(stderr, "write"); err == nil && write.IsCallable() {
			if _, err := vmInst.Call(write, stderr, []vm.Value{vm.NewString(s)}); err == nil {
				return
			}
		}
	}
	fmt.Fprint(os.Stderr, s)
}

// programStderr is where the host's own messages about the program go: a
// worker's are part of its process.stderr.
func programStderr(vmInst *vm.VM) io.Writer {
	if ts := threadOf(vmInst); ts == nil || ts.worker == nil {
		return os.Stderr
	}
	return processStderr{vmInst}
}

type processStderr struct{ vm *vm.VM }

func (w processStderr) Write(text []byte) (int, error) {
	if proc, ok := w.vm.GetGlobal("process"); ok {
		writeProcessStderr(w.vm, proc.AsPlainObject(), string(text))
	}
	return len(text), nil
}
