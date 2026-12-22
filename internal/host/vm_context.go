package host

import (
	"slices"
	"strings"
	"unicode"

	"github.com/nooga/paserati/pkg/builtins"
	"github.com/nooga/paserati/pkg/driver"
	prt "github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
)

// vm_context.go is the realm behind a node:vm context.
//
// The contextified object (the sandbox) is the realm's global object, and the
// engine keeps the realm's global variables nowhere else
// (Realm.FollowGlobalObject): a change on either side, an accessor, a deletion
// or an attribute is seen on the other at once. The builtins are globals that
// are not properties of it, and neither are top-level let, const and class.
//
// Only an ordinary object can be followed. A Proxy or an array as sandbox gets a
// stand-in, see exotic.

// vmContext is the state of one context.
type vmContext struct {
	host *vmHost
	p    *driver.Paserati
	// realm is nil for the program's own context, which runs like any other
	// code in the engine's main realm.
	realm *vm.Realm
	// global is the realm's global object: the sandbox, or for one that is
	// not an ordinary object (a Proxy, an array), an object that
	// inherits from it, whose own properties are moved to it after each run.
	global  *vm.PlainObject
	sandbox vm.Value
	vanilla bool // made without a sandbox (vm.constants.DONT_CONTEXTIFY)
	// noStrings says that code generation from strings is forbidden.
	noStrings bool
	// lexical and declared are the names earlier scripts declared with let,
	// const and class, and with var and function.
	lexical  map[string]bool
	declared map[string]bool
}

const vmContextSlot = "[[NodeVMContext]]"

// vmExoticContexts are the contexts of sandboxes that cannot carry a hidden
// slot, by the object's identity.
var vmExoticContexts = map[any]*vmContext{}

// vmIdentity is what vmExoticContexts knows an object by, nil for a value
// that cannot be a sandbox.
func vmIdentity(v vm.Value) any {
	switch v.Type() {
	case vm.TypeProxy:
		return v.AsProxy()
	case vm.TypeArray:
		return v.AsArray()
	case vm.TypeDictObject:
		return v.AsDictObject()
	case vm.TypeMap:
		return v.AsMap()
	case vm.TypeSet:
		return v.AsSet()
	}
	return nil
}

// vmContextOf is the context of a contextified object, nil for anything else.
func vmContextOf(v vm.Value) *vmContext {
	if v.Type() == vm.TypeObject {
		if holder, ok := v.AsPlainObject().GetInternal(vmContextSlot); ok {
			c, _ := holder.AsPlainObject().InternalSlots().(*vmContext)
			return c
		}
		return nil
	}
	if id := vmIdentity(v); id != nil {
		jsShimMu.Lock()
		defer jsShimMu.Unlock()
		return vmExoticContexts[id]
	}
	return nil
}

func (c *vmContext) attach(v vm.Value) {
	if v.Type() == vm.TypeObject {
		holder := vm.NewObject(vm.Null).AsPlainObject()
		holder.SetInternalSlots(c)
		v.AsPlainObject().SetInternal(vmContextSlot, vm.NewValueFromPlainObject(holder))
	} else if id := vmIdentity(v); id != nil {
		jsShimMu.Lock()
		vmExoticContexts[id] = c
		jsShimMu.Unlock()
	}
}

// notInContexts are the engine's builtins that Node's contexts do not have:
// they are either Node's own globals or paserati's.
var notInContexts = map[string]bool{}

func init() {
	for _, name := range []string{"AbortController", "AbortSignal", "Blob", "ByteLengthQueuingStrategy", "CountQueuingStrategy",
		"CustomEvent", "DOMException", "Event", "EventTarget", "File", "FormData", "Headers", "Paserati",
		"ReadableByteStreamController", "ReadableStream", "ReadableStreamBYOBReader", "ReadableStreamBYOBRequest",
		"ReadableStreamDefaultController", "ReadableStreamDefaultReader", "Request", "Response", "ShadowRealm", "TextDecoder",
		"TextEncoder", "TransformStream", "TransformStreamDefaultController", "URL", "URLSearchParams", "WritableStream",
		"WritableStreamDefaultController", "WritableStreamDefaultWriter", "atob", "btoa", "clearInterval", "clearTimeout",
		"clock", "fetch", "performance", "queueMicrotask", "setInterval", "setTimeout", "structuredClone"} {
		notInContexts[name] = true
	}
}

