package host

import (
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/errors"
	"github.com/nooga/paserati/pkg/lexer"
	"github.com/nooga/paserati/pkg/parser"
	"github.com/nooga/paserati/pkg/vm"
)

// The CommonJS loader itself (Module, Module._load, Module._extensions,
// require.cache, require.main, module.children...) lives in JS, in the
// node:module shim (module.go), so that the parts real packages patch -
// Module.prototype.require, Module._resolveFilename, Module._extensions,
// Module.wrap, require.cache deletions - behave as they do in Node. This
// file is its Go half: resolution, reading, compiling a module wrapper,
// loading builtins, and the entry points Go code (main.go, the ESM->CJS
// interop wrapper) uses to reach that loader.

// nativeRequireNames lists every module name `require()`/`require("node:x")`
// should route to a Go-declared native module or JS shim instead of
// treating it as a file path to resolve. driver.Paserati doesn't expose
// a way to ask "what module names are declared", so this is maintained by
// hand: when adding a new declareX(p) module, add its name here too. It is
// also the source for Module.builtinModules and module.isBuiltin.
var nativeRequireNames = map[string]bool{
	"fs": true, "path": true, "os": true, "util": true,
	"assert": true, "url": true, "querystring": true,
	"child_process": true, "readline": true, "tty": true, "process": true, "buffer": true,
	"events": true, "stream": true, "crypto": true,
	"fs/promises": true,
	"module":      true, "worker_threads": true,
	"perf_hooks": true, "string_decoder": true,
	"stream/promises": true, "constants": true,
	"stream/web": true, "stream/consumers": true,
	"diagnostics_channel": true,
	"v8":                  true,
	"vm":                  true,
	"net":                 true,
	"tls":                 true,
	"http":                true,
	"https":               true,
	"async_hooks":         true,
	"console":             true,
	"timers":              true,
	"timers/promises":     true,
	"dns":                 true,
	"zlib":                true,
	"util/types":          true,
	"http2":               true,
	"dgram":               true,
	// Subpath builtins: import always worked for these (they are
	// separately declared modules/shims), require() did not until they
	// were listed here.
	"assert/strict":     true,
	"path/posix":        true,
	"path/win32":        true,
	"dns/promises":      true,
	"readline/promises": true,
}

// schemeOnlyBuiltins can only be required with the node: prefix; the bare
// name is an ordinary package specifier (Node's canBeRequiredWithoutScheme).
var schemeOnlyBuiltins = map[string]bool{}

// registerBuiltinName adds a builtin implemented by a later declareX call.
//
// Every host instance registers again, a worker thread's on its own
// goroutine while other threads read the map; after the first instance
// the name is present, and only a missing name is written.
func registerBuiltinName(name string) {
	if !nativeRequireNames[name] {
		nativeRequireNames[name] = true
	}
}

// registerSchemeOnlyBuiltin adds a builtin reachable only as node:name.
func registerSchemeOnlyBuiltin(name string) {
	if !schemeOnlyBuiltins[name] {
		schemeOnlyBuiltins[name] = true
	}
}

// builtinModulesArray mirrors Module.builtinModules: every name require()
// accepts without the node: scheme, sorted, followed by the scheme-only
// ones with their prefix - the same shape and order as Node's list.
func builtinModulesArray() vm.Value {
	names := make([]string, 0, len(nativeRequireNames))
	for name := range nativeRequireNames {
		names = append(names, name)
	}
	sort.Strings(names)
	var scheme []string
	for name := range schemeOnlyBuiltins {
		scheme = append(scheme, "node:"+name)
	}
	sort.Strings(scheme)
	names = append(names, scheme...)
	vals := make([]vm.Value, len(names))
	for i, n := range names {
		vals[i] = vm.String(n)
	}
	return vm.NewArrayWithArgs(vals)
}

// isBuiltinSpecifier reports whether specifier names a builtin the way
// require() sees it (module.isBuiltin's semantics).
func isBuiltinSpecifier(specifier string) bool {
	if name, ok := strings.CutPrefix(specifier, "node:"); ok {
		return nativeRequireNames[name] || schemeOnlyBuiltins[name]
	}
	return nativeRequireNames[specifier]
}

