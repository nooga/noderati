package host

import (
	"math"
	"strconv"

	"github.com/nooga/paserati/pkg/builtins"
	"github.com/nooga/paserati/pkg/vm"
)

// clone.go is the structured clone algorithm with transfer, split into its
// two halves: serialize turns a value into a message, a graph of records
// that belongs to no VM, and materialize builds the value again, in the same
// VM or in another one on another goroutine. Everything that leaves a thread
// goes through here: MessagePort, Worker messages, workerData, environment
// data, BroadcastChannel and structuredClone.
//
// Records are never changed after serialize returns, so a message may be
// materialized by several threads at once (BroadcastChannel).

type cloneKind uint8

const (
	clonePrimitive cloneKind = iota
	cloneObject
	cloneArray
	cloneMap
	cloneSet
	cloneDate
	cloneRegExp
	cloneBoxed
	cloneError
	cloneDOMException
	cloneArrayBuffer
	cloneSharedArrayBuffer
	cloneTypedArray
	cloneDataView
	cloneBlob
	cloneWasmModule
	cloneHost // an entry of message.hosts
)

type cloneRecord struct {
	kind cloneKind
	// prim is the value of a primitive or a wrapper object, and a date's time
	// value. Primitives hold no reference to a VM.
	prim vm.Value
	// An object's properties, an array's elements and other properties, a
	// map's keys and values in turn, a set's members, an error's cause.
	keys  []string
	items []*cloneRecord
	// name, text, more: an error's class, message and stack; a regular
	// expression's source and flags; a Blob's type and a File's name.
	name, text, more string
	hasText, hasMore bool
	length           int

	buffer  *vm.ArrayBufferObject // no JavaScript code can reach it
	shared  *vm.SharedArrayBufferObject
	element vm.TypedArrayKind
	offset  int
	index   int // in message.hosts
	data    []byte
}

// cloneHostEntry is an object that is more than its data: a MessagePort, or
// one that a JavaScript class rebuilds (its deserialize function).
type cloneHostEntry struct {
	port *portData
	info string
	data *cloneRecord
}

type message struct {
	root  *cloneRecord
	hosts []*cloneHostEntry
	// several receivers: buffers must be copied, not handed over.
	broadcast bool
	// end is the last message of a port whose peer is gone.
	end bool
}

// discard closes the ports in a message that nobody will receive.
func (m *message) discard() {
	for _, h := range m.hosts {
		if h.port != nil {
			h.port.disentangle()
		}
	}
}

type cloneWriter struct {
	ts   *threadState
	vm   *vm.VM
	memo map[vm.Value]*cloneRecord
	msg  *message
	// transfers says what is on the transfer list.
	transfers map[vm.Value]bool
	// objects are the values msg.hosts stands for.
	objects []vm.Value
	source  *messagePort
}

func throwDataClone(ts *threadState, text string) error {
	vmInst := ts.p.GetVM()
	if ctor := ts.domException(); ctor.IsCallable() {
		if v, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(text), vm.NewString("DataCloneError")}); err == nil {
			return vmInst.NewExceptionError(v)
		}
	}
	return vmInst.NewTypeError("DataCloneError: " + text)
}

// serialize makes a message of v. The objects on the transfer list change
// hands: once it has succeeded they can no longer be used here. source is the
// port the message is posted to, if any.
func (ts *threadState) serialize(v vm.Value, transfer []vm.Value, source *messagePort) (*message, error) {
	w := &cloneWriter{ts: ts, vm: ts.p.GetVM(), memo: map[vm.Value]*cloneRecord{}, msg: &message{}, transfers: map[vm.Value]bool{}, source: source}
	var buffers []vm.Value
	for _, t := range transfer {
		isBuffer, err := w.addTransfer(t)
		if err != nil {
			return nil, err
		}
		if isBuffer {
			buffers = append(buffers, t)
		}
	}
	root, err := w.write(v)
	if err != nil {
		return nil, err
	}
	w.msg.root = root
	// Handing over an object can bring further ones along.
	for i := 0; i < len(w.objects); i++ {
		if err := w.finishHost(i); err != nil {
			w.msg.discard()
			return nil, err
		}
	}
	for _, b := range buffers {
		moved, err := b.AsArrayBuffer().Transfer(-1, true)
		if err != nil {
			return nil, throwDataClone(ts, "Cannot transfer object of unsupported type.")
		}
		if r := w.memo[b]; r != nil {
			r.buffer = moved
		}
	}
	return w.msg, nil
}

