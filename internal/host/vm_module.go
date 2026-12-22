package host

import (
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	perrors "github.com/nooga/paserati/pkg/errors"
	"github.com/nooga/paserati/pkg/lexer"
	"github.com/nooga/paserati/pkg/modules"
	"github.com/nooga/paserati/pkg/parser"
	psource "github.com/nooga/paserati/pkg/source"
	"github.com/nooga/paserati/pkg/vm"
)

// vm_module.go is import() in the code of node:vm, and what is under
// vm.SourceTextModule and vm.SyntheticModule (in vm_modules.js).
//
// A vm module is a module of the engine's own, under a made-up key. Once the
// program has linked it, its source is given to the engine with the keys of
// the linked modules as specifiers, so that the engine links, orders and
// evaluates the graph.
//
// Where host functions have to be called from the code, a string is put into
// the source in their place, which is replaced by the function among the
// constants of the compiled code. The program cannot get at it there, and it
// lives as long as the code does.

const (
	importerMark = "\x01imp" // with its quotes as long as "import"
	guardMark    = "\x01chk"
	evaluateMark = "\x01run"
)

// setConstants replaces the marks in chunk and the functions in it.
func setConstants(chunk *vm.Chunk, marks map[string]vm.Value) {
	forEachChunk(chunk, func(c *vm.Chunk) {
		for i, constant := range c.Constants {
			if constant.IsString() {
				if value, ok := marks[constant.ToString()]; ok {
					c.Constants[i] = value
				}
			}
		}
	})
}

// sourceEdit replaces the bytes from start to end of a source text.
type sourceEdit struct {
	start, end int
	text       string
}