type cjsLoader struct {
	p     *driver.Paserati
	cache map[string]vm.Value // "native://name" -> builtin exports

	// internals is the object the node:module shim registers (via the
	// noderati-internal-cjs register() native) with the JS-side loader's
	// entry points: runMain, loadForESM, createRequire.
	internals vm.Value
	loading   bool

	flags loaderFlags
	vm    *vmHost
	// refused are the static imports that failed while the entry point was
	// linking.
	refused []refusedImport
	linking bool
	// evalSources is the source of code run without a file, by the name the
	// engine knows it under.
	evalSources map[string]string
	mainURL     string // the entry point, for import.meta.main
	warned      map[string]bool

	// The static import graph seen so far, by engine module key.
	imports       map[string][]importEdge
	topLevelAwait map[string]bool
	importSyntax  map[string]*importSyntax

	// Customization hooks (module_hooks.go).
	importHooks    bool                  // import goes through hookLoad
	loadingNative  bool                  // in requireNative, which hooks have no part in
	loaded         map[string]*esmModule // by URL
	hookConditions []string
	fromTypeScript bool                    // a TypeScript module's import is in the hooks
	hookSources    map[string]hookedSource // CommonJS source by filename
	requires       []string                // the --require modules
}

var cjsLoaders sync.Map // *driver.Paserati -> *cjsLoader

// loaderFor returns p's one CJS loader, shared by RunCJS, the ESM->CJS
// interop wrapper and createRequire, so all of them see one module cache.
func loaderFor(p *driver.Paserati) *cjsLoader {
	if l, ok := cjsLoaders.Load(p); ok {
		return l.(*cjsLoader)
	}
	l, _ := cjsLoaders.LoadOrStore(p, &cjsLoader{p: p, cache: make(map[string]vm.Value),
		flags:       parseLoaderFlags(append(append([]string(nil), NodeOptions...), ExecArgv...)),
		evalSources: make(map[string]string)})
	return l.(*cjsLoader)
}

// StripShebang removes a leading #! line so CJS/JS files can be parsed.
func StripShebang(source string) string {
	if strings.HasPrefix(source, "#!") {
		if i := strings.IndexByte(source, '\n'); i >= 0 {
			return source[i:]
		}
		return ""
	}
	return source
}

// RunCJS executes CommonJS source as the main module (require.main ===
// module) and returns its module.exports.
func RunCJS(p *driver.Paserati, source, filename string) (vm.Value, []errors.PaseratiError) {
	l := loaderFor(p)
	internals, err := l.jsInternals()
	if err != nil {
		return vm.Undefined, []errors.PaseratiError{&errors.RuntimeError{Msg: err.Error()}}
	}
	abs := filename
	if a, err := filepath.Abs(filename); err == nil {
		abs = a
	}
	runMain, _ := l.p.GetVM().GetProperty(internals, "runMain")
	val, err := l.p.GetVM().Call(runMain, vm.Undefined, []vm.Value{vm.NewString(abs), vm.NewString(source)})
	if err != nil {
		return vm.Undefined, []errors.PaseratiError{newModuleThrow(err)}
	}
	return val, nil
}

// PrepareEval sets up the globals node -e/-p code sees (require, module,
// exports, __filename, __dirname) before it runs as a script.
func PrepareEval(p *driver.Paserati, name string) error {
	_, err := loaderFor(p).callInternal("prepareEval", vm.NewString(name))
	return err
}

// jsInternals loads the node:module shim (once) and returns the loader
// entry points it registered.
func (l *cjsLoader) jsInternals() (vm.Value, error) {
	if l.internals.Type() == vm.TypeObject {
		return l.internals, nil
	}
	if l.loading {
		return vm.Undefined, fmt.Errorf("noderati: CJS loader requested while it is still loading")
	}
	l.loading = true
	defer func() { l.loading = false }()
	if _, err := l.requireNative("module"); err != nil {
		return vm.Undefined, err
	}
	if l.internals.Type() != vm.TypeObject {
		return vm.Undefined, fmt.Errorf("noderati: node:module did not register its loader")
	}
	return l.internals, nil
}

func (l *cjsLoader) callInternal(name string, args ...vm.Value) (vm.Value, error) {
	internals, err := l.jsInternals()
	if err != nil {
		return vm.Undefined, err
	}
	fn, err := l.p.GetVM().GetProperty(internals, name)
	if err != nil {
		return vm.Undefined, err
	}
	return l.p.GetVM().Call(fn, vm.Undefined, args)
}