// contextInitializers leaves out the engine's builtin sets that define nothing
// but such globals.
func contextInitializers() []builtins.BuiltinInitializer {
	return slices.DeleteFunc(builtins.GetStandardInitializers(), func(i builtins.BuiltinInitializer) bool {
		switch i.(type) {
		case *builtins.ReadableStreamInitializer, *builtins.WritableStreamInitializer, *builtins.TransformStreamInitializer,
			*builtins.BlobInitializer, *builtins.FormDataInitializer, *builtins.AbortControllerInitializer, *builtins.FetchInitializer,
			*builtins.ShadowRealmInitializer, *builtins.PerformanceInitializer, *builtins.TextEncoderInitializer,
			*builtins.TextDecoderInitializer, *builtins.WebGlobalsInitializer, *builtins.URLInitializer, *builtins.PaseratiInitializer,
			*builtins.ConsoleInitializer:
			return true
		}
		return false
	})
}

// contextOptions are the options of createContext that change how code runs.
type contextOptions struct {
	afterEvaluate     bool // jobs in a queue of its own, drained at the end of each run
	noStrings, noWasm bool // forbid eval and Function, or compiling WebAssembly
}

// newVMContext makes the realm for sandbox. An undefined sandbox asks for a
// vanilla context (vm.constants.DONT_CONTEXTIFY), whose global object is an
// ordinary one with the builtins as its properties.
func newVMContext(h *vmHost, sandbox vm.Value, opts contextOptions) (*vmContext, error) {
	p := h.p
	vmInst := p.GetVM()
	c := &vmContext{host: h, p: p, sandbox: sandbox,
		noStrings: opts.noStrings, lexical: map[string]bool{}, declared: map[string]bool{}}
	// The new realm copies the slot layout of the main one, which has to be
	// complete: code is compiled against the compiler's. WebAssembly is only a
	// property in the main realm; referring to it gives it a slot.
	if _, err := compileScript(p, "WebAssembly", scriptOrigin{}); err != nil {
		return nil, err
	}
	inMainRealm(vmInst, p.SyncGlobalNamesFromCompiler)
	c.realm = vmInst.CreateRealm()
	err := p.InitializeRealmBuiltins(c.realm, contextInitializers())
	if err != nil {
		return nil, err
	}
	if ctor, ok := c.realm.GetGlobal("ReferenceError"); ok {
		cleanTDZMessages(ctor)
	}
	own := c.realm.GlobalObject
	c.realm.SetGlobal("console", contextConsole(c.realm))
	c.in(func() {
		if errCtor, ok := c.realm.GetGlobal("Error"); ok {
			wasm := buildWebAssembly(vmInst, errCtor)
			if opts.noWasm {
				forbidWasm(vmInst, wasm.AsPlainObject())
			}
			c.realm.SetGlobal("WebAssembly", wasm)
		}
	})
	if opts.noStrings {
		c.forbidStrings()
	}
	names := c.realm.Heap.GetNameToIndex()
	for name, slot := range names {
		if notInContexts[name] {
			c.realm.Heap.Delete(slot)
			own.DeleteOwn(name)
		}
	}

	if opts.afterEvaluate {
		if !h.homed {
			h.homed = true
			homeNatives(vmInst.DefaultRealm())
		}
		// While the realm has nothing but its own functions.
		homeNatives(c.realm)
	}
	switch {
	case sandbox.IsUndefined():
		c.global = own
		c.sandbox = vm.NewValueFromPlainObject(own)
		c.vanilla = true
		c.ownBuiltins()
	case sandbox.Type() == vm.TypeObject:
		c.global = sandbox.AsPlainObject()
	default:
		c.global = vm.NewObject(sandbox).AsPlainObject()
	}
	c.realm.SetGlobal("globalThis", c.sandbox)
	c.realm.FollowGlobalObject(c.global)
	c.attach(c.sandbox)
	if opts.afterEvaluate {
		c.realm.Microtasks = &contextMicrotasks{prt.NewMicrotaskQueue(), vmInst.GetAsyncRuntime()}
	}
	return c, nil
}

// drainOwnJobs runs the jobs in the context's own queue, if it has one.
func (c *vmContext) drainOwnJobs() {
	if c.realm != nil && c.realm.Microtasks != nil {
		c.p.GetVM().DrainMicrotasksOf(c.realm)
	}
}

// homeNatives gives the native functions among realm's globals, and those that
// are static members or methods of its classes, their realm. The engine only
// needs it to tell which queue a job that calls one goes to, and otherwise
// takes them for the current realm's.
func homeNatives(realm *vm.Realm) {
	members := func(o *vm.PlainObject) {
		if o == nil {
			return
		}
		for _, name := range o.OwnPropertyNames() {
			if value, ok := o.GetOwn(name); ok {
				setHomeRealm(value, realm)
			}
		}
	}
	for name := range realm.Heap.GetNameToIndex() {
		value, ok := realm.GetGlobal(name)
		if !ok {
			continue
		}
		setHomeRealm(value, realm)
		if value.Type() != vm.TypeNativeFunctionWithProps {
			continue
		}
		statics := value.AsNativeFunctionWithProps().Properties
		members(statics)
		if statics == nil {
			continue
		}
		if proto, ok := statics.GetOwn("prototype"); ok && proto.Type() == vm.TypeObject {
			members(proto.AsPlainObject())
		}
	}
	members(realm.GlobalObject)
}

