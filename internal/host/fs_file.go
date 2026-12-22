package host

import (
	"bytes"
	"os"
	"syscall"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// fs_file.go is readFile and writeFile in their three styles. Each takes a
// path or an open fd, and the same options.

// fsIOMaxLength is the largest file Node reads in one piece.
const fsIOMaxLength = 1<<31 - 1

type fsFileOptions struct {
	encoding string   // "" for none
	flag     vm.Value // a string like "w", or O_* bits
	mode     uint32
	flush    bool
	signal   vm.Value
}

func parseFileOptions(vmInst *vm.VM, v vm.Value, flag string) fsFileOptions {
	o := fsFileOptions{flag: vm.NewString(flag), mode: 0o666, signal: vm.Undefined}
	if v.IsString() {
		o.encoding = v.ToString()
		return o
	}
	if !v.IsObject() {
		return o
	}
	get := func(name string) vm.Value {
		p, err := vmInst.GetProperty(v, name)
		if err != nil {
			return vm.Undefined
		}
		return p
	}
	if e := get("encoding"); e.IsString() {
		o.encoding = e.ToString()
	}
	if f := get("flag"); f.IsString() || f.IsNumber() {
		o.flag = f
	}
	if m := get("mode"); !isNullish(m) {
		o.mode = modeArg(m, o.mode)
	}
	o.flush = get("flush").IsTruthy()
	o.signal = get("signal")
	return o
}

// aborted reports the AbortError of a signal that has fired.
func (o fsFileOptions) aborted(vmInst *vm.VM) (vm.Value, bool) {
	if !o.signal.IsObject() {
		return vm.Undefined, false
	}
	if a, err := vmInst.GetProperty(o.signal, "aborted"); err != nil || !a.IsTruthy() {
		return vm.Undefined, false
	}
	ctor, ok := vmInst.GetGlobal("Error")
	if !ok {
		return vm.Undefined, false
	}
	e, err := vmInst.Construct(ctor, []vm.Value{vm.NewString("The operation was aborted")})
	if err != nil {
		return vm.Undefined, false
	}
	_ = vmInst.SetProperty(e, "name", vm.NewString("AbortError"))
	_ = vmInst.SetProperty(e, "code", vm.NewString("ABORT_ERR"))
	if reason, err := vmInst.GetProperty(o.signal, "reason"); err == nil && !reason.IsUndefined() {
		_ = vmInst.SetProperty(e, "cause", reason)
	}
	return e, true
}

// fsTarget is the file of a readFile or writeFile: one that is open, or a
// path to open.
type fsTarget struct {
	file  *os.File
	path  string
	flags int
	mode  os.FileMode
}

// fileTarget reads the first argument of a readFile or writeFile. syscallName
// is the call that an unknown fd fails in.
func fileTarget(vmInst *vm.VM, file vm.Value, syscallName string, o fsFileOptions) (fsTarget, error) {
	if file.IsNumber() {
		f, ok := fsFile(int64(file.ToFloat()))
		if !ok {
			return fsTarget{}, wrapFsErr(vmInst, syscallName, "", syscall.EBADF)
		}
		return fsTarget{file: f}, nil
	}
	path, err := pathArg(vmInst, file)
	if err != nil {
		return fsTarget{}, err
	}
	flags, err := openFlagsArg(o.flag)
	if err != nil {
		return fsTarget{}, wrapFsErr(vmInst, "open", path, err)
	}
	return fsTarget{path: path, flags: flags, mode: posixToGoMode(o.mode)}, nil
}

// order is the target's key in fsQueue, nil if it needs no turn.
func (t fsTarget) order(writes bool) any {
	switch {
	case t.file != nil && writes:
		return fsWritesTo{t.file}
	case t.file != nil:
		return fsReadsFrom{t.file}
	case writes:
		return t.path
	}
	return nil
}

func (t fsTarget) open() (f *os.File, done func(), failure *fsFailure) {
	if t.file != nil {
		return t.file, func() {}, nil
	}
	f, err := os.OpenFile(t.path, t.flags, t.mode)
	if err != nil {
		return nil, nil, &fsFailure{syscall: "open", path: t.path, err: err}
	}
	return f, func() { _ = f.Close() }, nil
}

// read returns what is left to read. It does not touch the VM.
func (t fsTarget) read() ([]byte, *fsFailure) {
	f, done, failure := t.open()
	if failure != nil {
		return nil, failure
	}
	defer done()
	var b bytes.Buffer
	if st, err := f.Stat(); err == nil && st.Mode().IsRegular() {
		if st.Size() > fsIOMaxLength {
			return nil, &fsFailure{tooLarge: st.Size()}
		}
		// Room for all of it, and for the read that finds the end.
		b.Grow(int(st.Size()) + bytes.MinRead)
	}
	if _, err := b.ReadFrom(f); err != nil {
		return nil, &fsFailure{syscall: "read", err: err}
	}
	return b.Bytes(), nil
}

// write writes data to a path, or to an fd at its current position. It does
// not touch the VM.
func (t fsTarget) write(data []byte, flush bool) *fsFailure {
	f, done, failure := t.open()
	if failure != nil {
		return failure
	}
	defer done()
	if _, err := f.Write(data); err != nil {
		return &fsFailure{syscall: "write", err: err}
	}
	if flush {
		if err := f.Sync(); err != nil {
			return &fsFailure{syscall: "fsync", err: err}
		}
	}
	return nil
}

// contents is what readFile gives for b: a Buffer unless an encoding was
// asked for.
func (o fsFileOptions) contents(vmInst *vm.VM, b []byte) vm.Value {
	if o.encoding == "" || o.encoding == "buffer" {
		return wrapBuffer(vmInst, b)
	}
	return vm.NewString(encodeBufferBytes(b, o.encoding))
}

// fsFileSettle receives the outcome of an asynchronous readFile or writeFile.
type fsFileSettle func(result vm.Value, err error)

// readFileAsync reads file off the JS thread and settles on it.
func readFileAsync(vmInst *vm.VM, file vm.Value, o fsFileOptions, settle fsFileSettle) {
	var b []byte
	fileTask(vmInst, file, "read", o, false, settle, func(t fsTarget) (failure *fsFailure) {
		if t.file == nil {
			fsTouch("read", t.path)
		}
		b, failure = t.read()
		return failure
	}, func() vm.Value { return o.contents(vmInst, b) })
}

// writeFileAsync writes data to file off the JS thread. Like Node it does not
// copy a buffer first: the program must leave it alone until this settles.
func writeFileAsync(vmInst *vm.VM, file, data vm.Value, o fsFileOptions, settle fsFileSettle) {
	b := fsData(vmInst, data, o.encoding)
	fileTask(vmInst, file, "write", o, true, settle, func(t fsTarget) *fsFailure {
		return t.write(b, o.flush)
	}, func() vm.Value { return vm.Undefined })
}

func fileTask(vmInst *vm.VM, file vm.Value, syscallName string, o fsFileOptions, writes bool,
	settle fsFileSettle, work func(fsTarget) *fsFailure, result func() vm.Value) {
	if reason, aborted := o.aborted(vmInst); aborted {
		startFSTask(vmInst, nil, nil, func() { settle(vm.Undefined, &fsSystemError{exception: reason}) })
		return
	}
	target, err := fileTarget(vmInst, file, syscallName, o)
	if err != nil {
		startFSTask(vmInst, nil, nil, func() { settle(vm.Undefined, err) })
		return
	}
	var failure *fsFailure
	startFSTask(vmInst, target.order(writes), func() { failure = work(target) }, func() {
		// An abort before the callback's turn still wins.
		if reason, aborted := o.aborted(vmInst); aborted {
			settle(vm.Undefined, &fsSystemError{exception: reason})
		} else if failure != nil {
			settle(vm.Undefined, failure.toJS(vmInst))
		} else {
			settle(result(), nil)
		}
	})
}

// fsFilePromise is a promise for what start settles.
func fsFilePromise(vmInst *vm.VM, start func(fsFileSettle)) vm.Value {
	promise := vmInst.NewPendingPromise()
	start(func(result vm.Value, err error) {
		if err != nil {
			vmInst.RejectPromise(promise.AsPromise(), vmInst.ExceptionValueFromError(err))
		} else {
			vmInst.ResolvePromise(promise.AsPromise(), result)
		}
	})
	return promise
}

func readWholeFile(vmInst *vm.VM, file vm.Value, o fsFileOptions) (vm.Value, error) {
	target, err := fileTarget(vmInst, file, "read", o)
	if err != nil {
		return vm.Undefined, err
	}
	if target.file == nil {
		fsTouch("read", target.path)
	}
	b, failure := target.read()
	if failure != nil {
		return vm.Undefined, failure.toJS(vmInst)
	}
	return o.contents(vmInst, b), nil
}

func fileTooLarge(vmInst *vm.VM, size int64) error {
	exception := vm.Undefined
	message := "File size (" + vm.NumberValue(float64(size)).ToString() + ") is greater than 2 GiB"
	if ctor, ok := vmInst.GetGlobal("RangeError"); ok {
		if v, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(message)}); err == nil {
			exception = v
		}
	}
	if obj := exception.AsPlainObject(); obj != nil {
		obj.SetOwn("code", vm.NewString("ERR_FS_FILE_TOO_LARGE"))
	}
	return &fsSystemError{exception: exception, message: message}
}