func declareCJSInterop(p *driver.Paserati) {
	l := loaderFor(p)
	vmInst := p.GetVM()
	declareCJSNatives(p, l)
	proc, ok := vmInst.GetGlobal("process")
	if !ok {
		return
	}
	hidden := func(name string, v vm.Value) {
		if err := jsDefineMethod(vmInst, proc, vm.NewString(name), v); err != nil {
			if obj := proc.AsPlainObject(); obj != nil {
				obj.SetOwn(name, v)
			}
		}
	}
	// The ESM wrapper generated for a CommonJS file (cjsESMWrapper) loads
	// it through here, into the same Module._cache require() uses.
	hidden("__noderatiCJSRequire", vm.NewNativeFunction(1, false, "__noderatiCJSRequire", func(args []vm.Value) (vm.Value, error) {
		if len(args) == 0 {
			return vm.Undefined, fmt.Errorf("cjsRequire: missing filename")
		}
		return l.callInternal("loadForESM", args[0])
	}))
	hidden("__noderatiCreateRequire", vm.NewNativeFunction(1, false, "__noderatiCreateRequire", func(args []vm.Value) (vm.Value, error) {
		return l.callInternal("createRequire", argAt(args, 0))
	}))
}

// declareCJSNatives declares noderati-internal-cjs, the Go primitives the
// JS loader in the node:module shim is built on.
func declareCJSNatives(p *driver.Paserati, l *cjsLoader) {
	vmInst := p.GetVM()
	fn := func(name string, arity int, f func(args []vm.Value) (vm.Value, error)) vm.Value {
		return vm.NewNativeFunction(arity, false, name, f)
	}
	str := func(args []vm.Value, i int) string {
		if i < len(args) && args[i].IsString() {
			return args[i].ToString()
		}
		return ""
	}
	p.DeclareModule("noderati-internal-cjs", func(m *driver.ModuleBuilder) {
		m.Const("register", fn("register", 1, func(args []vm.Value) (vm.Value, error) {
			l.internals = argAt(args, 0)
			return vm.Undefined, nil
		}))
		declareHookNatives(m, l)
		m.Const("builtinModules", builtinModulesArray())
		m.Const("isBuiltin", fn("isBuiltin", 1, func(args []vm.Value) (vm.Value, error) {
			return vm.BooleanValue(isBuiltinSpecifier(str(args, 0))), nil
		}))
		// canBeRequiredWithoutScheme: 1, scheme-only: 2, not a builtin: 0.
		m.Const("builtinKind", fn("builtinKind", 1, func(args []vm.Value) (vm.Value, error) {
			name := str(args, 0)
			switch {
			case nativeRequireNames[name]:
				return vm.IntegerValue(1), nil
			case schemeOnlyBuiltins[name]:
				return vm.IntegerValue(2), nil
			}
			return vm.IntegerValue(0), nil
		}))
		m.Const("loadBuiltin", fn("loadBuiltin", 1, func(args []vm.Value) (vm.Value, error) {
			return l.requireNative(str(args, 0))
		}))
		// resolve(request, parentFilename, extensions) -> absolute filename,
		// or "" when nothing matches (the JS side builds Node's
		// MODULE_NOT_FOUND).
		m.Const("resolve", fn("resolve", 3, func(args []vm.Value) (vm.Value, error) {
			from := str(args, 1)
			if from == "" {
				from = filepath.Join(mustCwd(), "[eval]")
			}
			resolved, err := l.resolveCJS(str(args, 0), from, stringItems(argAt(args, 2)))
			if err != nil {
				return vm.Undefined, jsModuleError(vmInst, err)
			}
			return vm.NewString(resolved), nil
		}))
		m.Const("pathToFileHref", fn("pathToFileHref", 1, func(args []vm.Value) (vm.Value, error) {
			return vm.NewString(pathToFileHref(str(args, 0))), nil
		}))
		m.Const("readFile", fn("readFile", 1, func(args []vm.Value) (vm.Value, error) {
			data, err := os.ReadFile(str(args, 0))
			if err != nil {
				return vm.Undefined, simpleNodeError(vmInst, "ENOENT", fmt.Sprintf("ENOENT: no such file or directory, open '%s'", str(args, 0)))
			}
			return vm.NewString(string(data)), nil
		}))
		m.Const("exists", fn("exists", 1, func(args []vm.Value) (vm.Value, error) {
			info, err := os.Stat(str(args, 0))
			return vm.BooleanValue(err == nil && !info.IsDir()), nil
		}))
		// compile(content, filename[, wrappedSource]) -> the module wrapper
		// function. wrappedSource is set when Module.wrap/Module.wrapper was
		// replaced; it is then compiled as given.
		m.Const("compile", fn("compile", 3, func(args []vm.Value) (vm.Value, error) {
			filename := str(args, 1)
			var wrapped, source string
			if len(args) > 2 && args[2].IsString() {
				wrapped = args[2].ToString()
			} else {
				source = patchCJSSource(StripShebang(str(args, 0)), filename)
				if looksLikeESMSource(source) {
					// Inside the wrapper function the engine reports these in
					// its own words, or not at all.
					if token, _ := esmToken(source); token != nil {
						emitWarningSync(vmInst, "Failed to load the ES module: "+filename+`. Make sure to set "type": "module" in `+
							"the nearest package.json file or use the .mjs extension.")
						message := "Unexpected token 'export'"
						if token.Literal == "import" {
							message = "Cannot use import statement outside a module"
						}
						return vm.Undefined, locatedSyntaxError(vmInst, &errors.SyntaxError{Msg: message, Position: errors.Position{
							Line: token.Line, Column: token.Column, StartPos: token.StartPos, EndPos: token.EndPos}},
							source, scriptOrigin{filename: filename}, 0)
					}
				}
				wrapped = cjsWrapper + source + cjsWrapperEnd
			}
			fnVal, errs := l.p.RunScript(wrapped, filename)
			if len(errs) > 0 {
				if mt, ok := errs[0].(vm.ExceptionError); ok {
					return vm.Undefined, mt
				}
				if source == "" {
					return vm.Undefined, locatedSyntaxError(vmInst, errs[0], wrapped, scriptOrigin{filename: filename}, 0)
				}
				return vm.Undefined, cjsSyntaxError(vmInst, errs[0], source, filename)
			}
			stampModulePath(fnVal, filename)
			return fnVal, nil
		}))
		// format(filename, source) -> "module" | "commonjs" | "json" |
		// "addon" | "wasm", Node's format for a file require() loads.
		m.Const("format", fn("format", 2, func(args []vm.Value) (vm.Value, error) {
			format := cjsFormat(str(args, 0), str(args, 1))
			if format == "module" && l.flags.noRequireModule && !strings.HasSuffix(str(args, 0), ".mjs") &&
				packageTypeFor(filepath.Dir(str(args, 0))) != "module" {
				// Syntax detection only serves require(esm).
				format = "commonjs"
			}
			return vm.NewString(format), nil
		}))
		// importNow(url) is import(url), except that the module runs at once.
		m.Const("importNow", fn("importNow", 1, func(args []vm.Value) (vm.Value, error) {
			return l.p.GetVM().ImportNow(str(args, 0), "noderati-shim:module"), nil
		}))
		m.Const("promiseState", fn("promiseState", 1, func(args []vm.Value) (vm.Value, error) {
			p := argAt(args, 0)
			state, value := "fulfilled", p
			if p.Type() == vm.TypePromise {
				po := p.AsPromise()
				switch po.GetState() {
				case vm.PromisePending:
					state, value = "pending", vm.Undefined
				case vm.PromiseRejected:
					state, value = "rejected", po.Result
				default:
					value = po.Result
				}
			}
			return vm.NewArrayWithArgs([]vm.Value{vm.NewString(state), value}), nil
		}))
		m.Const("nodeModulePaths", fn("nodeModulePaths", 1, func(args []vm.Value) (vm.Value, error) {
			from := str(args, 0)
			if from == "" {
				from = "."
			}
			if abs, err := filepath.Abs(from); err == nil {
				from = abs
			}
			return stringArray(nodeModulePaths(from)), nil
		}))
		m.Const("fileURLToPath", fn("fileURLToPath", 1, func(args []vm.Value) (vm.Value, error) {
			s, err := resolveRequireFilename(str(args, 0))
			if err != nil {
				return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_URL", "Invalid URL")
			}
			return vm.NewString(s), nil
		}))
		m.Const("findPackageJSON", fn("findPackageJSON", 2, func(args []vm.Value) (vm.Value, error) {
			if found := findPackageJSONFrom(str(args, 0), args[1].IsTruthy()); found != "" {
				return vm.NewString(found), nil
			}
			return vm.Undefined, nil
		}))
		// syntaxCheck(source): undefined when source parses as a script,
		// else {message, recoverable}; recoverable means the input merely
		// ended early (an open block, call or template), which the REPL
		// answers by reading another line.
		m.Const("syntaxCheck", fn("syntaxCheck", 1, func(args []vm.Value) (vm.Value, error) {
			msg, recoverable, ok := syntaxCheck(str(args, 0))
			if ok {
				return vm.Undefined, nil
			}
			obj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
			obj.SetOwn("message", vm.NewString(msg))
			obj.SetOwn("recoverable", vm.BooleanValue(recoverable))
			return vm.NewValueFromPlainObject(obj), nil
		}))
		// checkRequire(filename, parent, runningCJS, runningESM) throws when
		// require() must not evaluate the ES module at filename.
		m.Const("checkRequire", fn("checkRequire", 4, func(args []vm.Value) (vm.Value, error) {
			err := l.checkRequire(str(args, 0), str(args, 1), stringItems(argAt(args, 2)), stringItems(argAt(args, 3)))
			if err != nil {
				return vm.Undefined, jsModuleError(vmInst, err)
			}
			return vm.Undefined, nil
		}))
		m.Const("requireCycleError", fn("requireCycleError", 2, func(args []vm.Value) (vm.Value, error) {
			return vm.Undefined, jsModuleError(vmInst, requireCycle(
				fmt.Sprintf("Cannot require() ES Module %s in a cycle.", str(args, 0)), str(args, 1)))
		}))
		m.Const("asyncModuleError", fn("asyncModuleError", 2, func(args []vm.Value) (vm.Value, error) {
			return vm.Undefined, jsModuleError(vmInst, asyncModuleError(str(args, 0), str(args, 1)))
		}))
		m.Const("traceRequireModule", fn("traceRequireModule", 0, func(args []vm.Value) (vm.Value, error) {
			return vm.NewString(l.flags.traceRequireModule), nil
		}))
		m.Const("explainESMScope", fn("explainESMScope", 2, func(args []vm.Value) (vm.Value, error) {
			explainESMScope(vmInst, argAt(args, 0), str(args, 1))
			return vm.Undefined, nil
		}))
		m.Const("tmpdir", fn("tmpdir", 0, func(args []vm.Value) (vm.Value, error) {
			return vm.NewString(strings.TrimSuffix(os.TempDir(), string(os.PathSeparator))), nil
		}))
		m.Const("syncBuiltinESMExports", fn("syncBuiltinESMExports", 0, func(args []vm.Value) (vm.Value, error) {
			syncBuiltinESMExports(p)
			return vm.Undefined, nil
		}))
		// stripTypes(code) -> stripped string, or [code, message] when the
		// source uses TypeScript that strip-only mode can't erase.
		m.Const("stripTypes", fn("stripTypes", 1, func(args []vm.Value) (vm.Value, error) {
			out, code, msg := stripTypeScriptTypes(str(args, 0))
			if code != "" {
				return vm.NewArrayWithArgs([]vm.Value{vm.NewString(code), vm.NewString(msg)}), nil
			}
			return vm.NewString(out), nil
		}))
		m.Const("packageRoot", fn("packageRoot", 2, func(args []vm.Value) (vm.Value, error) {
			pkgName, _ := splitPackageSpecifier(str(args, 0))
			dir := findPackageDirFrom(filepath.Dir(str(args, 1)), pkgName)
			if dir == "" {
				return vm.Undefined, nil
			}
			return vm.NewString(dir), nil
		}))
	})
}

