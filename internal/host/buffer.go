package host

import (
	"encoding/base64"
	"encoding/hex"
	"os"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// buffer.go implements Node's `Buffer` as a real subclass of paserati's
// own real `Uint8Array` - real Node's Buffer literally is a Uint8Array
// subclass, and paserati already has a real, spec-correct
// ArrayBuffer/Uint8Array implementation (including ES2024
// toBase64/fromBase64/toHex/fromHex on the shared TypedArray machinery)
// to build on, via `pkg/vm`'s exported ArrayBufferObject/TypedArrayObject
// API.
//
// Previously (through round 75) this was a complete fake: a PlainObject
// carrying its bytes hidden inside a Go string closure, with no indexed
// access, no ArrayBuffer backing, and no interop with real
// ArrayBuffer/TypedArray values at all - `AsTypedArray()`/
// `AsArrayBuffer()` both failed on it. That was silently fine as long as
// nothing needed real bytes, but it's a hard blocker for
// paserati#375/WebAssembly: real undici's `lazyllhttp()` does `new
// WebAssembly.Module(require('../llhttp/llhttp-wasm.js'))`, and that
// `require()` returns a real Node Buffer built via
// `Buffer.from('<base64>', 'base64')` - a `WebAssembly.Module` bridge
// that only accepts real ArrayBuffer/TypedArray input (the only sane
// design - see webassembly_global.go) could not read the fake Buffer's
// bytes at all. Same root problem existed silently for any UTF-8-hostile
// binary data ever routed through the old wrapBuffer(vmInst, string) -
// Go strings round-tripped through paserati's own JS string
// representation aren't a safe carrier for arbitrary bytes.
//
// Built as a real Go-side prototype-chain subclass (same reparenting
// trick file_global.go uses to build File on top of the real Blob):
// `Buffer.prototype`'s own [[Prototype]] is `Uint8Array.prototype`, so
// indexed access, `.length`, `.slice()`/`.subarray()`,
// `.toBase64()`/`.fromBase64()`, iteration, and everything else
// %TypedArray%.prototype already provides come for free, for real, no
// shimming needed. Only the genuinely Buffer-specific surface
// (`toString(encoding)`, `write()`, the `from`/`alloc`/`concat`
// statics) is added here.
func declareBuffer(p *driver.Paserati) {
	p.DeclareModule("buffer", func(m *driver.ModuleBuilder) {
		m.Default(nil)
	})
	_ = p.DeclareModuleAlias("node:buffer", "buffer")
}

func installBufferGlobal(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	ctor := buildBufferConstructor(vmInst)
	if ctor.IsUndefined() {
		return // no real Uint8Array to build a real Buffer on top of
	}

	rec, err := p.LoadModule("buffer", ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	exports["Buffer"] = ctor

	// Blob was missing entirely from node:buffer's own exports - found
	// the hard way while probing real undici's fetch() end to end
	// (round 84, docs/real-node-plan.md): real undici's own
	// core/util.js does `const { Blob } = require('node:buffer')`, then
	// `object instanceof Blob` inside isBlobLike() - a real,
	// unavoidable call on every request/response body-length check
	// (bodyLength()), reachable the moment a real POST body is sent.
	// With Blob undefined here, `x instanceof undefined` throws
	// "Right-hand side of 'instanceof' is not an object" regardless of
	// what x is - not something isBlobLike's own null/typeof guards
	// could ever catch, since the broken reference is the right-hand
	// side, not the value being tested. Blob itself is a real paserati
	// core builtin (unlike Buffer, which this file builds), already a
	// global by the time any host.go install* function runs, so this
	// is just wiring the same real global into this module's own
	// exports - matching real Node's own node:buffer, which re-exports
	// Blob (and File - see file_global.go's own addition to this same
	// exports map) alongside Buffer.
	if blobVal, ok := vmInst.GetGlobal("Blob"); ok {
		exports["Blob"] = blobVal
	}

	proto := vm.Undefined
	if vmInst != nil {
		proto = vmInst.ObjectPrototype
	}
	ns := vm.NewObject(proto).AsPlainObject()
	for name, val := range exports {
		if name == "default" {
			continue
		}
		ns.SetOwn(name, val)
	}
	exports["default"] = vm.NewValueFromPlainObject(ns)

	if gt, ok := vmInst.GetGlobal("globalThis"); ok {
		if obj := gt.AsPlainObject(); obj != nil {
			obj.SetOwn("Buffer", ctor)
		}
	}
}

// typedArrayBytes returns a fresh copy of a TypedArray's own byte range
// (respecting byteOffset/byteLength, not the whole possibly-larger
// backing ArrayBuffer). A copy, not a view, so callers are safe to keep
// the result past any later detach/resize of the source.
func typedArrayBytes(ta *vm.TypedArrayObject) []byte {
	if ta == nil {
		return nil
	}
	buf := ta.GetBuffer()
	if buf == nil || buf.IsDetached() {
		return nil
	}
	data := buf.GetData()
	off, ln := ta.GetByteOffset(), ta.GetByteLength()
	if off < 0 || ln < 0 || off+ln > len(data) {
		return nil
	}
	out := make([]byte, ln)
	copy(out, data[off:off+ln])
	return out
}

// typedArrayLiveBytes is typedArrayBytes without the copy: the returned
// slice aliases the view's backing ArrayBuffer, for callers that must
// write into the JS-visible memory (fs.read into a caller's Buffer).
func typedArrayLiveBytes(ta *vm.TypedArrayObject) []byte {
	if ta == nil {
		return nil
	}
	buf := ta.GetBuffer()
	if buf == nil || buf.IsDetached() {
		return nil
	}
	data := buf.GetData()
	off, ln := ta.GetByteOffset(), ta.GetByteLength()
	if off < 0 || ln < 0 || off+ln > len(data) {
		return nil
	}
	return data[off : off+ln]
}

func normalizeBufferEncoding(e string) string {
	switch strings.ToLower(strings.TrimSpace(e)) {
	case "utf-8":
		return "utf8"
	case "ucs2", "ucs-2", "utf16le", "utf-16le":
		return "utf16le"
	default:
		return strings.ToLower(strings.TrimSpace(e))
	}
}

func decodeBufferString(s, encoding string) ([]byte, error) {
	switch normalizeBufferEncoding(encoding) {
	case "", "utf8":
		return []byte(s), nil
	case "base64", "base64url":
		return lenientBase64(s), nil
	case "hex":
		// Node decodes pairs of hex digits and stops at the first
		// invalid pair (an odd trailing digit is dropped).
		n := len(s) / 2
		b := make([]byte, 0, n)
		for i := 0; i < n; i++ {
			hi, lo := hexNibble(s[2*i]), hexNibble(s[2*i+1])
			if hi < 0 || lo < 0 {
				break
			}
			b = append(b, byte(hi<<4|lo))
		}
		return b, nil
	case "utf16le":
		u := utf16.Encode([]rune(s))
		b := make([]byte, 2*len(u))
		for i, c := range u {
			b[2*i], b[2*i+1] = byte(c), byte(c>>8)
		}
		return b, nil
	case "latin1", "binary":
		b := make([]byte, 0, len(s))
		for _, r := range s {
			b = append(b, byte(r))
		}
		return b, nil
	case "ascii":
		// Writing a string as "ascii" is latin1 in Node; only reading
		// masks the high bit.
		b := make([]byte, 0, len(s))
		for _, r := range s {
			b = append(b, byte(r))
		}
		return b, nil
	default:
		return []byte(s), nil
	}
}

func hexNibble(c byte) int {
	switch {
	case c >= '0' && c <= '9':
		return int(c - '0')
	case c >= 'a' && c <= 'f':
		return int(c-'a') + 10
	case c >= 'A' && c <= 'F':
		return int(c-'A') + 10
	}
	return -1
}

// lenientBase64 decodes as Node does: both the standard and the URL-safe
// alphabets are accepted, characters outside them are skipped, padding is
// optional and the first "=" ends the data.
func lenientBase64(s string) []byte {
	out := make([]byte, 0, len(s)*3/4)
	var acc uint32
	bits := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		var v int
		switch {
		case c >= 'A' && c <= 'Z':
			v = int(c - 'A')
		case c >= 'a' && c <= 'z':
			v = int(c-'a') + 26
		case c >= '0' && c <= '9':
			v = int(c-'0') + 52
		case c == '+' || c == '-':
			v = 62
		case c == '/' || c == '_':
			v = 63
		case c == '=':
			return out
		default:
			continue
		}
		acc = acc<<6 | uint32(v)
		bits += 6
		if bits >= 8 {
			bits -= 8
			out = append(out, byte(acc>>uint(bits)))
			acc &= 1<<uint(bits) - 1
		}
	}
	return out
}

func encodeBufferBytes(data []byte, encoding string) string {
	switch normalizeBufferEncoding(encoding) {
	case "base64":
		return base64.StdEncoding.EncodeToString(data)
	case "base64url":
		return base64.RawURLEncoding.EncodeToString(data)
	case "hex":
		return hex.EncodeToString(data)
	case "utf16le":
		u := make([]uint16, len(data)/2)
		for i := range u {
			u[i] = uint16(data[2*i]) | uint16(data[2*i+1])<<8
		}
		return string(utf16.Decode(u))
	case "latin1", "binary":
		var sb strings.Builder
		for _, b := range data {
			sb.WriteRune(rune(b))
		}
		return sb.String()
	case "ascii":
		var sb strings.Builder
		for _, b := range data {
			sb.WriteRune(rune(b & 0x7f))
		}
		return sb.String()
	default: // utf8
		return string(data)
	}
}

// bytesFromArrayLike reads a JS array-like's own bytes via its `length`
// property and indexed access (covers `Buffer.from([1,2,3])` and
// similar array-of-octets input).
func bytesFromArrayLike(vmInst *vm.VM, v vm.Value) ([]byte, bool) {
	if !v.IsObject() {
		return nil, false
	}
	lengthVal, err := vmInst.GetProperty(v, "length")
	if err != nil || !lengthVal.IsNumber() {
		return nil, false
	}
	n := int(lengthVal.ToFloat())
	if n < 0 {
		return nil, false
	}
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		elVal, err := vmInst.GetProperty(v, strconv.Itoa(i))
		if err != nil {
			return nil, false
		}
		out[i] = byte(int64(elVal.ToFloat()) & 0xff)
	}
	return out, true
}

func clampInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func buildBufferConstructor(vmInst *vm.VM) vm.Value {
	uint8ArrayCtorVal, ok := vmInst.GetGlobal("Uint8Array")
	if !ok || !uint8ArrayCtorVal.IsCallable() {
		return vm.Undefined
	}
	u8Props := uint8ArrayCtorVal.AsNativeFunctionWithProps()
	if u8Props == nil || u8Props.Properties == nil {
		return vm.Undefined
	}
	u8ProtoVal, ok := u8Props.Properties.GetOwn("prototype")
	if !ok {
		return vm.Undefined
	}

	bufferProto := vm.NewObject(u8ProtoVal).AsPlainObject()
	bufferProtoVal := vm.NewValueFromPlainObject(bufferProto)

	wrapBytes := func(data []byte) vm.Value {
		ab := vm.NewArrayBuffer(len(data))
		abo := ab.AsArrayBuffer()
		copy(abo.GetData(), data)
		v := vm.NewTypedArray(vm.TypedArrayUint8, abo, 0, -1)
		if ta := v.AsTypedArray(); ta != nil {
			ta.SetPrototype(bufferProtoVal)
		}
		return v
	}

	// allocBytes makes a zeroed Buffer of n bytes and returns the backing
	// bytes so the caller can fill them in place. wrapBytes(make(n)) would
	// hold two n-byte slices at once (and touch every page of both when it
	// copies), so Buffer.alloc(2**31) cost 4GB+ of resident memory.
	allocBytes := func(n int) (vm.Value, []byte) {
		ab := vm.NewArrayBuffer(n)
		abo := ab.AsArrayBuffer()
		v := vm.NewTypedArray(vm.TypedArrayUint8, abo, 0, -1)
		if ta := v.AsTypedArray(); ta != nil {
			ta.SetPrototype(bufferProtoVal)
		}
		return v, abo.GetData()
	}

	wrapView := func(ab *vm.ArrayBufferObject, byteOffset, length int) vm.Value {
		v := vm.NewTypedArray(vm.TypedArrayUint8, ab, byteOffset, length)
		if ta := v.AsTypedArray(); ta != nil {
			ta.SetPrototype(bufferProtoVal)
		}
		return v
	}

	isOurBuffer := func(v vm.Value) bool {
		ta := v.AsTypedArray()
		if ta == nil {
			return false
		}
		return ta.GetPrototype() == bufferProtoVal
	}

	// fromInput implements the shared decode logic behind both `new
	// Buffer(...)` (legacy, still real code's own call shape in places)
	// and `Buffer.from(...)`.
	var fromInput func(args []vm.Value) (vm.Value, error)
	fromInput = func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return wrapBytes(nil), nil
		}
		arg := args[0]
		ta := arg.AsTypedArray()
		switch {
		case arg.IsNumber(): // only FastBuffer (species) gets here
			v, _ := allocBytes(max(int(arg.ToFloat()), 0))
			return v, nil
		case ta != nil && ta.GetElementType() == vm.TypedArrayUint8:
			return wrapBytes(typedArrayBytes(ta)), nil
		case arg.AsArrayBuffer() != nil:
			ab := arg.AsArrayBuffer()
			off, ln, err := arrayBufferRange(vmInst, len(ab.GetData()), argAt(args, 1), argAt(args, 2))
			if err != nil {
				return vm.Undefined, err
			}
			return wrapView(ab, off, ln), nil
		case arg.AsSharedArrayBuffer() != nil:
			sab := arg.AsSharedArrayBuffer()
			off, ln, err := arrayBufferRange(vmInst, len(sab.GetData()), argAt(args, 1), argAt(args, 2))
			if err != nil {
				return vm.Undefined, err
			}
			v := vm.NewTypedArray(vm.TypedArrayUint8, sab, off, ln)
			if view := v.AsTypedArray(); view != nil {
				view.SetPrototype(bufferProtoVal)
			}
			return v, nil
		case arg.Type() == vm.TypeString:
			enc, err := bufferStringEncoding(vmInst, argAt(args, 1))
			if err != nil {
				return vm.Undefined, err
			}
			data, derr := decodeBufferString(arg.ToString(), enc)
			if derr != nil {
				return vm.Undefined, vmInst.NewTypeError("Buffer: " + derr.Error())
			}
			return wrapBytes(data), nil
		default:
			if !arg.IsObject() || arg.IsCallable() {
				return vm.Undefined, errBufferFirstArgument(vmInst, arg)
			}
			// A valueOf() that yields a different string or object is
			// converted instead.
			if valueOf, err := vmInst.GetProperty(arg, "valueOf"); err == nil && valueOf.IsCallable() {
				if prim, err := vmInst.Call(valueOf, arg, nil); err == nil && prim != arg &&
					(prim.Type() == vm.TypeString || (prim.IsObject() && !prim.IsCallable())) {
					return fromInput(append([]vm.Value{prim}, args[1:]...))
				}
			}
			if lengthVal, err := vmInst.GetProperty(arg, "length"); err == nil && !lengthVal.IsUndefined() {
				if !lengthVal.IsNumber() {
					return wrapBytes(nil), nil
				}
				if data, ok := bytesFromArrayLike(vmInst, arg); ok {
					return wrapBytes(data), nil
				}
			}
			// An object around a buffer but with no length is empty.
			if inner, err := vmInst.GetProperty(arg, "buffer"); err == nil && (inner.AsArrayBuffer() != nil || inner.AsSharedArrayBuffer() != nil) {
				return wrapBytes(nil), nil
			}
			// Buffer.prototype.toJSON's {type: 'Buffer', data: [...]}.
			if typ, err := vmInst.GetProperty(arg, "type"); err == nil && typ.Type() == vm.TypeString && typ.ToString() == "Buffer" {
				if data, err := vmInst.GetProperty(arg, "data"); err == nil && data.Type() == vm.TypeArray {
					if b, ok := bytesFromArrayLike(vmInst, data); ok {
						return wrapBytes(b), nil
					}
				}
			}
			if convert, ok, err := vmInst.GetSymbolPropertyWithGetter(arg, vmInst.SymbolToPrimitive); err == nil && ok && convert.IsCallable() {
				prim, err := vmInst.Call(convert, arg, []vm.Value{vm.NewString("string")})
				if err != nil {
					return vm.Undefined, err
				}
				if prim.Type() == vm.TypeString {
					return fromInput(append([]vm.Value{prim}, args[1:]...))
				}
			}
			return vm.Undefined, errBufferFirstArgument(vmInst, arg)
		}
	}

	// Buffer() itself (not Buffer.from) warns DEP0005 once, unless the
	// call comes from inside node_modules without --pending-deprecation
	// (lib/buffer.js showFlaggedDeprecation).
	warned, checks := false, 0
	ctor := vm.NewConstructorWithProps(1, true, "Buffer", func(args []vm.Value) (vm.Value, error) {
		if !warned {
			checks++
			if checks <= 10000 && (pendingDeprecation() || !callerInNodeModules(vmInst, 3)) {
				warned = true
				emitProcessWarning(vmInst, "Buffer() is deprecated due to security and usability issues. "+
					"Please use the Buffer.alloc(), Buffer.allocUnsafe(), or Buffer.from() methods instead.",
					"DeprecationWarning", "DEP0005")
			}
		}
		// new Buffer(n) allocates; Buffer.from(n) is an error.
		if first := argAt(args, 0); first.IsNumber() {
			if argAt(args, 1).IsString() {
				return vm.Undefined, errInvalidArgType(vmInst, "string", "of type string", first)
			}
			f := first.ToFloat()
			if !(f >= 0 && f <= maxSafeInteger) {
				return vm.Undefined, errOutOfRange(vmInst, "size", ">= 0 && <= 9007199254740991", first)
			}
			v, _ := allocBytes(int(f))
			return v, nil
		}
		return fromInput(args)
	})

	fromFn := vm.NewNativeFunction(1, true, "from", func(args []vm.Value) (vm.Value, error) {
		if v := argAt(args, 0); v.IsNumber() || len(args) == 0 {
			return vm.Undefined, errBufferFirstArgument(vmInst, v)
		}
		return fromInput(args)
	})

	allocFn := vm.NewNativeFunction(1, true, "alloc", func(args []vm.Value) (vm.Value, error) {
		n := 0
		if len(args) > 0 && args[0].IsNumber() {
			n = int(args[0].ToFloat())
		}
		if n < 0 {
			n = 0
		}
		result, _ := allocBytes(n)
		fill := argAt(args, 1)
		// A zero fill is already there; writing it would touch every page.
		if fill.IsUndefined() || (fill.IsNumber() && fill.ToFloat() == 0) || n == 0 {
			return result, nil
		}
		encoding := argAt(args, 2)
		if fill.IsString() && !encoding.IsUndefined() && !encoding.IsString() {
			return vm.Undefined, errInvalidArgType(vmInst, "encoding", "of type string", encoding)
		}
		method, err := vmInst.GetProperty(bufferProtoVal, "fill")
		if err != nil {
			return vm.Undefined, err
		}
		fillArgs := []vm.Value{fill}
		if !encoding.IsUndefined() {
			fillArgs = []vm.Value{fill, vm.NumberValue(0), vm.NumberValue(float64(n)), encoding}
		}
		if _, err := vmInst.Call(method, result, fillArgs); err != nil {
			return vm.Undefined, err
		}
		return result, nil
	})

	// allocUnsafe(size): real Node's version skips zero-filling the
	// returned memory for speed, on the understanding that the caller
	// will overwrite every byte before reading any of it - the returned
	// bytes are explicitly *unspecified* old memory, not a promised
	// value. Aliasing it to the same zero-filled alloc() above is a
	// legitimate implementation of that contract (zero is one valid
	// choice among "unspecified"), not a shortcut around it - found
	// missing while probing real undici (round 74,
	// docs/real-node-plan.md): its own websocket/constants.js calls
	// `Buffer.allocUnsafe(0)` at module load time.
	allocUnsafeFn := vm.NewNativeFunction(1, false, "allocUnsafe", func(args []vm.Value) (vm.Value, error) {
		n := 0
		if len(args) > 0 && args[0].IsNumber() {
			n = int(args[0].ToFloat())
		}
		if n < 0 {
			n = 0
		}
		v, _ := allocBytes(n)
		return v, nil
	})

	isBufferFn := vm.NewNativeFunction(1, false, "isBuffer", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return vm.False, nil
		}
		return vm.BooleanValue(isOurBuffer(args[0])), nil
	})

	// Buffer.byteLength - see buffer_test.go/round-74 doc comment history
	// for why this matters (pi-coding-agent's truncateTail() calls it on
	// every real tool-call output line). A real Buffer/TypedArray
	// argument reports its own real byte length; a string argument is
	// measured *as encoded*, matching real Node (Buffer.byteLength(str,
	// 'base64') differs from Buffer.byteLength(str, 'utf8')).
	byteLengthFn := vm.NewNativeFunction(2, false, "byteLength", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return vm.NumberValue(0), nil
		}
		if ta := args[0].AsTypedArray(); ta != nil {
			return vm.NumberValue(float64(ta.GetByteLength())), nil
		}
		if ab := args[0].AsArrayBuffer(); ab != nil {
			return vm.NumberValue(float64(len(ab.GetData()))), nil
		}
		if sab := args[0].AsSharedArrayBuffer(); sab != nil {
			return vm.NumberValue(float64(len(sab.GetData()))), nil
		}
		if dv := args[0].AsDataView(); dv != nil {
			return vm.NumberValue(float64(dv.GetByteLength())), nil
		}
		enc := "utf8"
		if len(args) > 1 && args[1].IsString() {
			enc = args[1].ToString()
		}
		return vm.NumberValue(float64(bufferStringByteLength(args[0].ToString(), enc))), nil
	})

	concatFn := vm.NewNativeFunction(1, true, "concat", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return wrapBytes(nil), nil
		}
		list := args[0]
		lengthVal, err := vmInst.GetProperty(list, "length")
		n := 0
		if err == nil && lengthVal.IsNumber() {
			n = int(lengthVal.ToFloat())
		}
		var out []byte
		for i := 0; i < n; i++ {
			elVal, err := vmInst.GetProperty(list, strconv.Itoa(i))
			if err != nil {
				continue
			}
			ta := elVal.AsTypedArray()
			if ta == nil {
				return vm.Undefined, errInvalidArgType(vmInst, "list["+itoa(i)+"]", "an instance of Buffer or Uint8Array", elVal)
			}
			out = append(out, typedArrayBytes(ta)...)
		}
		if n > 0 && len(args) > 1 && args[1].IsNumber() {
			total := int(args[1].ToFloat())
			if total < 0 {
				total = 0
			}
			switch {
			case len(out) > total:
				out = out[:total]
			case len(out) < total:
				padded := make([]byte, total)
				copy(padded, out)
				out = padded
			}
		}
		return wrapBytes(out), nil
	})

	if props := ctor.AsNativeFunctionWithProps(); props != nil && props.Properties != nil {
		props.Properties.DefineFixedProperty("prototype", bufferProtoVal)
		props.Properties.SetOwn("from", fromFn)
		props.Properties.SetOwn("alloc", allocFn)
		props.Properties.SetOwn("allocUnsafe", allocUnsafeFn)
		props.Properties.SetOwn("isBuffer", isBufferFn)
		props.Properties.SetOwn("byteLength", byteLengthFn)
		props.Properties.SetOwn("concat", concatFn)
		installBufferMethods(vmInst, bufferProto, props.Properties, wrapBytes)
		// Buffer.isEncoding: Node's normalizeEncoding list, case-insensitive.
		props.Properties.SetOwn("isEncoding", vm.NewNativeFunction(1, false, "isEncoding", func(args []vm.Value) (vm.Value, error) {
			if len(args) == 0 || !args[0].IsString() {
				return vm.False, nil
			}
			switch strings.ToLower(args[0].ToString()) {
			case "utf8", "utf-8", "ucs2", "ucs-2", "utf16le", "utf-16le", "latin1", "binary",
				"base64", "base64url", "hex", "ascii":
				return vm.True, nil
			}
			return vm.False, nil
		}))
		// Buffer.prototype's [[Prototype]] was reparented onto
		// Uint8Array.prototype above (instance-side inheritance - real
		// indexed access, iteration, toBase64/fromHex, etc.), but the
		// *constructor's own* [[Prototype]] (the static side: real
		// Node's `Object.getPrototypeOf(Buffer) === Uint8Array`) was
		// never set, leaving Buffer statically parentless. A native
		// function-with-props' static [[Prototype]] lives on its own
		// Properties table (see pkg/vm/proto.go's TypeNativeFunctionWithProps
		// case - GetPrototypeOf reads nfp.Properties.GetPrototype()), so
		// this is the one call needed. Found the hard way: real undici's
		// client-h1.js reads `Buffer[Symbol.species]` directly
		// (`const FastBuffer = Buffer[Symbol.species]`) - paserati's
		// Symbol.species accessor lives on %TypedArray% and is reached
		// via static inheritance (paserati#381/#383), so without this,
		// Buffer[Symbol.species] stayed undefined even after #383
		// landed, and `new FastBuffer(...)` inside a real wasm host
		// callback threw "undefined is not a constructor" - confirmed
		// directly via a live real-undici E2E trace before writing this
		// (docs/real-node-plan.md, Round 79).
		props.Properties.SetPrototype(uint8ArrayCtorVal)
	}
	bufferProto.SetOwnNonEnumerable("constructor", ctor)

	// subarray()/slice() inherited straight from %TypedArray%.prototype
	// would return a plain Uint8Array, not a Buffer - real engines make
	// these species-construct through `this.constructor`, matching
	// Node's own `Buffer.prototype.slice()` returning a Buffer;
	// paserati's generic TypedArray subarray/slice doesn't do species
	// construction (confirmed directly: a vanilla `new
	// Uint8Array(...).subarray()` on an unrelated subclass stays the
	// base class as well, not a paserati-vs-noderati-specific gap). Real
	// bytes call through to the actual inherited implementation via
	// vmInst.GetProperty (walking the prototype chain, since
	// subarray/slice aren't own properties of Uint8Array.prototype
	// itself) + vmInst.Call with the real `this`, then reparent just the
	// *result* onto Buffer.prototype - same reparenting trick used
	// everywhere else in this file, just applied post-call instead of
	// post-construction.
	wrapInheritedTypedArrayMethod := func(name string) {
		inherited, err := vmInst.GetProperty(u8ProtoVal, name)
		if err != nil || !inherited.IsCallable() {
			return
		}
		bufferProto.SetOwnNonEnumerable(name, vm.NewNativeFunction(2, true, name, func(args []vm.Value) (vm.Value, error) {
			thisVal := vmInst.GetThis()
			result, cerr := vmInst.Call(inherited, thisVal, args)
			if cerr != nil {
				return vm.Undefined, cerr
			}
			if ta := result.AsTypedArray(); ta != nil {
				ta.SetPrototype(bufferProtoVal)
			}
			return result, nil
		}))
	}
	wrapInheritedTypedArrayMethod("subarray")
	// Unlike a TypedArray's, a Buffer's slice() is a view, not a copy.
	bufferProto.SetOwnNonEnumerable("slice", vm.NewNativeFunction(2, true, "slice", func(args []vm.Value) (vm.Value, error) {
		thisVal := vmInst.GetThis()
		subarray, err := vmInst.GetProperty(thisVal, "subarray")
		if err != nil {
			return vm.Undefined, err
		}
		return vmInst.Call(subarray, thisVal, args)
	}))

	// toString(encoding?, start?, end?) - the one real behavioral
	// addition Buffer makes over inherited %TypedArray%.prototype: a
	// generic byte-range-to-string decode, defaulting to utf8. Real
	// `.toBase64()`/`.toHex()`/indexed access/iteration all already come
	// from Uint8Array.prototype via the real prototype chain set up
	// above - nothing to add for those.
	bufferProto.SetOwnNonEnumerable("toString", vm.NewNativeFunction(0, true, "toString", func(args []vm.Value) (vm.Value, error) {
		thisVal := vmInst.GetThis()
		ta := thisVal.AsTypedArray()
		if ta == nil {
			return vm.Undefined, vmInst.NewTypeError("argument must be a buffer")
		}
		// Read-only, so alias the buffer instead of copying all of it just
		// to decode a slice (a 4GB Buffer's toString(start, end) used to
		// take another 4GB).
		data := typedArrayLiveBytes(ta)
		enc, start, end, err := bufferToStringRange(vmInst, len(data), args)
		if err != nil {
			return vm.Undefined, err
		}
		if start >= end {
			return vm.NewString(""), nil
		}
		return vm.NewString(encodeBufferBytes(data[start:end], enc)), nil
	}))

	// toLocaleString is the same function as toString.
	if toString, ok := bufferProto.GetOwn("toString"); ok {
		bufferProto.SetOwnNonEnumerable("toLocaleString", toString)
	}

	// toJSON() was missing entirely - found the hard way while
	// re-probing real undici's fetch() end to end (round 80,
	// docs/real-node-plan.md): JSON.stringify({v: someBuffer}) silently
	// produced {"v":null} instead of real Node's {"type":"Buffer",
	// "data":[...]} - JSON.stringify calls toJSON() on any value that
	// has one, and with none defined here it fell back to treating a
	// Buffer (a typed array) the same way JSON.stringify treats any
	// other object with only non-enumerable numeric-like internals: as
	// empty. A real, silent divergence (wrong output, not a throw) that
	// would corrupt any code logging or serializing a Buffer, not just
	// a hypothetical one.
	bufferProto.SetOwnNonEnumerable("toJSON", vm.NewNativeFunction(0, false, "toJSON", func(args []vm.Value) (vm.Value, error) {
		thisVal := vmInst.GetThis()
		ta := thisVal.AsTypedArray()
		data := typedArrayBytes(ta)
		elems := make([]vm.Value, len(data))
		for i, b := range data {
			elems[i] = vm.NumberValue(float64(b))
		}
		result := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
		result.SetOwn("type", vm.NewString("Buffer"))
		result.SetOwn("data", vm.NewArrayWithArgs(elems))
		return vm.NewValueFromPlainObject(result), nil
	}))

	// write(string, offset?, length?, encoding?) - and the two-arg
	// write(string, encoding) overload real Node also accepts.
	bufferProto.SetOwnNonEnumerable("write", vm.NewNativeFunction(1, true, "write", func(args []vm.Value) (vm.Value, error) {
		thisVal := vmInst.GetThis()
		ta := thisVal.AsTypedArray()
		if ta == nil {
			return vm.Undefined, vmInst.NewTypeError("argument must be a buffer")
		}
		if str := argAt(args, 0); !str.IsString() {
			return vm.Undefined, errInvalidArgType(vmInst, "string", "of type string", str)
		}
		dst := typedArrayLiveBytes(ta)
		enc, off, length, err := bufferWriteRange(vmInst, len(dst), args)
		if err != nil {
			return vm.Undefined, err
		}
		data, derr := decodeBufferString(args[0].ToString(), enc)
		if derr != nil {
			return vm.NumberValue(0), nil
		}
		n := wholeCharacters(data, length, enc)
		if n > 0 {
			copy(dst[off:off+n], data[:n])
		}
		return vm.NumberValue(float64(n)), nil
	}))

	// copy(target[, targetStart[, sourceStart[, sourceEnd]]]) - missing
	// entirely (docs/real-node-plan.md, this round): real, unmodified
	// webpack's own default hash function (xxhash64, `lib/util/hash/
	// wasm-hash.js`) calls `data.copy(mem, buffered, 0, length)`
	// unconditionally on every hash update - `mem` there is a real
	// Buffer view directly over the hash WASM instance's own linear
	// memory (`Buffer.from(exports.memory.buffer, 0, 65536)`) - so a
	// missing `.copy()` broke real webpack's own module-build hashing
	// step (`NormalModule._initBuildHash`), one layer past every prior
	// fix this investigation made to get this far. Real Node's own
	// semantics: copies bytes from `this` into `target`, correctly
	// handling the case where `target` and `this` share the same
	// underlying buffer with overlapping ranges (Go's builtin copy()
	// already has memmove-safe overlap semantics, so no special-casing
	// needed here) - which the WASM-memory-view case above genuinely
	// exercises, since intermediate hash state can alias the same
	// linear memory buffer across calls.
	bufferProto.SetOwnNonEnumerable("copy", vm.NewNativeFunction(1, true, "copy", func(args []vm.Value) (vm.Value, error) {
		thisVal := vmInst.GetThis()
		srcTA := thisVal.AsTypedArray()
		if srcTA == nil || len(args) == 0 {
			return vm.NumberValue(0), nil
		}
		dstTA := args[0].AsTypedArray()
		if dstTA == nil {
			return vm.NumberValue(0), nil
		}
		targetStart, sourceStart := 0, 0
		sourceEnd := srcTA.GetByteLength()
		if len(args) >= 2 && args[1].IsNumber() {
			targetStart = int(args[1].ToFloat())
		}
		if len(args) >= 3 && args[2].IsNumber() {
			sourceStart = int(args[2].ToFloat())
		}
		if len(args) >= 4 && args[3].IsNumber() {
			sourceEnd = int(args[3].ToFloat())
		}
		if sourceEnd > srcTA.GetByteLength() {
			sourceEnd = srcTA.GetByteLength()
		}
		n := sourceEnd - sourceStart
		if remaining := dstTA.GetByteLength() - targetStart; n > remaining {
			n = remaining
		}
		if n <= 0 || sourceStart < 0 || targetStart < 0 {
			return vm.NumberValue(0), nil
		}
		srcBuf, dstBuf := srcTA.GetBuffer(), dstTA.GetBuffer()
		if srcBuf == nil || srcBuf.IsDetached() || dstBuf == nil || dstBuf.IsDetached() {
			return vm.NumberValue(0), nil
		}
		srcData, dstData := srcBuf.GetData(), dstBuf.GetData()
		srcStart := srcTA.GetByteOffset() + sourceStart
		dstStart := dstTA.GetByteOffset() + targetStart
		copy(dstData[dstStart:dstStart+n], srcData[srcStart:srcStart+n])
		return vm.NumberValue(float64(n)), nil
	}))

	// Node's FastBuffer: what Buffer[Symbol.species] and Buffer.of build
	// with, so map/filter/slice/of make Buffers without going through
	// Buffer() and its DEP0005 warning.
	fastBuffer := vm.NewConstructorWithProps(1, true, "FastBuffer", fromInput)
	if fp := fastBuffer.AsNativeFunctionWithProps(); fp != nil && fp.Properties != nil {
		fp.Properties.DefineFixedProperty("prototype", bufferProtoVal)
		fp.Properties.SetPrototype(uint8ArrayCtorVal) // class FastBuffer extends Uint8Array
	}
	if cp := ctor.AsNativeFunctionWithProps(); cp != nil && cp.Properties != nil {
		cp.Properties.SetOwnNonEnumerable("of", vm.NewNativeFunction(0, true, "of", func(args []vm.Value) (vm.Value, error) {
			return fromInput([]vm.Value{vm.NewArrayWithArgs(args)})
		}))
	}
	if defineProperty := jsGlobalMethod(vmInst, "Object", "defineProperty"); defineProperty.IsCallable() {
		d := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
		d.SetOwn("get", vm.NewNativeFunction(0, false, "get [Symbol.species]", func(_ []vm.Value) (vm.Value, error) {
			return fastBuffer, nil
		}))
		d.SetOwn("configurable", vm.True)
		_, _ = vmInst.Call(defineProperty, vm.Undefined, []vm.Value{ctor, vmInst.SymbolSpecies, vm.NewValueFromPlainObject(d)})
	}

	return ctor
}