// setHomeRealm sets the realm of a native function that has none.
func setHomeRealm(fn vm.Value, realm *vm.Realm) {
	switch fn.Type() {
	case vm.TypeNativeFunction:
		if f := fn.AsNativeFunction(); f.HomeRealm == nil {
			f.HomeRealm = realm
		}
	case vm.TypeNativeFunctionWithProps:
		if f := fn.AsNativeFunctionWithProps(); f.HomeRealm == nil {
			f.HomeRealm = realm
		}
	}
}

// ownBuiltins makes the builtins properties of the global object, with the
// attributes they have in an ordinary program.
func (c *vmContext) ownBuiltins() {
	yes, no := true, false
	for name, slot := range c.realm.Heap.GetNameToIndex() {
		value, ok := c.realm.Heap.Get(slot)
		if !ok || value.Type() == vm.TypeUninitialized {
			continue
		}
		if name == "globalThis" {
			value = c.sandbox
		}
		// NaN, Infinity and undefined are constants.
		variable := &yes
		if name == "NaN" || name == "Infinity" || name == "undefined" {
			variable = &no
		}
		c.global.DeleteOwn(name)
		c.global.DefineOwnProperty(name, value, variable, &no, variable)
	}
}

// contextConsole is the console V8 gives every context: it only talks to an
// attached inspector.
func contextConsole(realm *vm.Realm) vm.Value {
	console := vm.NewObject(realm.ObjectPrototype).AsPlainObject()
	for _, name := range []string{"debug", "error", "info", "log", "warn", "dir", "dirxml", "table", "trace", "group", "groupCollapsed",
		"groupEnd", "clear", "count", "countReset", "assert", "profile", "profileEnd", "time", "timeLog", "timeEnd", "timeStamp"} {
		console.SetOwn(name, vm.NewNativeFunction(0, true, name, func([]vm.Value) (vm.Value, error) { return vm.Undefined, nil }))
	}
	return vm.NewValueFromPlainObject(console)
}

// forbidStrings makes eval and the Function constructor throw.
func (c *vmContext) forbidStrings() {
	vmInst := c.p.GetVM()
	refuse := func() (vm.Value, error) {
		message := "Code generation from strings disallowed for this context"
		if ctor, ok := c.realm.GetGlobal("EvalError"); ok {
			if exc, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(message)}); err == nil {
				return vm.Undefined, &simpleException{exception: exc, message: message}
			}
		}
		return vm.Undefined, vmInst.NewTypeError(message)
	}
	c.realm.SetGlobal("eval", vm.NewNativeFunction(1, false, "eval", func(args []vm.Value) (vm.Value, error) {
		if code := argAt(args, 0); !code.IsString() {
			return code, nil
		}
		return refuse()
	}))
	for _, kind := range []struct {
		name  string
		proto vm.Value
	}{
		{"Function", c.realm.FunctionPrototype},
		{"AsyncFunction", c.realm.AsyncFunctionPrototype},
		{"GeneratorFunction", c.realm.GeneratorFunctionPrototype},
		{"AsyncGeneratorFunction", c.realm.AsyncGeneratorFunctionPrototype},
	} {
		ctor := vm.NewConstructorWithProps(1, true, kind.name, func([]vm.Value) (vm.Value, error) { return refuse() })
		ctor.AsNativeFunctionWithProps().Properties.DefineFixedProperty("prototype", kind.proto)
		var proto *vm.PlainObject
		switch kind.proto.Type() {
		case vm.TypeObject:
			proto = kind.proto.AsPlainObject()
		case vm.TypeNativeFunctionWithProps:
			proto = kind.proto.AsNativeFunctionWithProps().Properties
		}
		if proto != nil {
			yes, no := true, false
			proto.DefineOwnProperty("constructor", ctor, &yes, &no, &yes)
		}
		if kind.name == "Function" {
			c.realm.SetGlobal("Function", ctor)
		}
	}
}

// forbidWasm makes everything in a WebAssembly namespace that compiles throw.
func forbidWasm(vmInst *vm.VM, ns *vm.PlainObject) {
	compileError, _ := ns.GetOwn("CompileError")
	for _, name := range []string{"Module", "compile", "instantiate"} {
		refuse := func([]vm.Value) (vm.Value, error) {
			err := throwWasmError(vmInst, compileError, "WebAssembly."+name+"(): Wasm code generation disallowed by embedder")
			if name == "Module" {
				return vm.Undefined, err
			}
			return vmInst.NewRejectedPromise(vmInst.ExceptionValueFromError(err)), nil
		}
		if name == "Module" {
			ns.SetOwn(name, vm.NewConstructorWithProps(1, false, name, refuse))
		} else {
			ns.SetOwn(name, vm.NewNativeFunction(1, false, name, refuse))
		}
	}
}