func simpleSyntaxError(vmInst *vm.VM, message string) error {
	exception := vm.Undefined
	if ctor, ok := vmInst.GetGlobal("SyntaxError"); ok {
		if v, err := vmInst.Construct(ctor, []vm.Value{vm.NewString(message)}); err == nil {
			exception = v
		}
	}
	return &simpleException{exception: exception, message: message}
}

// stampModulePath marks fn, and every function inside it, as belonging to
// the file it was compiled from. The engine does this for modules but not
// for scripts, whose import() would otherwise resolve against whichever
// module is running when it is called.
func stampModulePath(fn vm.Value, filename string) {
	seen := map[*vm.Chunk]bool{}
	var stamp func(chunk *vm.Chunk)
	stamp = func(chunk *vm.Chunk) {
		if chunk == nil || seen[chunk] {
			return
		}
		seen[chunk] = true
		chunk.ModulePath = filename
		for _, c := range chunk.Constants {
			if c.Type() == vm.TypeFunction {
				stamp(c.AsFunction().Chunk)
			}
		}
	}
	switch fn.Type() {
	case vm.TypeFunction:
		stamp(fn.AsFunction().Chunk)
	case vm.TypeClosure:
		stamp(fn.AsClosure().Fn.Chunk)
	}
}

// stringItems is the elements of a JS array as strings, nil for anything
// else.
func stringItems(v vm.Value) []string {
	if v.Type() != vm.TypeArray {
		return nil
	}
	out := []string{}
	for _, item := range arrayValues(v.AsArray()) {
		out = append(out, item.ToString())
	}
	return out
}