func (w *cloneWriter) addTransfer(t vm.Value) (isBuffer bool, err error) {
	port := portOf(t)
	kind := ""
	switch {
	case t.Type() == vm.TypeArrayBuffer:
		kind = "ArrayBuffer"
	case port != nil:
		kind = "MessagePort"
	case w.method(t, w.ts.transferSymbol).IsCallable():
		kind = "host object"
	default:
		return false, throwDataClone(w.ts, "Found invalid value in transferList.")
	}
	// An external buffer (a WebAssembly.Memory's) is refused here, before anything
	// on the list has changed hands, as node does.
	if w.ts.untransferable.AsWeakSet().Has(t) || (kind == "ArrayBuffer" && (t.AsArrayBuffer().IsDetached() || t.AsArrayBuffer().IsExternal())) {
		return false, throwDataClone(w.ts, "Cannot transfer object of unsupported type.")
	}
	if port != nil && port == w.source {
		return false, throwDataClone(w.ts, "Transfer list contains source port")
	}
	if port != nil && !port.open() {
		return false, throwDataClone(w.ts, "MessagePort in transfer list is already detached")
	}
	if w.transfers[t] {
		return false, throwDataClone(w.ts, "Transfer list contains duplicate "+kind)
	}
	w.transfers[t] = true
	if kind != "ArrayBuffer" {
		w.host(t)
	}
	return kind == "ArrayBuffer", nil
}

func (w *cloneWriter) host(v vm.Value) *cloneRecord {
	if r, ok := w.memo[v]; ok {
		return r
	}
	r := &cloneRecord{kind: cloneHost, index: len(w.objects)}
	w.memo[v] = r
	w.objects = append(w.objects, v)
	w.msg.hosts = append(w.msg.hosts, &cloneHostEntry{})
	return r
}

// method is the value of v's symbol-keyed property.
func (w *cloneWriter) method(v, symbol vm.Value) vm.Value {
	if v.Type() != vm.TypeObject || symbol.Type() != vm.TypeSymbol {
		return vm.Undefined
	}
	fn, _, err := w.vm.GetSymbolPropertyWithGetter(v, symbol)
	if err != nil {
		return vm.Undefined
	}
	return fn
}

// finishHost takes what hosts[i] needs out of its object.
func (w *cloneWriter) finishHost(i int) error {
	v, entry := w.objects[i], w.msg.hosts[i]
	if port := portOf(v); port != nil {
		entry.port = port.detach()
		return nil
	}
	symbol := w.ts.cloneSymbol
	if w.transfers[v] {
		symbol = w.ts.transferSymbol
	}
	packed, err := w.vm.Call(w.method(v, symbol), v, nil)
	if err != nil {
		return err
	}
	info, err := w.vm.GetProperty(packed, "deserializeInfo")
	if err != nil {
		return err
	}
	data, err := w.vm.GetProperty(packed, "data")
	if err != nil {
		return err
	}
	entry.info = info.ToString()
	entry.data, err = w.write(data)
	return err
}

func (w *cloneWriter) cannotClone(what string) error {
	return throwDataClone(w.ts, what+" could not be cloned.")
}

// functionSource is String(fn).
func functionSource(vmInst *vm.VM, fn vm.Value) string {
	if toString, err := vmInst.GetProperty(fn, "toString"); err == nil && toString.IsCallable() {
		if s, err := vmInst.Call(toString, fn, nil); err == nil && s.IsString() {
			return s.ToString()
		}
	}
	return fn.ToString()
}