// in runs fn with the context's realm current.
func (c *vmContext) in(fn func()) {
	if c.realm == nil {
		inMainRealm(c.p.GetVM(), fn)
		return
	}
	c.p.GetVM().WithRealm(c.realm, fn)
}

// exotic says whether the sandbox cannot be the global object itself. The
// stand-in inherits from it, so reading works by itself. Writing does not: the
// names in a script that the sandbox has get accessors before the script runs
// (linkNames), and new globals are moved to the sandbox after it (settle).
func (c *vmContext) exotic() bool { return c.realm != nil && c.sandbox.Type() != vm.TypeObject }

// settle moves what code created on the stand-in for an exotic sandbox to the
// sandbox itself, leaving links to it. The realm must be current.
func (c *vmContext) settle() error {
	if !c.exotic() {
		return nil
	}
	for _, name := range c.global.OwnPropertyNames() {
		if _, _, _, _, linked := c.global.GetOwnAccessor(name); linked {
			continue
		}
		value, _ := c.global.GetOwn(name)
		c.global.DeleteOwn(name)
		// Looking first is what Node does, and lets a proxy's trap object.
		if _, err := c.reflect("getOwnPropertyDescriptor", vm.NewString(name)); err != nil {
			return err
		}
		if _, err := c.reflect("set", vm.NewString(name), value); err != nil {
			return err
		}
		c.link(name)
	}
	return nil
}

// link makes the property name of an exotic sandbox a global variable.
func (c *vmContext) link(name string) {
	key, yes := vm.NewString(name), true
	get := vm.NewNativeFunction(0, false, name, func([]vm.Value) (vm.Value, error) { return c.reflect("get", key) })
	set := vm.NewNativeFunction(1, false, name, func(args []vm.Value) (vm.Value, error) {
		_, err := c.reflect("set", key, argAt(args, 0))
		return vm.Undefined, err
	})
	c.global.DefineAccessorProperty(name, get, true, set, true, &yes, &yes)
}

// linkNames links the names in the source of a script that an exotic sandbox
// has a property for, and unlinks those it no longer has.
func (c *vmContext) linkNames(source string) error {
	for name := range identifiersIn(source) {
		has, err := c.reflect("has", vm.NewString(name))
		if err != nil {
			return err
		}
		if c.lexical[name] {
			continue
		}
		if has.IsTruthy() {
			c.link(name)
		} else {
			c.global.DeleteOwn(name)
		}
	}
	return nil
}

// reflect calls a function of the main realm's Reflect on the sandbox.
func (c *vmContext) reflect(name string, args ...vm.Value) (vm.Value, error) {
	vmInst := c.p.GetVM()
	object, _ := vmInst.DefaultRealm().GetGlobal("Reflect")
	fn, err := vmInst.GetProperty(object, name)
	if err != nil {
		return vm.Undefined, err
	}
	return vmInst.Call(fn, object, append([]vm.Value{c.sandbox}, args...))
}

// identifiersIn are the words in source that could be identifiers.
func identifiersIn(source string) map[string]bool {
	names := map[string]bool{}
	for _, word := range strings.FieldsFunc(source, func(r rune) bool {
		return r != '$' && r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if !unicode.IsDigit(rune(word[0])) {
			names[word] = true
		}
	}
	return names
}

// prepare is GlobalDeclarationInstantiation for a script about to run in the
// context: it checks its declarations against those of earlier scripts and
// makes its variables and functions properties of the global object. The
// realm must be current.
func (c *vmContext) prepare(s *compiledScript) error {
	vmInst := c.p.GetVM()
	for _, name := range s.lexNames {
		if c.lexical[name] || c.declared[name] {
			return vmInst.NewSyntaxError("Identifier '" + name + "' has already been declared")
		}
	}
	for _, name := range s.varNames {
		if c.lexical[name] {
			return vmInst.NewSyntaxError("Identifier '" + name + "' has already been declared")
		}
	}
	for _, name := range s.lexNames {
		c.lexical[name] = true
	}
	for _, name := range s.varNames {
		c.declared[name] = true
	}
	if c.realm == nil {
		return nil
	}
	if c.exotic() {
		if err := c.linkNames(s.source); err != nil {
			return err
		}
	}
	// As in Node, variables can be deleted from a sandbox.
	yes, deletable := true, !c.vanilla
	for _, name := range s.varNames {
		if !c.global.HasOwn(name) && c.global.IsExtensible() {
			c.global.DefineOwnProperty(name, vm.Undefined, &yes, &yes, &deletable)
		}
	}
	return nil
}