func stringArray(items []string) vm.Value {
	vals := make([]vm.Value, len(items))
	for i, s := range items {
		vals[i] = vm.NewString(s)
	}
	return vm.NewArrayWithArgs(vals)
}

// cjsFormat is the format Node's require() picks for filename: by
// extension, then the nearest package.json "type", then (for an untyped
// .js or extensionless file) syntax detection - a file that only parses as
// an ES module is one.
func cjsFormat(filename, source string) string {
	switch strings.ToLower(filepath.Ext(filename)) {
	case ".mjs", ".mts":
		return "module"
	case ".cjs", ".cts":
		return "commonjs"
	case ".json":
		return "json"
	case ".node":
		return "addon"
	case ".wasm":
		return "wasm"
	case ".js", ".ts", "":
		switch packageTypeFor(filepath.Dir(filename)) {
		case "module":
			return "module"
		case "commonjs":
			return "commonjs"
		}
		if hasESMSyntax(source) {
			return "module"
		}
	}
	return "commonjs"
}

// hasESMSyntax reports whether source can only be an ES module: it has a
// top-level import/export declaration, import.meta or top-level await
// (cheap textual pre-checks, confirmed with a real parse). A declaration
// ahead of a syntax error still counts, so that the error reported is the
// one in the module.
func hasESMSyntax(source string) bool {
	source = StripShebang(source)
	if !looksLikeESMSource(source) {
		return strings.Contains(source, "await") && !looksLikeCJSSource(source) && hasTopLevelAwait(source)
	}
	keyword, valid := esmDeclaration(source)
	return keyword != "" || valid && importMetaRe.MatchString(stripCommentsAndStringsForESMDetection(source))
}

