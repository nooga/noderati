package host

import (
	_ "embed"
	"errors"
	"io"
	"os"
	"syscall"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
	"golang.org/x/term"
)

//go:embed stdin.js
var stdinShim string

const stdinModule = "noderati:stdin"

const stdinChunkSize = 64 * 1024

// stdinReader is one read of fd 0 in flight on its own goroutine.
type stdinReader struct {
	cancel func()        // wakes a read that is still waiting; nil if it cannot be
	done   chan struct{} // closed when the goroutine has finished
	// cancelled is written by the goroutine before done is closed: it
	// stopped without taking any input.
	cancelled bool
}

// stdinSource is the host end of process.stdin. All of it is touched only
// on the JS thread.
type stdinSource struct {
	vmInst *vm.VM
	// Buffer.prototype as the host made it: chunks stay Buffers even if
	// user code reassigns globalThis.Buffer.
	bufferProto vm.Value
	callback    vm.Value // where the wanted chunk goes; Undefined when none is wanted
	reader      *stdinReader
	stopped     bool // the stream is paused
	unrefed     bool // stdin.unref()
	eof         bool
	held        bool // an external op keeps the event loop alive
}

// hold keeps the process alive exactly while input is being waited for.
func (s *stdinSource) hold() {
	want := s.reader != nil && !s.stopped && !s.unrefed
	if want == s.held {
		return
	}
	s.held = want
	rt := s.vmInst.GetAsyncRuntime()
	if want {
		rt.BeginExternalOp()
	} else {
		rt.EndExternalOp()
	}
}

func (s *stdinSource) start() {
	s.stopped = false
	if s.reader != nil || s.eof || s.callback.IsUndefined() {
		s.hold()
		return
	}
	r := &stdinReader{done: make(chan struct{})}
	fd := int(os.Stdin.Fd()) // fd 0, unless an embedder replaced os.Stdin
	wait, cancel, release := stdinWaiter(fd)
	r.cancel = cancel
	s.reader = r
	s.hold()
	rt := s.vmInst.GetAsyncRuntime()
	go func() {
		defer release()
		buf := make([]byte, stdinChunkSize)
		n, err := readStdin(fd, wait, buf)
		if errors.Is(err, errStdinCancelled) {
			r.cancelled = true
			close(r.done)
			return
		}
		data := append([]byte(nil), buf[:n]...)
		close(r.done)
		rt.ScheduleMacrotask(func() { s.deliver(r, data, err) })
	}()
}

// deliver hands the result of r to the stream.
func (s *stdinSource) deliver(r *stdinReader, data []byte, err error) {
	if s.reader != r {
		return
	}
	callback := s.callback
	s.reader = nil
	s.callback = vm.Undefined
	// A pause that arrived too late to cancel the read does not lose it:
	// the stream buffers what it did not ask to see yet.
	defer s.hold()
	if callback.IsUndefined() {
		return
	}
	call := func(args ...vm.Value) {
		if _, err := s.vmInst.Call(callback, vm.Undefined, args); err != nil {
			reportUncaughtCallbackException(s.vmInst, err)
		}
	}
	if len(data) > 0 {
		call(newBufferWithProto(data, s.bufferProto))
		return
	}
	s.eof = true
	// A terminal that goes away reports EIO; that is the end of input too.
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, syscall.EIO) {
		code, message := "UNKNOWN", err.Error()
		var errno syscall.Errno
		if errors.As(err, &errno) && errnoNames[errno] != "" {
			code = errnoNames[errno]
		}
		call(vm.Undefined, vm.NewString(code), vm.NewString(message))
		return
	}
	call(vm.Null)
}

// stop gives up waiting: a paused stream takes no more input, so that a
// child process sharing the terminal, or whoever reads the pipe next, gets
// it instead.
func (s *stdinSource) stop() {
	s.stopped = true
	if r := s.reader; r != nil && r.cancel != nil {
		r.cancel()
		<-r.done
		if r.cancelled {
			s.reader = nil
		}
	}
	s.hold()
}

func (s *stdinSource) binding() vm.Value {
	obj := vm.NewObject(s.vmInst.ObjectPrototype).AsPlainObject()
	method := func(name string, fn func(args []vm.Value)) {
		obj.SetOwn(name, vm.NewNativeFunction(1, false, name, func(args []vm.Value) (vm.Value, error) {
			fn(args)
			return vm.Undefined, nil
		}))
	}
	method("read", func(args []vm.Value) {
		s.callback = argAt(args, 0)
		if s.stopped {
			return
		}
		s.start()
	})
	method("start", func([]vm.Value) { s.start() })
	method("stop", func([]vm.Value) { s.stop() })
	method("close", func([]vm.Value) {
		s.callback = vm.Undefined
		s.stop()
		s.reader = nil
		s.hold()
	})
	method("ref", func([]vm.Value) { s.unrefed = false; s.hold() })
	method("unref", func([]vm.Value) { s.unrefed = true; s.hold() })

	var rawState *term.State
	obj.SetOwn("setRawMode", vm.NewNativeFunction(1, false, "setRawMode", func(args []vm.Value) (vm.Value, error) {
		// The real terminal mode: without it keystrokes arrive a line at a
		// time and are echoed by the terminal. Like Node, nothing restores
		// it if the process is killed.
		want := argAt(args, 0).IsTruthy()
		fd := int(os.Stdin.Fd())
		if want && rawState == nil {
			st, err := makeRaw(fd)
			if err != nil {
				return vm.NewString(err.Error()), nil
			}
			rawState = st
		} else if !want && rawState != nil {
			if err := term.Restore(fd, rawState); err != nil {
				return vm.NewString(err.Error()), nil
			}
			rawState = nil
		}
		return vm.Undefined, nil
	}))
	return vm.NewValueFromPlainObject(obj)
}