func (w *cloneWriter) write(v vm.Value) (*cloneRecord, error) {
	switch v.Type() {
	case vm.TypeUndefined, vm.TypeNull, vm.TypeBoolean, vm.TypeIntegerNumber, vm.TypeFloatNumber, vm.TypeBigInt, vm.TypeString:
		return &cloneRecord{prim: v}, nil
	case vm.TypeSymbol:
		return nil, w.cannotClone(v.ToString())
	}
	if done, ok := w.memo[v]; ok {
		return done, nil
	}
	r := &cloneRecord{}
	switch v.Type() {
	case vm.TypeArray:
		w.memo[v] = r
		return r, w.writeArray(v, r)
	case vm.TypeMap:
		r.kind = cloneMap
		w.memo[v] = r
		var entries []vm.Value
		v.AsMap().ForEach(func(key, value vm.Value) { entries = append(entries, key, value) })
		return r, w.writeAll(entries, r)
	case vm.TypeSet:
		r.kind = cloneSet
		w.memo[v] = r
		var entries []vm.Value
		v.AsSet().ForEach(func(value vm.Value) { entries = append(entries, value) })
		return r, w.writeAll(entries, r)
	case vm.TypeRegExp:
		re := v.AsRegExpObject()
		r.kind, r.name, r.text = cloneRegExp, re.GetSource(), re.GetFlags()
	case vm.TypeArrayBuffer:
		src := v.AsArrayBuffer()
		if src.IsDetached() {
			return nil, throwDataClone(w.ts, "An ArrayBuffer is detached and could not be cloned.")
		}
		r.kind = cloneArrayBuffer
		if !w.transfers[v] {
			r.buffer = copyArrayBuffer(src)
		}
	case vm.TypeSharedArrayBuffer:
		r.kind = cloneSharedArrayBuffer
		r.shared = vm.NewSharedArrayBufferSharing(v.AsSharedArrayBuffer()).AsSharedArrayBuffer()
	case vm.TypeTypedArray:
		ta := v.AsTypedArray()
		r.kind, r.element, r.offset, r.length = cloneTypedArray, ta.GetElementType(), ta.GetByteOffset(), ta.GetLength()
		if ta.IsLengthTracking() {
			r.length = -1
		}
		w.memo[v] = r
		return r, w.writeAll([]vm.Value{viewedBuffer(ta.IsSharedBuffer(), ta.GetSharedBuffer(), ta.GetBuffer())}, r)
	case vm.TypeDataView:
		dv := v.AsDataView()
		r.kind, r.offset, r.length = cloneDataView, dv.GetByteOffset(), dv.GetByteLength()
		if dv.IsLengthTracking() {
			r.length = -1
		}
		w.memo[v] = r
		return r, w.writeAll([]vm.Value{viewedBuffer(dv.IsSharedBuffer(), dv.GetSharedBuffer(), dv.GetBuffer())}, r)
	case vm.TypeObject:
		return w.writeObject(v, r)
	case vm.TypeDictObject:
		r.kind = cloneObject
		w.memo[v] = r
		return r, w.writeProperties(v, ownStringKeys(w.vm, v), r)
	case vm.TypeProxy:
		// process.env is a Proxy here but clones as its variables, as in Node.
		if isProcessEnv(w.vm, v) {
			return w.write(v.AsProxy().Target())
		}
		return nil, w.cannotClone("#<Object>")
	default:
		if v.IsCallable() {
			return nil, w.cannotClone(functionSource(w.vm, v))
		}
		return nil, w.cannotClone(w.describe(v))
	}
	w.memo[v] = r
	return r, nil
}

func viewedBuffer(isShared bool, shared *vm.SharedArrayBufferObject, buffer *vm.ArrayBufferObject) vm.Value {
	if isShared {
		return vm.NewSharedArrayBufferFromObject(shared)
	}
	return vm.NewArrayBufferFromObject(buffer)
}