// esmDeclaration is the keyword ("import" or "export") of source's first
// top-level import or export declaration, "" when it has none, and whether
// source parses without errors.
func esmDeclaration(source string) (keyword string, valid bool) {
	token, valid := esmToken(source)
	if token == nil {
		return "", valid
	}
	return token.Literal, valid
}

// esmToken is the token of that keyword.
func esmToken(source string) (token *lexer.Token, valid bool) {
	prog, errs := parser.NewParser(lexer.NewLexer(source)).ParseProgram()
	if prog == nil {
		return nil, false
	}
	for _, stmt := range prog.Statements {
		switch stmt := stmt.(type) {
		case *parser.ImportDeclaration:
			return stmt.Token, len(errs) == 0
		case *parser.ExportNamedDeclaration:
			return stmt.Token, len(errs) == 0
		case *parser.ExportDefaultDeclaration:
			return stmt.Token, len(errs) == 0
		case *parser.ExportAllDeclaration:
			return stmt.Token, len(errs) == 0
		}
	}
	return nil, len(errs) == 0
}

var importMetaRe = regexp.MustCompile(`\bimport\s*\.\s*meta\b`)

// packageTypeFor is the "type" field of the package.json nearest to dir
// (stopping at the first package.json found, as Node does): "module",
// "commonjs" or "" for anything else.
func packageTypeFor(dir string) string {
	pkg, err := packageScope(dir)
	if err != nil || pkg == nil || (pkg.typ != "module" && pkg.typ != "commonjs") {
		return ""
	}
	return pkg.typ
}