func editSource(source string, edits []sourceEdit) string {
	sort.SliceStable(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
	var b strings.Builder
	at := 0
	for _, e := range edits {
		b.WriteString(source[at:e.start])
		b.WriteString(e.text)
		at = e.end
	}
	return b.String() + source[at:]
}

// importCalls are the edits that make every import() in prog a call of the
// importer.
func importCalls(prog *parser.Program, source string) (edits []sourceEdit) {
	if !strings.Contains(source, "import") {
		return nil
	}
	walkProgram(prog, func(node any) {
		if n, ok := node.(*parser.DynamicImportExpression); ok && strings.HasPrefix(source[n.Token.StartPos:], "import") {
			edits = append(edits, sourceEdit{n.Token.StartPos, n.Token.StartPos + len("import"), `"` + importerMark + `"`})
		}
	})
	return edits
}

// importerFunction is what import() calls when the program resolves it. It
// makes the promise, which belongs to the realm of the import(), and leaves
// settling it to callback(specifier, options, resolve, reject).
func importerFunction(vmInst *vm.VM, callback vm.Value) vm.Value {
	return vm.NewNativeFunction(1, true, "import", func(args []vm.Value) (vm.Value, error) {
		promise, state := vmInst.NewPromiseInCurrentRealm()
		resolve := vm.NewNativeFunction(1, false, "", func(args []vm.Value) (vm.Value, error) {
			vmInst.ResolvePromise(state, argAt(args, 0))
			return vm.Undefined, nil
		})
		reject := vm.NewNativeFunction(1, false, "", func(args []vm.Value) (vm.Value, error) {
			vmInst.RejectPromise(state, argAt(args, 0))
			return vm.Undefined, nil
		})
		_, err := vmInst.Call(callback, vm.Undefined, []vm.Value{argAt(args, 0), argAt(args, 1), resolve, reject})
		return promise, err
	})
}

// --- modules ---

const vmModulePrefix = "noderati-vm-module:"

// vmModule is a parsed module.
type vmModule struct {
	host     *vmHost
	script   *compiledScript
	requests []vmRequest
	edits    []sourceEdit // the calls of import()
	guards   []sourceEdit
	awaits   bool
	// exports are the names it exports itself, and stars the requests it
	// re-exports everything of.
	exports []string
	stars   []int
}

// vmRequest is one thing a module imports, however many times.
type vmRequest struct {
	specifier  string
	attributes map[string]string
	phase      string
	places     []sourceEdit // the specifiers and attributes, to be replaced
}

func (r *vmRequest) key() string {
	parts := []string{r.phase, strconv.Quote(r.specifier)}
	for name, value := range r.attributes {
		parts = append(parts, strconv.Quote(name)+":"+strconv.Quote(value))
	}
	sort.Strings(parts[2:])
	return strings.Join(parts, " ")
}

// vmDefinition is a linked module as the engine gets it.
type vmDefinition struct {
	module *vmModule
	source string
	marks  map[string]vm.Value
	meta   vm.Value // called with import.meta
	names  map[string]string
}

var attributesRe = regexp.MustCompile(`^\s*(with|assert)\s*\{[^}]*\}`)

func parseVMModule(h *vmHost, source string, origin scriptOrigin) (*vmModule, error) {
	s := &compiledScript{p: h.p, source: source, origin: origin}
	m := &vmModule{host: h, script: s}
	file := psource.NewSourceFile(origin.filename, origin.filename, source)
	prog, errs := parser.NewParser(lexer.NewLexerWithSource(file)).ParseProgram()
	if len(errs) > 0 {
		return nil, s.syntaxError(errs[0], source, 0)
	}
	m.awaits = hasTopLevelAwait(source)
	m.edits = importCalls(prog, source)
	m.guards = guardEdits(prog, source)

	index := map[string]int{}
	request := func(specifier *parser.StringLiteral, attributes map[string]string, phase string) int {
		r := vmRequest{specifier: specifier.Value, attributes: attributes, phase: phase}
		i, ok := index[r.key()]
		if !ok {
			i = len(m.requests)
			index[r.key()] = i
			m.requests = append(m.requests, r)
		}
		place := sourceEdit{start: specifier.Token.StartPos, end: specifier.Token.EndPos}
		place.end += len(attributesRe.FindString(source[place.end:]))
		m.requests[i].places = append(m.requests[i].places, place)
		return i
	}
	nameOf := func(e parser.Expression) string {
		switch n := e.(type) {
		case *parser.Identifier:
			return n.Value
		case *parser.StringLiteral:
			return n.Value
		}
		return ""
	}
	for _, stmt := range prog.Statements {
		switch n := stmt.(type) {
		case *parser.ImportDeclaration:
			phase := "evaluation"
			if n.IsSource {
				phase = "source"
			}
			request(n.Source, n.Attributes, phase)
		case *parser.ExportNamedDeclaration:
			if n.Source != nil {
				request(n.Source, n.Attributes, "evaluation")
			}
			for _, spec := range n.Specifiers {
				if named, ok := spec.(*parser.ExportNamedSpecifier); ok {
					m.exports = append(m.exports, nameOf(named.Exported))
				}
			}
			if n.Declaration != nil {
				lex, vars := declaredNames(&parser.Program{Statements: []parser.Statement{n.Declaration}})
				m.exports = append(append(m.exports, lex...), vars...)
			}
		case *parser.ExportDefaultDeclaration:
			m.exports = append(m.exports, "default")
		case *parser.ExportAllDeclaration:
			i := request(n.Source, n.Attributes, "evaluation")
			if n.Exported != nil {
				m.exports = append(m.exports, nameOf(n.Exported))
			} else {
				m.stars = append(m.stars, i)
			}
		}
	}
	return m, nil
}

// define gives the module to the engine under key, linked to targets, the
// keys of the modules its requests stand for.
func (m *vmModule) define(key string, targets []string, guarded bool, importer, meta vm.Value) {
	edits := slices.Clone(m.edits)
	names := map[string]string{}
	for i, r := range m.requests {
		names[targets[i]] = r.specifier
		for _, place := range r.places {
			// Later lines keep their numbers.
			place.text = strconv.Quote(targets[i]) + strings.Repeat("\n", strings.Count(m.script.source[place.start:place.end], "\n"))
			edits = append(edits, place)
		}
	}
	marks := map[string]vm.Value{importerMark: importer}
	if guarded {
		edits = append(edits, m.guards...)
		marks[guardMark] = m.host.guardCheck()
	}
	m.host.modules[key] = &vmDefinition{module: m, source: editSource(m.script.source, edits), marks: marks, meta: meta, names: names}
}

// defineSynthetic gives the engine a module with the exports names, whose
// evaluation calls evaluate with an array of functions that set them.
func (h *vmHost) defineSynthetic(key string, origin scriptOrigin, names []string, evaluate vm.Value) {
	var vars, exports, setters strings.Builder
	for i, name := range names {
		fmt.Fprintf(&vars, "let v%d;", i)
		fmt.Fprintf(&exports, "v%d as %s,", i, jsQuote(name))
		fmt.Fprintf(&setters, "(v)=>{v%d=v},", i)
	}
	h.modules[key] = &vmDefinition{
		module: &vmModule{host: h, script: &compiledScript{p: h.p, origin: origin}},
		source: fmt.Sprintf("%s export {%s}; %q([%s]);", &vars, &exports, evaluateMark, &setters),
		marks:  map[string]vm.Value{evaluateMark: evaluate},
	}
}

// load compiles the defined modules keys and the links between them.
func (h *vmHost) load(keys []string) error {
	var failure error
	for _, key := range keys {
		record, err := h.p.LoadModule(key, ".")
		if err == nil && record != nil {
			err = record.GetError()
		}
		def := h.modules[key]
		if err != nil {
			if failure == nil {
				failure = h.linkError(def, err)
			}
			continue
		}
		if chunk := record.GetCompiledChunk(); chunk != nil {
			setConstants(chunk, def.marks)
			origin := def.module.script.origin
			origin.referrer = key
			relocateChunk(chunk, origin, 1)
			file := psource.NewSourceFile(origin.filename, origin.filename, def.module.script.source)
			forEachChunk(chunk, func(c *vm.Chunk) { c.Source = file })
		}
		// The engine has it now.
		def.source, def.marks, def.module = "", nil, nil
	}
	return failure
}

// linkError is the SyntaxError for a module that does not link.
func (h *vmHost) linkError(def *vmDefinition, err error) error {
	if exc, ok := vm.ImportErrorValue(err); ok {
		return &simpleException{exception: exc, message: err.Error()}
	}
	message := err.Error()
	var syntax perrors.PaseratiError
	if errors.As(err, &syntax) {
		message = syntax.Message()
	}
	for key, specifier := range def.names {
		message = strings.ReplaceAll(message, key, specifier)
	}
	return simpleSyntaxError(h.p.GetVM(), message)
}

// evaluate evaluates a loaded module in the context c and returns the promise
// of its namespace. An error is what stopped it from outside; there may be a
// promise all the same.
func (h *vmHost) evaluate(key string, c *vmContext, guard *runGuard) (promise vm.Value, err error) {
	promise = vm.Undefined
	vmInst := h.p.GetVM()
	c.in(func() {
		h.p.SyncGlobalNamesFromCompiler()
		if err = c.settle(); err != nil {
			return
		}
		if guard != nil {
			defer guard.enter(vmInst.CurrentRealm().Heap)()
		}
		promise = vmInst.ImportModule(key, key)
		if c.afterEvaluate {
			vmInst.DrainMicrotasks()
		}
		if guard != nil {
			err = guard.failure()
		}
		if serr := c.settle(); err == nil {
			err = serr
		}
	})
	return promise, err
}

// vmResolver gives the engine the modules defined here, and refuses import()
// in code of node:vm that has nothing to resolve it.
type vmResolver struct{ h *vmHost }

const (
	noImporter     = "noderati-vm:no-importer"
	noImporterFlag = "noderati-vm:no-flag"
)

func (r *vmResolver) Name() string           { return "NodeVM" }
func (r *vmResolver) Priority() int          { return -1001 }
func (r *vmResolver) ConcurrentSafe() bool   { return true }
func (r *vmResolver) CanResolve(string) bool { return r.h.used }

func (r *vmResolver) Resolve(specifier, fromPath string) (*modules.ResolvedModule, error) {
	return r.ResolveImport(modules.ImportRequest{Specifier: specifier, Referrer: fromPath})
}

func (r *vmResolver) ResolveImport(req modules.ImportRequest) (*modules.ResolvedModule, error) {
	if def, ok := r.h.modules[req.Specifier]; ok {
		return &modules.ResolvedModule{Specifier: req.Specifier, ResolvedPath: req.Specifier,
			Source: io.NopCloser(strings.NewReader(def.source)), Resolver: r.Name()}, nil
	}
	code, message := "", ""
	switch {
	case req.Referrer == noImporterFlag:
		code = "ERR_VM_DYNAMIC_IMPORT_CALLBACK_MISSING_FLAG"
		message = "A dynamic import callback was invoked without --experimental-vm-modules"
	case req.Referrer == noImporter || strings.HasPrefix(req.Referrer, vmModulePrefix):
		code = "ERR_VM_DYNAMIC_IMPORT_CALLBACK_MISSING"
		message = "A dynamic import callback was not specified."
	default:
		return nil, errors.New("not a vm module")
	}
	return nil, loaderFor(r.h.p).refuse(req, &moduleError{ctor: "TypeError", code: code, message: message})
}

// importMeta sets up the import.meta of a vm module, and reports whether
// modulePath is one.
func (h *vmHost) importMeta(modulePath string, meta *vm.DictObject) bool {
	def, ok := h.modules[modulePath]
	if !ok {
		return false
	}
	meta.SetPrototype(vm.Null)
	meta.DeleteOwn("url")
	if def.meta.IsCallable() {
		// The engine's object is not to be had as a value: the program gets
		// another one to fill in.
		filled := vm.NewObject(vm.Null)
		_, _ = h.p.GetVM().Call(def.meta, vm.Undefined, []vm.Value{filled})
		for _, name := range filled.AsPlainObject().OwnPropertyNames() {
			if value, ok := filled.AsPlainObject().GetOwn(name); ok {
				meta.SetOwn(name, value)
			}
		}
	}
	return true
}

// declareVMModules adds the functions behind the module classes to
// noderati-internal-vm.
func declareVMModules(m *driver.ModuleBuilder, h *vmHost, contextOf func(vm.Value) (*vmContext, error)) {
	vmInst := h.p.GetVM()
	native := func(name string, fn func(args []vm.Value) (vm.Value, error)) {
		m.Const(name, vm.NewNativeFunction(0, true, name, fn))
	}
	moduleOf := func(handle vm.Value) *vmModule { return handle.AsPlainObject().InternalSlots().(*vmModule) }
	object := func() *vm.PlainObject { return vm.NewObject(vm.Null).AsPlainObject() }

	// parseModule(source, identifier, line, column) ->
	// { handle, requests: [{ specifier, attributes, phase }], exports, stars, awaits }
	native("parseModule", func(args []vm.Value) (vm.Value, error) {
		h.used = true
		mod, err := parseVMModule(h, args[0].ToString(), scriptOriginOf(args[1:]))
		if err != nil {
			return vm.Undefined, err
		}
		handle, result := object(), object()
		handle.SetInternalSlots(mod)
		var requests, stars []vm.Value
		for _, r := range mod.requests {
			attributes, request := object(), object()
			names := make([]string, 0, len(r.attributes))
			for name := range r.attributes {
				names = append(names, name)
			}
			sort.Strings(names)
			for _, name := range names {
				attributes.SetOwn(name, vm.NewString(r.attributes[name]))
			}
			request.SetOwn("specifier", vm.NewString(r.specifier))
			request.SetOwn("attributes", vm.NewValueFromPlainObject(attributes))
			request.SetOwn("phase", vm.NewString(r.phase))
			requests = append(requests, vm.NewValueFromPlainObject(request))
		}
		for _, i := range mod.stars {
			stars = append(stars, vm.IntegerValue(int32(i)))
		}
		result.SetOwn("handle", vm.NewValueFromPlainObject(handle))
		result.SetOwn("requests", vm.NewArrayWithArgs(requests))
		result.SetOwn("exports", stringArray(mod.exports))
		result.SetOwn("stars", vm.NewArrayWithArgs(stars))
		result.SetOwn("awaits", vm.BooleanValue(mod.awaits))
		return vm.NewValueFromPlainObject(result), nil
	})
	// moduleKey(number, guarded) -> the engine's name for a module
	native("moduleKey", func(args []vm.Value) (vm.Value, error) {
		key := vmModulePrefix + args[0].ToString()
		if argAt(args, 1).IsTruthy() {
			key += "!"
		}
		return vm.NewString(key), nil
	})
	// defineModule(handle, key, targets, guarded, importer, initializeMeta)
	native("defineModule", func(args []vm.Value) (vm.Value, error) {
		importer := argAt(args, 4)
		if importer.IsCallable() {
			importer = importerFunction(vmInst, importer)
		}
		mod := moduleOf(args[0])
		if !importer.IsCallable() {
			// The engine's own import() is then refused by the resolver.
			withoutCalls := *mod
			withoutCalls.edits = nil
			mod = &withoutCalls
		}
		mod.define(args[1].ToString(), stringItems(args[2]), args[3].IsTruthy(), importer, argAt(args, 5))
		return vm.Undefined, nil
	})
	// defineSynthetic(key, identifier, exportNames, evaluate)
	native("defineSynthetic", func(args []vm.Value) (vm.Value, error) {
		h.used = true
		h.defineSynthetic(args[0].ToString(), scriptOrigin{filename: args[1].ToString()}, stringItems(args[2]), args[3])
		return vm.Undefined, nil
	})
	// loadModules(keys)
	native("loadModules", func(args []vm.Value) (vm.Value, error) { return vm.Undefined, h.load(stringItems(args[0])) })
	// decorate(handle, error) words the stack of an error from the module
	native("decorate", func(args []vm.Value) (vm.Value, error) {
		moduleOf(args[0]).script.decorate(&simpleException{exception: args[1]}, false)
		return vm.Undefined, nil
	})
	// evaluateModule(key, context, timeout, breakOnSigint) ->
	// [promise of the namespace, or undefined; the error that stopped it, if any]
	native("evaluateModule", func(args []vm.Value) (vm.Value, error) {
		c, err := contextOf(args[1])
		if err != nil {
			return vm.Undefined, err
		}
		promise, err := h.evaluate(args[0].ToString(), c, guardOf(h, argAt(args, 2), argAt(args, 3)))
		result := []vm.Value{promise}
		if err != nil {
			exc, ok := err.(vm.ExceptionError)
			if !ok {
				return vm.Undefined, err
			}
			result = append(result, exc.GetExceptionValue())
		}
		return vm.NewArrayWithArgs(result), nil
	})
}

// guardOf is the guard for the options timeout and breakOnSigint, if any.
func guardOf(h *vmHost, timeout, breakOnSigint vm.Value) *runGuard {
	if timeout.IsUndefined() && !breakOnSigint.IsTruthy() {
		return nil
	}
	limit := time.Duration(0)
	if !timeout.IsUndefined() {
		limit = time.Duration(timeout.ToFloat()) * time.Millisecond
	}
	return newRunGuard(h, limit, breakOnSigint.IsTruthy())
}
