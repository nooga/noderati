package host

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/nooga/paserati/pkg/driver"

	"github.com/nooga/paserati/pkg/vm"
)

// Unhandled promise rejections on the main thread, as Node's
// lib/internal/process/promises.js handles them. paserati reports each
// promise still rejected without a handler when the microtask queue
// drains (the point where Node runs processPromiseRejections); the
// --unhandled-rejections mode then decides what happens:
//
//   - throw (default): emit 'unhandledRejection'; with no listener, the
//     reason (or an UnhandledPromiseRejection error wrapping a non-error)
//     becomes an uncaught exception whose origin is "unhandledRejection".
//   - strict: the uncaught exception first, then the event, then a
//     warning if nothing listened.
//   - warn: the event and always a warning.
//   - warn-with-error-code: the event; with no listener a warning and exit
//     code 1.
//   - none: the event only.
//
// Without this every rejection was dropped silently, so a test's
// `(async () => {...})().then(common.mustCall())` whose body threw exited
// 0 and reported only the uncalled mustCall.
//
// Not covered: 'rejectionHandled' and PromiseRejectionHandledWarning, for
// a handler attached after the report. paserati has no hook for that yet
// (Node's kPromiseHandlerAddedAfterReject).

func installUnhandledRejections(p *driver.Paserati) {
	vmInst := p.GetVM()
	mode := unhandledRejectionsMode()
	rejectionInspect.Store(vmInst, func(v vm.Value) string {
		if rec, err := p.LoadModule("util", "."); err == nil {
			if fn, ok := rec.GetExportValues()["inspect"]; ok && fn.IsCallable() {
				if s, err := vmInst.Call(fn, vm.Undefined, []vm.Value{v}); err == nil {
					return s.ToString()
				}
			}
		}
		return v.Inspect()
	})
	vmInst.SetUnhandledRejectionHandler(func(reason, promise vm.Value) {
		processUnhandledRejection(vmInst, mode, reason, promise)
	})
}

func unhandledRejectionsMode() string {
	for i, a := range ExecArgv {
		if v, ok := strings.CutPrefix(a, "--unhandled-rejections="); ok {
			return v
		}
		if a == "--unhandled-rejections" && i+1 < len(ExecArgv) {
			return ExecArgv[i+1]
		}
	}
	return "throw"
}

func processUnhandledRejection(vmInst *vm.VM, mode string, reason, promise vm.Value) {
	state := processStateFor(vmInst)
	state.rejectionID++
	uid := state.rejectionID
	switch mode {
	case "none":
		emitUnhandledRejection(vmInst, reason, promise)
	case "warn":
		emitUnhandledRejection(vmInst, reason, promise)
		emitUnhandledRejectionWarning(vmInst, reason, uid)
	case "strict":
		raiseUnhandledRejection(vmInst, reason)
		if !emitUnhandledRejection(vmInst, reason, promise) {
			emitUnhandledRejectionWarning(vmInst, reason, uid)
		}
	case "warn-with-error-code":
		if !emitUnhandledRejection(vmInst, reason, promise) {
			emitUnhandledRejectionWarning(vmInst, reason, uid)
			state.exitCode = vm.NumberValue(1)
		}
	default: // throw
		if !emitUnhandledRejection(vmInst, reason, promise) {
			raiseUnhandledRejection(vmInst, reason)
		}
	}
}

// emitUnhandledRejection is process.emit('unhandledRejection', reason,
// promise); true when a listener took it. A listener's own exception is
// an uncaught exception.
func emitUnhandledRejection(vmInst *vm.VM, reason, promise vm.Value) bool {
	proc, ok := vmInst.GetGlobal("process")
	if !ok {
		return false
	}
	emit, err := vmInst.GetProperty(proc, "emit")
	if err != nil || !emit.IsCallable() {
		return false
	}
	res, err := vmInst.Call(emit, proc, []vm.Value{vm.NewString("unhandledRejection"), reason, promise})
	if err != nil {
		reportUncaughtCallbackException(vmInst, err)
		return true
	}
	return res.IsTruthy()
}

// isErrorLike is Node's test for a reason that is raised as is: an object
// with an own "stack".
func isErrorLike(v vm.Value) bool {
	if !v.IsObject() {
		return false
	}
	if obj := v.AsPlainObject(); obj != nil {
		_, ok := obj.GetOwn("stack")
		return ok
	}
	return false
}