func copyArrayBuffer(src *vm.ArrayBufferObject) *vm.ArrayBufferObject {
	data := src.GetData()
	var out vm.Value
	if src.IsResizable() {
		out = vm.NewResizableArrayBuffer(len(data), src.MaxByteLength())
	} else {
		out = vm.NewArrayBuffer(len(data))
	}
	copy(out.AsArrayBuffer().GetData(), data)
	return out.AsArrayBuffer()
}

// describe names an object the way V8's messages do.
func (w *cloneWriter) describe(v vm.Value) string {
	switch v.Type() {
	case vm.TypeGenerator:
		return "[object Generator]"
	case vm.TypeAsyncGenerator:
		return "[object AsyncGenerator]"
	}
	if ctor, err := w.vm.GetProperty(v, "constructor"); err == nil && ctor.IsCallable() {
		if name, err := w.vm.GetProperty(ctor, "name"); err == nil && name.IsString() && name.ToString() != "" {
			return "#<" + name.ToString() + ">"
		}
	}
	return "#<Object>"
}

func (w *cloneWriter) writeAll(values []vm.Value, r *cloneRecord) error {
	r.items = make([]*cloneRecord, 0, len(values))
	for _, v := range values {
		item, err := w.write(v)
		if err != nil {
			return err
		}
		r.items = append(r.items, item)
	}
	return nil
}

func (w *cloneWriter) writeProperties(v vm.Value, keys []string, r *cloneRecord) error {
	for _, key := range keys {
		// Not GetOwn: a getter runs.
		value, err := w.vm.GetProperty(v, key)
		if err != nil {
			return err
		}
		item, err := w.write(value)
		if err != nil {
			return err
		}
		r.keys = append(r.keys, key)
		r.items = append(r.items, item)
	}
	return nil
}

func (w *cloneWriter) writeArray(v vm.Value, r *cloneRecord) error {
	arr := v.AsArray()
	r.kind, r.length = cloneArray, arr.Length()
	named := arr.OwnNamedKeys()
	// A dense array's items stand for themselves; otherwise keys has the
	// index or name of each.
	dense := len(named) == 0 && arr.DenseLength() == r.length
	for i := 0; dense && i < r.length; i++ {
		dense = arr.HasIndex(i)
	}
	if dense {
		r.items = make([]*cloneRecord, 0, r.length)
		for i := 0; i < r.length; i++ {
			value, err := w.vm.GetProperty(v, strconv.Itoa(i))
			if err != nil {
				return err
			}
			item, err := w.write(value)
			if err != nil {
				return err
			}
			r.items = append(r.items, item)
		}
		return nil
	}
	return w.writeProperties(v, ownStringKeys(w.vm, v), r)
}

func (w *cloneWriter) writeObject(v vm.Value, r *cloneRecord) (*cloneRecord, error) {
	obj := v.AsPlainObject()
	unsupported := func() error {
		return throwDataClone(w.ts, "Cannot clone object of unsupported type.")
	}
	if w.ts.marksUncloneable && w.ts.uncloneable.AsWeakSet().Has(v) {
		return nil, unsupported()
	}
	switch obj.InternalSlots().(type) {
	case *messagePort:
		return nil, w.needsTransfer()
	case *builtins.Blob:
		if err := w.writeBlob(v, r); err != nil {
			return nil, err
		}
		w.memo[v] = r
		return r, nil
	}
	if w.method(v, w.ts.cloneSymbol).IsCallable() {
		return w.host(v), nil
	}
	if w.method(v, w.ts.transferSymbol).IsCallable() {
		return nil, w.needsTransfer()
	}
	if id, ok := obj.GetOwn(wasmModuleHandleMarker); ok {
		if data, ok := wasmModuleRegistry.Load(uint64(id.ToFloat())); ok {
			r.kind, r.data = cloneWasmModule, data.([]byte)
			w.memo[v] = r
			return r, nil
		}
	}
	if ts, ok := obj.GetInternal("__timestamp__"); ok {
		r.kind, r.prim = cloneDate, ts
		w.memo[v] = r
		return r, nil
	}
	if prim, ok := obj.GetInternal("[[PrimitiveValue]]"); ok {
		if prim.Type() == vm.TypeSymbol {
			return nil, w.cannotClone("[object Symbol]")
		}
		r.kind, r.prim = cloneBoxed, prim
		w.memo[v] = r
		return r, nil
	}
	if _, ok := obj.GetInternal("[[ErrorData]]"); ok {
		w.memo[v] = r
		return r, w.writeError(v, r)
	}
	r.kind = cloneObject
	w.memo[v] = r
	return r, w.writeProperties(v, ownStringKeys(w.vm, v), r)
}