// findPackageJSONFrom walks up from start (a file or directory) to the
// nearest package.json. With isDir, start is itself a directory.
func findPackageJSONFrom(start string, isDir bool) string {
	dir := start
	if !isDir {
		dir = filepath.Dir(start)
	}
	for {
		candidate := filepath.Join(dir, "package.json")
		if info, err := os.Stat(candidate); err == nil && !info.IsDir() {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func resolveRequireFilename(filenameOrURL string) (string, error) {
	if strings.HasPrefix(filenameOrURL, "file://") {
		u, err := url.Parse(filenameOrURL)
		if err != nil {
			return "", err
		}
		if u.Scheme != "file" {
			return "", fmt.Errorf("createRequire: filename must be a file URL or path")
		}
		return filepath.FromSlash(u.Path), nil
	}
	return filenameOrURL, nil
}

// nodeModulePaths mirrors Module._nodeModulePaths(from): every ancestor
// directory's "node_modules" subdirectory, closest first, up to the
// filesystem root (a directory already named node_modules isn't doubled).
func nodeModulePaths(from string) []string {
	dir := filepath.Clean(from)
	var paths []string
	for {
		if filepath.Base(dir) != "node_modules" {
			paths = append(paths, filepath.Join(dir, "node_modules"))
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return paths
}

// moduleThrow wraps a real, thrown JS exception that crossed a required
// module's own vm.Call boundary. It's an errors.PaseratiError (so RunCJS
// can return it through its normal []errors.PaseratiError channel, and the
// top-level error display still works), but it also implements
// vm.ExceptionError, carrying the raw exception Value.
type moduleThrow struct {
	*errors.RuntimeError
	exception vm.Value
}

func newModuleThrow(err error) *moduleThrow {
	msg := err.Error()
	exception := vm.Undefined
	if ee, ok := err.(vm.ExceptionError); ok {
		exception = ee.GetExceptionValue()
		msg = exception.Inspect()
	}
	return &moduleThrow{
		RuntimeError: &errors.RuntimeError{Msg: msg},
		exception:    exception,
	}
}

func (e *moduleThrow) GetExceptionValue() vm.Value { return e.exception }

func (l *cjsLoader) requireNative(spec string) (exports vm.Value, err error) {
	inMainRealm(l.p.GetVM(), func() { exports, err = l.loadNative(spec) })
	return exports, err
}

func (l *cjsLoader) loadNative(spec string) (vm.Value, error) {
	if spec == "process" {
		if proc, ok := l.p.GetVM().GetGlobal("process"); ok {
			return proc, nil
		}
	}
	cacheKey := "native://" + spec
	if cached, ok := l.cache[cacheKey]; ok {
		return cached, nil
	}

	nested := l.loadingNative
	l.loadingNative = true
	defer func() { l.loadingNative = nested }()
	loadSpec := spec
	if schemeOnlyBuiltins[spec] {
		loadSpec = "node:" + spec
	}
	rec, err := l.p.LoadModule(loadSpec, ".")
	if err != nil {
		return vm.Undefined, fmt.Errorf("Cannot find module '%s'", spec)
	}
	if rec.GetError() != nil {
		return vm.Undefined, fmt.Errorf("Cannot find module '%s'", spec)
	}

	// LoadModule alone only resolves/parses/compiles - a Go-declared native
	// module's exports are populated directly at declare time, but a
	// text-source module (one of our JS shims) needs actually running.
	// That goes through the engine's own import(), so a shim already
	// evaluated as some ES module's dependency is reused rather than run a
	// second time (which would make require("assert/strict") !==
	// require("assert").strict, two copies of every class, ...).
	if len(rec.GetExportValues()) == 0 {
		ns, err := l.importNamespace(loadSpec)
		if err != nil {
			return vm.Undefined, err
		}
		def, err := l.p.GetVM().GetProperty(ns, "default")
		if err != nil || def.IsUndefined() || def.Type() == vm.TypeNull {
			def = ns
		}
		l.cache[cacheKey] = def
		sweepNativeExportGlobals(l.p.GetVM(), true)
		return def, nil
	}
	vals := rec.GetExportValues()
	var ns vm.Value
	if def, ok := vals["default"]; ok && !def.IsUndefined() && def.Type() != vm.TypeNull {
		ns = def
	} else {
		obj := vm.NewObject(l.p.GetVM().ObjectPrototype).AsPlainObject()
		for name, val := range vals {
			if name == "default" {
				continue
			}
			obj.SetOwn(name, val)
		}
		ns = vm.NewValueFromPlainObject(obj)
	}
	l.cache[cacheKey] = ns
	sweepNativeExportGlobals(l.p.GetVM(), true)
	return ns, nil
}

// importNamespace is a synchronous import(specifier): the promise is already
// settled unless the module graph uses top-level await.
func (l *cjsLoader) importNamespace(specifier string) (ns vm.Value, err error) {
	inMainRealm(l.p.GetVM(), func() { ns, err = l.evaluateNamespace(specifier) })
	return ns, err
}

func (l *cjsLoader) evaluateNamespace(specifier string) (vm.Value, error) {
	vmInst := l.p.GetVM()
	po := vmInst.ImportNow(specifier, "").AsPromise()
	sweepNativeExportGlobals(vmInst, false)
	switch po.GetState() {
	case vm.PromiseFulfilled:
		return po.Result, nil
	case vm.PromiseRejected:
		return vm.Undefined, &simpleException{exception: po.Result, message: po.Result.ToString()}
	}
	return vm.Undefined, fmt.Errorf("noderati: module %s did not finish evaluating synchronously", specifier)
}

// patchCJSSource applies small source transforms for known third-party CJS quirks.
func patchCJSSource(source, filename string) string {
	source = patchCJSClassSelfInstanceOf(source, filename)
	source = patchCJSClassStaticAccess(source, filename)
	source = patchCJSJSDocImports(source)
	return source
}

// patchCJSJSDocImports respells `@import` inside /** */ comments as
// `@Import` (same length, so positions are unchanged). paserati turns a
// JSDoc @import tag into a type-only import declaration, which its Script
// goal check then rejects as "Cannot use import statement outside a
// module" (nooga/paserati#736); eslint's CommonJS sources use the tag
// throughout.
func patchCJSJSDocImports(source string) string {
	if !strings.Contains(source, "@import") {
		return source
	}
	b := []byte(source)
	n := len(b)
	for i := 0; i < n; i++ {
		switch c := b[i]; {
		case c == '"' || c == '\'' || c == '`':
			// Skip a string or (flat) template literal.
			for i++; i < n && b[i] != c; i++ {
				if b[i] == '\\' {
					i++
				} else if b[i] == '\n' && c != '`' {
					break
				}
			}
		case c == '/' && i+1 < n && b[i+1] == '/':
			for i < n && b[i] != '\n' {
				i++
			}
		case c == '/' && i+1 < n && b[i+1] == '*':
			end := strings.Index(source[i+2:], "*/")
			if end < 0 {
				return string(b)
			}
			end += i + 2
			if b[i+2] == '*' {
				for j := i; j+7 <= end; j++ {
					if source[j:j+7] == "@import" {
						b[j+1] = 'I'
					}
				}
			}
			i = end + 1
		}
	}
	return string(b)
}

// patchCJSClassSelfInstanceOf rewrites `instanceof ClassName` self-checks to use
// module.exports — Paserati does not bind hoisted class names inside constructors.
func patchCJSClassSelfInstanceOf(source, filename string) string {
	switch filepath.Base(filename) {
	case "comparator.js":
		source = strings.ReplaceAll(source, "instanceof Comparator", "instanceof module.exports")
	case "range.js":
		source = strings.ReplaceAll(source, "instanceof Range", "instanceof module.exports")
	case "semver.js":
		source = strings.ReplaceAll(source, "instanceof SemVer", "instanceof module.exports")
	}
	return source
}

// patchCJSClassStaticAccess rewrites Class.static inside yaml's Directives
// constructor — Paserati does not bind the class name in that scope.
func patchCJSClassStaticAccess(source, filename string) string {
	if filepath.Base(filename) != "directives.js" {
		return source
	}
	source = strings.ReplaceAll(source, "Directives.defaultYaml =", "__ASSIGN_DIR_YAML__")
	source = strings.ReplaceAll(source, "Directives.defaultTags =", "__ASSIGN_DIR_TAGS__")
	source = strings.ReplaceAll(source, "new Directives(", "new module.exports.Directives(")
	source = strings.ReplaceAll(source, "Directives.defaultYaml", "module.exports.Directives.defaultYaml")
	source = strings.ReplaceAll(source, "Directives.defaultTags", "module.exports.Directives.defaultTags")
	source = strings.ReplaceAll(source, "__ASSIGN_DIR_YAML__", "Directives.defaultYaml =")
	source = strings.ReplaceAll(source, "__ASSIGN_DIR_TAGS__", "Directives.defaultTags =")
	return source
}
