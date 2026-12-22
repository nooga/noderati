package host

import (
	"io"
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
	encoding string // "" for none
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

// openFor opens path with a Node flag string or number.
func openFor(path string, flag vm.Value, mode uint32) (*os.File, error) {
	flags, err := openFlagsArg(flag)
	if err != nil {
		return nil, err
	}
	return os.OpenFile(path, flags, posixToGoMode(mode))
}

// readWholeFile returns what is left to read in file, an fd or a path.
func readWholeFile(vmInst *vm.VM, file vm.Value, o fsFileOptions) (vm.Value, error) {
	var f *os.File
	path := ""
	if file.IsNumber() {
		var ok bool
		if f, ok = fsFile(int64(file.ToFloat())); !ok {
			return vm.Undefined, wrapFsErr(vmInst, "read", "", syscall.EBADF)
		}
	} else {
		var err error
		if path, err = pathArg(vmInst, file); err != nil {
			return vm.Undefined, err
		}
		fsTouch("read", path)
		if f, err = openFor(path, o.flag, 0o666); err != nil {
			return vm.Undefined, wrapFsErr(vmInst, "open", path, err)
		}
		defer f.Close()
	}
	if st, err := f.Stat(); err == nil && st.Mode().IsRegular() && st.Size() > fsIOMaxLength {
		return vm.Undefined, fileTooLarge(vmInst, st.Size())
	}
	b, err := io.ReadAll(f)
	if err != nil {
		return vm.Undefined, wrapFsErr(vmInst, "read", "", err)
	}
	// A Buffer unless an encoding was asked for.
	if o.encoding == "" || o.encoding == "buffer" {
		return wrapBuffer(vmInst, b), nil
	}
	return vm.NewString(encodeBufferBytes(b, o.encoding)), nil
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

// writeWholeFile writes data to file: a path, or an fd, which is written
// at its current position.
func writeWholeFile(vmInst *vm.VM, file, data vm.Value, o fsFileOptions) error {
	var f *os.File
	path := ""
	if file.IsNumber() {
		var ok bool
		if f, ok = fsFile(int64(file.ToFloat())); !ok {
			return wrapFsErr(vmInst, "write", "", syscall.EBADF)
		}
	} else {
		var err error
		if path, err = pathArg(vmInst, file); err != nil {
			return err
		}
		if f, err = openFor(path, o.flag, o.mode); err != nil {
			return wrapFsErr(vmInst, "open", path, err)
		}
		defer f.Close()
	}
	if _, err := f.Write(fsData(vmInst, data, o.encoding)); err != nil {
		return wrapFsErr(vmInst, "write", "", err)
	}
	if o.flush {
		if err := f.Sync(); err != nil {
			return wrapFsErr(vmInst, "fsync", "", err)
		}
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

	// The callback is the last argument, after optional options. The work is
	// done at once; an abort before the callback's turn still wins.
	later := func(o fsFileOptions, callback vm.Value, work func() (vm.Value, error)) {
		var results []vm.Value
		if _, aborted := o.aborted(vmInst); !aborted {
			result, err := work()
			if err != nil {
				results = []vm.Value{fsErrToVM(err)}
			} else if result.IsUndefined() {
				results = []vm.Value{vm.Null}
			} else {
				results = []vm.Value{vm.Null, result}
			}
		}
		vmInst.GetAsyncRuntime().ScheduleMacrotask(func() {
			if reason, aborted := o.aborted(vmInst); aborted {
				results = []vm.Value{reason}
			}
			if _, err := vmInst.Call(callback, vm.Undefined, results); err != nil {
				reportUncaughtCallbackException(vmInst, err)
			}
		})
	}
	options := func(args []vm.Value, at int, flag string) (fsFileOptions, vm.Value) {
		v := vm.Undefined
		if len(args) > at+1 {
			v = args[at]
		}
		return parseFileOptions(vmInst, v, flag), argAt(args, len(args)-1)
	}
	m.Function("readFile", func(args ...vm.Value) (vm.Value, error) {
		o, callback := options(args, 1, "r")
		later(o, callback, func() (vm.Value, error) { return readWholeFile(vmInst, argAt(args, 0), o) })
		return vm.Undefined, nil
	})
	write := func(name, flag string) {
		m.Function(name, func(args ...vm.Value) (vm.Value, error) {
			o, callback := options(args, 2, flag)
			later(o, callback, func() (vm.Value, error) {
				return vm.Undefined, writeWholeFile(vmInst, argAt(args, 0), argAt(args, 1), o)
			})
			return vm.Undefined, nil
		})
	}
	write("writeFile", "w")
	write("appendFile", "a")
}