func (w *cloneWriter) needsTransfer() error {
	return throwDataClone(w.ts, "Object that needs transfer was found in message but not listed in transferList")
}

func (w *cloneWriter) writeError(v vm.Value, r *cloneRecord) error {
	obj := v.AsPlainObject()
	r.kind, r.name = cloneError, "Error"
	name, err := w.vm.GetProperty(v, "name")
	if err != nil {
		return err
	}
	if name.IsString() {
		switch s := name.ToString(); s {
		case "EvalError", "RangeError", "ReferenceError", "SyntaxError", "TypeError", "URIError":
			r.name = s
		}
	}
	if w.isDOMException(obj) {
		r.kind, r.name = cloneDOMException, name.ToString()
	}
	if text, err := w.vm.GetProperty(v, "message"); err != nil {
		return err
	} else if _, own := obj.GetOwn("message"); own || r.kind == cloneDOMException {
		r.text, r.hasText = text.ToString(), true
	}
	stack, err := w.vm.GetProperty(v, "stack")
	if err != nil {
		return err
	}
	if stack.IsString() {
		r.more, r.hasMore = stack.ToString(), true
	}
	if cause, ok := obj.GetOwn("cause"); ok {
		return w.writeAll([]vm.Value{cause}, r)
	}
	return nil
}

func (w *cloneWriter) isDOMException(obj *vm.PlainObject) bool {
	ctor, ok := globalValue(w.vm, "DOMException")
	if !ok {
		return false
	}
	proto, err := w.vm.GetProperty(ctor, "prototype")
	return err == nil && proto.IsObject() && obj.GetPrototype().Is(proto)
}

func (w *cloneWriter) writeBlob(v vm.Value, r *cloneRecord) error {
	arrayBuffer, err := w.vm.GetProperty(v, "arrayBuffer")
	if err != nil {
		return err
	}
	// The engine has all of a Blob's bytes, so the promise is fulfilled.
	promise, err := w.vm.Call(arrayBuffer, v, nil)
	if err != nil {
		return err
	}
	p := promise.AsPromise()
	if p == nil || p.GetState() != vm.PromiseFulfilled || p.GetResult().Type() != vm.TypeArrayBuffer {
		return throwDataClone(w.ts, "Cannot clone object of unsupported type.")
	}
	mime, _ := w.vm.GetProperty(v, "type")
	r.kind, r.name, r.data = cloneBlob, mime.ToString(), p.GetResult().AsArrayBuffer().GetData()
	if fileCtor, ok := globalValue(w.vm, "File"); ok {
		if proto, err := w.vm.GetProperty(fileCtor, "prototype"); err == nil && v.AsPlainObject().GetPrototype().Is(proto) {
			name, _ := w.vm.GetProperty(v, "name")
			r.text, r.hasText = name.ToString(), true
			r.prim, _ = w.vm.GetProperty(v, "lastModified")
		}
	}
	return nil
}

// --- the receiving half ---

type cloneReader struct {
	ts    *threadState
	vm    *vm.VM
	msg   *message
	memo  map[*cloneRecord]vm.Value
	hosts []vm.Value
	ctx   *vmContext
	built []*messagePort
}