// wrapBuffer builds a real Buffer instance from raw Go bytes - the
// bridge used by other host files (crypto.go's randomBytes, net.go's
// socket data events, zlib.go's decompressed chunks) that already hold
// real []byte and just need a real Buffer wrapper around it. Builds the
// value directly (real ArrayBuffer + real Uint8Array, reparented onto
// Buffer.prototype) rather than round-tripping through a JS-level
// Buffer.from call - same construction buildBufferConstructor's own
// wrapBytes closure does, duplicated here since that closure isn't
// exported past its own function.
//
// Reads "Buffer" off globalThis's own properties, not via
// vmInst.GetGlobal("Buffer") - GetGlobal only resolves compile-time
// reserved global slots (pkg/vm/vm.go's name->index heap map), and
// Buffer, like every other host-injected global in this codebase
// (file_global.go, message_port_global.go, ...), is installed by
// writing directly onto globalThis's own-property map instead, which
// GetGlobal does not fall back to (see host.go's installModules doc
// comment for the same lesson learned the hard way for
// setTimeout/timeout_object.go).
func wrapBuffer(vmInst *vm.VM, data []byte) vm.Value {
	protoVal := bufferPrototype(vmInst)
	if protoVal.IsUndefined() {
		return vm.Undefined
	}
	return newBufferWithProto(data, protoVal)
}