// raiseUnhandledRejection is Node's triggerUncaughtException(err, true):
// 'uncaughtException' listeners get origin "unhandledRejection"; with none
// the process prints the error and exits 1.
func raiseUnhandledRejection(vmInst *vm.VM, reason vm.Value) {
	err := reason
	if !isErrorLike(reason) {
		err = newUnhandledPromiseRejection(vmInst, reason)
	}
	if workerUncaught(vmInst, &simpleException{exception: err, message: "unhandled rejection"}) {
		return
	}
	if handleUncaught(vmInst, err, "unhandledRejection") {
		return
	}
	fmt.Fprintln(os.Stderr, describeThrown(vmInst, err))
	emitProcessExit(vmInst, 1)
	osExit(1)
}

func newUnhandledPromiseRejection(vmInst *vm.VM, reason vm.Value) vm.Value {
	msg := "This error originated either by throwing inside of an async function " +
		"without a catch block, or by rejecting a promise which was not handled " +
		"with .catch(). The promise rejected with the reason \"" + noSideEffectsString(vmInst, reason) + "\"."
	ctor, _ := vmInst.GetGlobal("Error")
	e, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(msg)})
	if err != nil {
		return vm.NewString(msg)
	}
	if obj := e.AsPlainObject(); obj != nil {
		obj.SetOwn("code", vm.NewString("ERR_UNHANDLED_REJECTION"))
		obj.SetOwnNonEnumerable("name", vm.NewString("UnhandledPromiseRejection"))
		if st, err := vmInst.GetProperty(e, "stack"); err == nil && st.IsString() {
			obj.SetOwnNonEnumerable("stack", vm.NewString(strings.Replace(st.ToString(), "Error", "UnhandledPromiseRejection", 1)))
		}
	}
	return e
}

// noSideEffectsString is Node's noSideEffectsToString: util.inspect for
// objects, String() for primitives other than symbols.
func noSideEffectsString(vmInst *vm.VM, v vm.Value) string {
	if v.IsString() {
		return v.ToString()
	}
	if v.IsObject() || v.Type() == vm.TypeSymbol {
		return inspectForMessage(vmInst, v)
	}
	return v.ToString()
}

// rejectionInspect holds, per VM, util.inspect for the messages above.
var rejectionInspect sync.Map

func inspectForMessage(vmInst *vm.VM, v vm.Value) string {
	if f, ok := rejectionInspect.Load(vmInst); ok {
		return f.(func(vm.Value) string)(v)
	}
	return v.Inspect()
}

// describeThrown is what a fatal exception prints: its stack when it has
// one, else its inspection.
func describeThrown(vmInst *vm.VM, v vm.Value) string {
	shown := inspectForMessage(vmInst, v)
	if v.IsObject() {
		if st, err := vmInst.GetProperty(v, "stack"); err == nil && st.IsString() && st.ToString() != "" {
			shown = st.ToString()
		}
	}
	return shown
}

// emitUnhandledRejectionWarning is Node's: the reason (its stack when it is
// error-like) as an UnhandledPromiseRejectionWarning, then the generic
// warning naming the rejection id.
func emitUnhandledRejectionWarning(vmInst *vm.VM, reason vm.Value, uid int) {
	const name = "UnhandledPromiseRejectionWarning"
	text := noSideEffectsString(vmInst, reason)
	if isErrorLike(reason) {
		if st, err := vmInst.GetProperty(reason, "stack"); err == nil {
			text = st.ToString()
		}
	}
	emitProcessWarning(vmInst, text, name)
	msg := "Unhandled promise rejection. This error originated either by throwing " +
		"inside of an async function without a catch block, or by rejecting a promise " +
		"which was not handled with .catch(). To terminate the node process on unhandled " +
		"promise rejection, use the CLI flag `--unhandled-rejections=strict` (see " +
		"https://nodejs.org/api/cli.html#cli_unhandled_rejections_mode). " +
		fmt.Sprintf("(rejection id: %d)", uid)
	ctor, _ := vmInst.GetGlobal("Error")
	w, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(msg)})
	if err != nil {
		return
	}
	if obj := w.AsPlainObject(); obj != nil {
		obj.SetOwnNonEnumerable("name", vm.NewString(name))
		stack := name + ": " + msg
		if isErrorLike(reason) {
			if st, err := vmInst.GetProperty(reason, "stack"); err == nil {
				stack = st.ToString()
			}
		}
		obj.SetOwnNonEnumerable("stack", vm.NewString(stack))
	}
	proc, ok := vmInst.GetGlobal("process")
	if !ok {
		return
	}
	if fn, err := vmInst.GetProperty(proc, "emitWarning"); err == nil && fn.IsCallable() {
		_, _ = vmInst.Call(fn, proc, []vm.Value{w})
	}
}