// materialize builds a message's value in this VM, in the given vm context
// if there is one. ports are the MessagePorts that came along.
func (ts *threadState) materialize(m *message, ctx *vmContext) (value vm.Value, ports []vm.Value, err error) {
	r := &cloneReader{ts: ts, vm: ts.p.GetVM(), msg: m, memo: map[*cloneRecord]vm.Value{}, hosts: make([]vm.Value, len(m.hosts)), ctx: ctx}
	defer func() {
		if err != nil {
			for _, p := range r.built {
				p.close()
			}
			m.discard()
		}
	}()
	// Ports first: the rest may need JavaScript that fails.
	for i, h := range m.hosts {
		if h.port == nil {
			continue
		}
		p, err := ts.newPort(h.port, ctx)
		if err != nil {
			return vm.Undefined, nil, err
		}
		r.built = append(r.built, p)
		r.hosts[i] = p.obj
		ports = append(ports, p.obj)
	}
	for i := range m.hosts {
		if _, err := r.host(i); err != nil {
			return vm.Undefined, nil, err
		}
	}
	if m.root == nil {
		return vm.Undefined, ports, nil
	}
	value, err = r.read(m.root)
	return value, ports, err
}

func (r *cloneReader) host(i int) (vm.Value, error) {
	if v := r.hosts[i]; v.Type() == vm.TypeObject {
		return v, nil
	}
	h := r.msg.hosts[i]
	if r.ctx != nil {
		return vm.Undefined, newErrorWithProps(r.vm, "Error",
			"A message object could not be deserialized successfully in the target vm.Context",
			"code", "ERR_MESSAGE_TARGET_CONTEXT_UNAVAILABLE")
	}
	deserialize, err := r.ts.messaging.get("deserializeHost")
	if err != nil {
		return vm.Undefined, err
	}
	data, err := r.read(h.data)
	if err != nil {
		return vm.Undefined, err
	}
	v, err := r.vm.Call(deserialize, vm.Undefined, []vm.Value{vm.NewString(h.info), data})
	r.hosts[i] = v
	return v, err
}

func (r *cloneReader) read(c *cloneRecord) (vm.Value, error) {
	switch c.kind {
	case clonePrimitive:
		return c.prim, nil
	case cloneHost:
		return r.host(c.index)
	}
	if done, ok := r.memo[c]; ok {
		return done, nil
	}
	out := vm.Undefined
	switch c.kind {
	case cloneObject:
		out = vm.NewObject(r.vm.ObjectPrototype)
		r.memo[c] = out
		obj := out.AsPlainObject()
		for i, key := range c.keys {
			v, err := r.read(c.items[i])
			if err != nil {
				return vm.Undefined, err
			}
			obj.SetOwn(key, v)
		}
		return out, nil
	case cloneArray:
		return r.readArray(c)
	case cloneMap:
		out = vm.NewMap()
		out.AsMap().SetPrototype(r.vm.MapPrototype)
		r.memo[c] = out
		for i := 0; i+1 < len(c.items); i += 2 {
			key, err := r.read(c.items[i])
			if err != nil {
				return vm.Undefined, err
			}
			value, err := r.read(c.items[i+1])
			if err != nil {
				return vm.Undefined, err
			}
			out.AsMap().Set(key, value)
		}
		return out, nil
	case cloneSet:
		out = vm.NewSet()
		out.AsSet().SetPrototype(r.vm.SetPrototype)
		r.memo[c] = out
		for _, item := range c.items {
			v, err := r.read(item)
			if err != nil {
				return vm.Undefined, err
			}
			out.AsSet().Add(v)
		}
		return out, nil
	case cloneDate:
		out = vm.NewObject(r.vm.DatePrototype)
		out.AsPlainObject().SetInternal("__timestamp__", c.prim)
	case cloneRegExp:
		var err error
		if out, err = vm.NewRegExp(c.name, c.text); err != nil {
			return vm.Undefined, err
		}
	case cloneBoxed:
		var err error
		if out, err = r.vm.ToObject(c.prim); err != nil {
			return vm.Undefined, err
		}
	case cloneError, cloneDOMException:
		return r.readError(c)
	case cloneArrayBuffer:
		buffer := c.buffer
		if r.msg.broadcast {
			buffer = copyArrayBuffer(buffer)
		}
		out = vm.NewArrayBufferFromObject(buffer)
	case cloneSharedArrayBuffer:
		out = vm.NewSharedArrayBufferSharing(c.shared)
	case cloneTypedArray, cloneDataView:
		viewed, err := r.read(c.items[0])
		if err != nil {
			return vm.Undefined, err
		}
		var data any = viewed.AsSharedArrayBuffer()
		if viewed.Type() == vm.TypeArrayBuffer {
			data = viewed.AsArrayBuffer()
		}
		if c.kind == cloneTypedArray {
			out = vm.NewTypedArray(c.element, data, c.offset, c.length)
		} else {
			out = vm.NewDataView(data.(vm.BufferData), c.offset, max(c.length, 0), c.length < 0)
		}
	case cloneBlob:
		out = builtins.NewBlobValue(r.vm, c.data, c.name)
		if c.hasText {
			ctor, _ := globalValue(r.vm, "File")
			init := vm.NewObject(r.vm.ObjectPrototype).AsPlainObject()
			init.SetOwn("type", vm.NewString(c.name))
			init.SetOwn("lastModified", c.prim)
			file, err := r.vm.Construct(ctor, []vm.Value{vm.NewArrayWithArgs([]vm.Value{out}), vm.NewString(c.text), vm.NewValueFromPlainObject(init)})
			if err != nil {
				return vm.Undefined, err
			}
			out = file
		}
	case cloneWasmModule:
		var err error
		if out, err = wasmModuleFromBytes(r.vm, c.data); err != nil {
			return vm.Undefined, err
		}
	}
	r.memo[c] = out
	return out, nil
}