// bufferPrototype is the current globalThis.Buffer's prototype, or
// undefined when Buffer is not the host's constructor (user code may
// reassign the global).
func bufferPrototype(vmInst *vm.VM) vm.Value {
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok {
		return vm.Undefined
	}
	gobj := gt.AsPlainObject()
	if gobj == nil {
		return vm.Undefined
	}
	bufferCtorVal, ok := gobj.GetOwn("Buffer")
	if !ok || bufferCtorVal.Type() != vm.TypeNativeFunctionWithProps {
		return vm.Undefined
	}
	props := bufferCtorVal.AsNativeFunctionWithProps()
	if props == nil || props.Properties == nil {
		return vm.Undefined
	}
	protoVal, ok := props.Properties.GetOwn("prototype")
	if !ok {
		return vm.Undefined
	}
	return protoVal
}

// newBufferWithProto copies data into a new Uint8Array with proto
// (Buffer.prototype).
func newBufferWithProto(data []byte, protoVal vm.Value) vm.Value {
	ab := vm.NewArrayBuffer(len(data))
	abo := ab.AsArrayBuffer()
	copy(abo.GetData(), data)
	v := vm.NewTypedArray(vm.TypedArrayUint8, abo, 0, -1)
	if ta := v.AsTypedArray(); ta != nil {
		ta.SetPrototype(protoVal)
	}
	return v
}

// pendingDeprecation is --pending-deprecation, or NODE_PENDING_DEPRECATION=1.
func pendingDeprecation() bool {
	return hasExecArg("--pending-deprecation") || os.Getenv("NODE_PENDING_DEPRECATION") == "1"
}

// callerInNodeModules is Node's isInsideNodeModules(frameLimit): whether
// the nearest of the first frameLimit JS frames that is not noderati's own
// code belongs to a file under node_modules.
func callerInNodeModules(vmInst *vm.VM, frameLimit int) bool {
	n := 0
	for _, line := range strings.Split(vmInst.CaptureStackTrace(), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "at ") {
			continue
		}
		if n++; n > frameLimit {
			break
		}
		if strings.Contains(line, "noderati-shim:") || strings.Contains(line, "(node:") || strings.HasPrefix(line, "at node:") {
			continue
		}
		return strings.Contains(line, "/node_modules/") || strings.Contains(line, `\node_modules\`)
	}
	return false
}
