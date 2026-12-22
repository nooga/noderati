package host

import (
	"math"
	"unicode/utf8"

	"github.com/nooga/paserati/pkg/vm"
)

// buffer_args.go: how Buffer.from, toString, write and byteLength read
// their arguments - what each accepts, coerces and throws in Node.

const maxSafeInteger = 1<<53 - 1

const bufferFirstArgument = "The first argument must be of type string or an instance of Buffer, ArrayBuffer, or Array or an Array-like Object."

func errBufferFirstArgument(vmInst *vm.VM, v vm.Value) error {
	return nodeCodedError(vmInst, "TypeError", "ERR_INVALID_ARG_TYPE", bufferFirstArgument+receivedSuffix(vmInst, v))
}

func errUnknownEncoding(vmInst *vm.VM, enc string) error {
	return nodeCodedError(vmInst, "TypeError", "ERR_UNKNOWN_ENCODING", "Unknown encoding: "+enc)
}

// bufferStringEncoding is the encoding argument of from(string, encoding):
// anything that is not a non-empty string means utf8.
func bufferStringEncoding(vmInst *vm.VM, v vm.Value) (string, error) {
	if !v.IsString() || v.ToString() == "" {
		return "utf8", nil
	}
	if !isBufferEncoding(v.ToString()) {
		return "", errUnknownEncoding(vmInst, v.ToString())
	}
	return v.ToString(), nil
}

// arrayBufferRange resolves from(arrayBuffer, byteOffset, length) against
// a buffer of total bytes.
func arrayBufferRange(vmInst *vm.VM, total int, offArg, lenArg vm.Value) (int, int, error) {
	number := func(v vm.Value) float64 {
		f := vmInst.ToNumber(v)
		if math.IsNaN(f) {
			return 0
		}
		return math.Trunc(f)
	}
	outside := func(name string) error {
		return nodeCodedError(vmInst, "RangeError", "ERR_BUFFER_OUT_OF_BOUNDS", `"`+name+`" is outside of buffer bounds`)
	}
	off := 0.0
	if !offArg.IsUndefined() {
		off = number(offArg)
	}
	if off < 0 || off > float64(total) {
		return 0, 0, outside("offset")
	}
	length := float64(total) - off
	if !lenArg.IsUndefined() {
		length = number(lenArg)
		if length > float64(total)-off {
			return 0, 0, outside("length")
		}
		length = math.Max(length, 0)
	}
	return int(off), int(length), nil
}

// bufferToStringRange reads toString's (encoding, start, end) against a
// Buffer of n bytes. An empty range comes back as start == end.
func bufferToStringRange(vmInst *vm.VM, n int, args []vm.Value) (enc string, start, end int, err error) {
	enc, end = "utf8", n
	if v := argAt(args, 0); !v.IsUndefined() {
		enc = v.ToString()
		if v.IsObject() {
			// An object names the encoding its toString() returns.
			if method, e := vmInst.GetProperty(v, "toString"); e == nil && method.IsCallable() {
				s, e := vmInst.Call(method, v, nil)
				if e != nil {
					return enc, 0, 0, e
				}
				enc = s.ToString()
			}
		}
		if !isBufferEncoding(enc) {
			return enc, 0, 0, errUnknownEncoding(vmInst, enc)
		}
	}
	if v := argAt(args, 1); !v.IsUndefined() {
		if f := vmInst.ToNumber(v); f > 0 {
			start = int(math.Min(f, float64(n)))
		}
	}
	if v := argAt(args, 2); !v.IsUndefined() {
		f := vmInst.ToNumber(v)
		switch {
		case math.IsNaN(f) || f <= 0:
			end = 0
		case f < float64(n):
			end = int(f)
		}
	}
	return enc, start, max(start, end), nil
}

// bufferWriteRange reads write(string, offset?, length?, encoding?) against
// a Buffer of n bytes.
func bufferWriteRange(vmInst *vm.VM, n int, args []vm.Value) (enc string, off, length int, err error) {
	offArg, lenArg, encArg := argAt(args, 1), argAt(args, 2), argAt(args, 3)
	switch {
	case offArg.IsUndefined():
		offArg, lenArg, encArg = vm.Undefined, vm.Undefined, vm.Undefined
	case offArg.IsString() && lenArg.IsUndefined():
		offArg, encArg = vm.Undefined, offArg
	case lenArg.IsString():
		lenArg, encArg = vm.Undefined, lenArg
	}
	bounded := func(name string, v vm.Value) (int, error) {
		if !v.IsNumber() {
			return 0, errInvalidArgType(vmInst, name, "of type number", v)
		}
		f := v.ToFloat()
		if f != math.Trunc(f) {
			return 0, errOutOfRange(vmInst, name, "an integer", v)
		}
		if f < 0 || f > float64(n) {
			return 0, errOutOfRange(vmInst, name, ">= 0 && <= "+itoa(n), v)
		}
		return int(f), nil
	}
	if !offArg.IsUndefined() {
		if off, err = bounded("offset", offArg); err != nil {
			return
		}
	}
	length = n - off
	if !lenArg.IsUndefined() {
		var l int
		if l, err = bounded("length", lenArg); err != nil {
			return
		}
		length = min(l, length)
	}
	enc = "utf8"
	if !encArg.IsUndefined() && !(encArg.IsString() && encArg.ToString() == "") {
		enc = encArg.ToString()
		if !isBufferEncoding(enc) {
			err = errUnknownEncoding(vmInst, enc)
		}
	}
	return
}

// wholeCharacters is how many of data's first n bytes a write may take: a
// utf8 or utf16le write never leaves part of a character behind.
func wholeCharacters(data []byte, n int, encoding string) int {
	if n >= len(data) {
		return len(data)
	}
	switch normalizeBufferEncoding(encoding) {
	case "utf8":
		for n > 0 && !utf8.RuneStart(data[n]) {
			n--
		}
	case "utf16le":
		n &^= 1
		// Do not split a surrogate pair.
		if n >= 2 && data[n-1]&0xfc == 0xd8 {
			n -= 2
		}
	}
	return n
}

// bufferStringByteLength is Buffer.byteLength for a string: what the
// encoding's length formula says, without decoding.
func bufferStringByteLength(s, encoding string) int {
	utf16Length := func() int {
		n := 0
		for _, r := range s {
			n++
			if r > 0xffff {
				n++
			}
		}
		return n
	}
	switch normalizeBufferEncoding(encoding) {
	case "utf16le":
		return 2 * utf16Length()
	case "latin1", "binary", "ascii":
		return utf16Length()
	case "hex":
		return utf16Length() >> 1
	case "base64", "base64url":
		n := utf16Length()
		if n > 0 && s[len(s)-1] == '=' {
			n--
		}
		if n > 1 && len(s) > 1 && s[len(s)-2] == '=' {
			n--
		}
		return n * 3 >> 2
	}
	return len(s)
}