func (r *cloneReader) readArray(c *cloneRecord) (vm.Value, error) {
	out := r.vm.NewArrayFromSlice(nil)
	r.memo[c] = out
	arr := out.AsArray()
	if c.keys == nil {
		values := make([]vm.Value, len(c.items))
		for i := range values {
			values[i] = vm.Undefined
		}
		for i, item := range c.items {
			v, err := r.read(item)
			if err != nil {
				return vm.Undefined, err
			}
			values[i] = v
		}
		arr.SetElements(values)
		// A sparse array without any element.
		if len(values) < c.length {
			arr.SetLength(c.length)
		}
		return out, nil
	}
	arr.SetLength(c.length)
	for i, key := range c.keys {
		v, err := r.read(c.items[i])
		if err != nil {
			return vm.Undefined, err
		}
		if n, err := strconv.Atoi(key); err == nil && n >= 0 && n < math.MaxUint32 && strconv.Itoa(n) == key {
			arr.Set(n, v)
		} else {
			arr.SetOwn(key, v)
		}
	}
	return out, nil
}

func (r *cloneReader) readError(c *cloneRecord) (vm.Value, error) {
	var out vm.Value
	var err error
	if c.kind == cloneDOMException {
		out, err = r.vm.Construct(r.ts.domException(), []vm.Value{vm.NewString(c.text), vm.NewString(c.name)})
	} else {
		ctor, _ := r.vm.GetGlobal(c.name)
		var args []vm.Value
		if c.hasText {
			args = append(args, vm.NewString(c.text))
		}
		out, err = r.vm.Construct(ctor, args)
	}
	if err != nil {
		return vm.Undefined, err
	}
	r.memo[c] = out
	stack := vm.Undefined
	if c.hasMore {
		stack = vm.NewString(c.more)
	}
	if err := r.vm.SetProperty(out, "stack", stack); err != nil {
		return vm.Undefined, err
	}
	if len(c.items) > 0 {
		cause, err := r.read(c.items[0])
		if err != nil {
			return vm.Undefined, err
		}
		out.AsPlainObject().SetOwnNonEnumerable("cause", cause)
	}
	return out, nil
}