// stdinKind says what fd 0 is: "tty", "pipe" (a socket too) or "file" (a
// device too).
func stdinKind() string {
	if term.IsTerminal(int(os.Stdin.Fd())) {
		return "tty"
	}
	if fi, err := os.Stdin.Stat(); err == nil && fi.Mode()&(os.ModeNamedPipe|os.ModeSocket) != 0 {
		return "pipe"
	}
	return "file"
}

// stdinStreamMembers are what process.stdin has from node:stream.
var stdinStreamMembers = []string{
	"on", "once", "addListener", "prependListener", "prependOnceListener", "off", "removeListener",
	"removeAllListeners", "emit", "listeners", "rawListeners", "listenerCount", "eventNames",
	"setMaxListeners", "getMaxListeners", "_events", "_eventsCount", "_maxListeners",
	"read", "pipe", "unpipe", "pause", "resume", "isPaused", "setEncoding", "destroy", "push",
	"unshift", "wrap", "iterator", "map", "filter", "forEach", "toArray", "some", "find", "every",
	"flatMap", "drop", "take", "reduce", "compose",
	"readable", "readableFlowing", "readableLength", "readableEnded", "readableHighWaterMark",
	"readableEncoding", "readableObjectMode", "readableDidRead", "readableAborted", "readableBuffer",
	"destroyed", "closed", "errored", "_readableState", "_read",
	"isRaw", "setRawMode", "ref", "unref",
}

// installProcessStdin defines process.stdin. Loading node:stream costs more
// than the rest of a short script, and many programs only ask whether stdin
// is a terminal, so it starts as a plain object that becomes the stream the
// first time a member of the stream is used.
func installProcessStdin(p *driver.Paserati, proc *vm.PlainObject) {
	vmInst := p.GetVM()
	registerJSShim(stdinModule, stdinShim)
	lazy := &lazyJSModule{p: p, spec: stdinModule}
	source := &stdinSource{vmInst: vmInst, bufferProto: bufferPrototype(vmInst), callback: vm.Undefined}
	yes, no := true, false

	newStdin := func() vm.Value {
		kind := stdinKind()
		obj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
		self := vm.NewValueFromPlainObject(obj)
		obj.SetOwn("fd", vm.IntegerValue(0))
		if kind == "tty" {
			obj.SetOwn("isTTY", vm.True)
		}
		upgraded := false
		upgrade := func() error {
			if upgraded {
				return nil
			}
			fn, err := lazy.get("upgradeStdin")
			if err != nil {
				return err
			}
			upgraded = true
			_, err = vmInst.Call(fn, vm.Undefined, []vm.Value{self, source.binding(), vm.NewString(kind)})
			return err
		}
		member := func(key vm.PropertyKey, read func() (vm.Value, error), write func(vm.Value) error) {
			get := vm.NewNativeFunction(0, false, "get", func([]vm.Value) (vm.Value, error) {
				if err := upgrade(); err != nil {
					return vm.Undefined, err
				}
				return read()
			})
			set := vm.NewNativeFunction(1, false, "set", func(args []vm.Value) (vm.Value, error) {
				if err := upgrade(); err != nil {
					return vm.Undefined, err
				}
				return vm.Undefined, write(argAt(args, 0))
			})
			obj.DefineAccessorPropertyByKey(key, get, true, set, true, &no, &yes)
		}
		for _, name := range stdinStreamMembers {
			member(vm.NewStringKey(name),
				func() (vm.Value, error) { return vmInst.GetProperty(self, name) },
				func(v vm.Value) error { return vmInst.SetProperty(self, name, v) })
		}
		iterate := vm.NewSymbolKey(vmInst.SymbolAsyncIterator)
		member(iterate,
			func() (vm.Value, error) {
				v, _ := vmInst.GetSymbolProperty(self, vmInst.SymbolAsyncIterator)
				return v, nil
			},
			func(vm.Value) error { return nil })
		return self
	}

	stream := vm.Undefined
	get := vm.NewNativeFunction(0, false, "get stdin", func([]vm.Value) (vm.Value, error) {
		if stream.IsUndefined() {
			stream = newStdin()
		}
		return stream, nil
	})
	set := vm.NewNativeFunction(1, false, "set stdin", func(args []vm.Value) (vm.Value, error) {
		stream = argAt(args, 0)
		return vm.Undefined, nil
	})
	proc.DefineAccessorProperty("stdin", get, true, set, true, &yes, &yes)
}

var errStdinCancelled = errors.New("stdin read cancelled")

// EnsureStdio opens /dev/null on any of fds 0-2 that the process was
// started without, as Node does, so that a later open does not become a
// standard stream.
func EnsureStdio() {
	for {
		f, err := os.OpenFile(os.DevNull, os.O_RDWR, 0)
		if err != nil {
			return
		}
		if f.Fd() > 2 {
			_ = f.Close()
			return
		}
		// Kept open for the life of the process.
		stdioPlaceholders = append(stdioPlaceholders, f)
	}
}

var stdioPlaceholders []*os.File