// fsData is what writeFile writes: the bytes of a view, or a string in the
// given encoding.
func fsData(vmInst *vm.VM, data vm.Value, encoding string) []byte {
	if b, ok := viewBytes(data); ok {
		return b
	}
	return valueToBytesWithEncoding(vmInst, data, encoding)
}

func writeWholeFile(vmInst *vm.VM, file, data vm.Value, o fsFileOptions) error {
	target, err := fileTarget(vmInst, file, "write", o)
	if err != nil {
		return err
	}
	if failure := target.write(fsData(vmInst, data, o.encoding), o.flush); failure != nil {
		return failure.toJS(vmInst)
	}
	return nil
}

// declareFSFile declares the sync and callback forms in the fs module.
func declareFSFile(m *driver.ModuleBuilder, vmInst *vm.VM) {
	m.Function("readFileSync", func(args ...vm.Value) (vm.Value, error) {
		return readWholeFile(vmInst, argAt(args, 0), parseFileOptions(vmInst, argAt(args, 1), "r"))
	})
	m.Function("writeFileSync", func(args ...vm.Value) (vm.Value, error) {
		return vm.Undefined, writeWholeFile(vmInst, argAt(args, 0), argAt(args, 1), parseFileOptions(vmInst, argAt(args, 2), "w"))
	})
	m.Function("appendFileSync", func(args ...vm.Value) (vm.Value, error) {
		return vm.Undefined, writeWholeFile(vmInst, argAt(args, 0), argAt(args, 1), parseFileOptions(vmInst, argAt(args, 2), "a"))
	})

	settle := func(callback vm.Value) fsFileSettle {
		return func(result vm.Value, err error) {
			switch {
			case err != nil:
				callFSCallback(vmInst, callback, fsErrToVM(err))
			case result.IsUndefined():
				callFSCallback(vmInst, callback, vm.Null)
			default:
				callFSCallback(vmInst, callback, vm.Null, result)
			}
		}
	}
	// The callback is the last argument, after optional options.
	options := func(args []vm.Value, at int, flag string) (fsFileOptions, vm.Value) {
		v := vm.Undefined
		if len(args) > at+1 {
			v = args[at]
		}
		return parseFileOptions(vmInst, v, flag), argAt(args, len(args)-1)
	}
	m.Function("readFile", func(args ...vm.Value) (vm.Value, error) {
		o, callback := options(args, 1, "r")
		readFileAsync(vmInst, argAt(args, 0), o, settle(callback))
		return vm.Undefined, nil
	})
	write := func(name, flag string) {
		m.Function(name, func(args ...vm.Value) (vm.Value, error) {
			o, callback := options(args, 2, flag)
			writeFileAsync(vmInst, argAt(args, 0), argAt(args, 1), o, settle(callback))
			return vm.Undefined, nil
		})
	}
	write("writeFile", "w")
	write("appendFile", "a")
}
