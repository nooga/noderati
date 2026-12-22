package host

import (
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/nooga/paserati/pkg/modules"
	"github.com/nooga/paserati/pkg/vm"
)

// require_esm.go is what require() of an ES module has to know about the
// module's graph before evaluating it: whether anything in it awaits at the
// top level, and whether it leads back to a module that is still being
// evaluated. Both are errors in Node, reported before any code runs.
//
// The graph comes from the resolver, which sees every static import once
// and records it as an edge.

// importEdge is one import: the specifier as written and the engine key of
// the module it resolved to.
type importEdge struct {
	specifier string
	to        string
	dynamic   bool // import()
}

func (l *cjsLoader) recordImport(req modules.ImportRequest, to string) {
	if l.imports == nil {
		l.imports = map[string][]importEdge{}
	}
	l.imports[req.Referrer] = append(l.imports[req.Referrer], importEdge{req.Specifier, to, req.Dynamic})
	if _, known := l.imports[to]; !known {
		l.imports[to] = nil
	}
}

// isStatic says whether the module from is evaluated after the target of e:
// not when it is imported by import(), or only for its types.
func (l *cjsLoader) isStatic(from string, e importEdge) bool {
	if e.dynamic {
		return false
	}
	if strings.HasPrefix(from, requiredFacadePrefix) {
		return true
	}
	_, ok := l.staticImports(from).names[e.specifier]
	return ok
}

// importersOf is every known module that statically imports one of targets,
// through any number of ES modules.
func (l *cjsLoader) importersOf(targets map[string]bool) map[string]bool {
	type importer struct {
		from string
		edge importEdge
	}
	importers := map[string][]importer{}
	for from, edges := range l.imports {
		for _, e := range edges {
			importers[e.to] = append(importers[e.to], importer{from, e})
		}
	}
	found := map[string]bool{}
	var queue []string
	for t := range targets {
		queue = append(queue, t)
	}
	for len(queue) > 0 {
		to := queue[0]
		queue = queue[1:]
		for _, im := range importers[to] {
			if !found[im.from] && !targets[im.from] && l.isStatic(im.from, im.edge) {
				found[im.from] = true
				queue = append(queue, im.from)
			}
		}
	}
	return found
}

// checkRequire loads the graph of the ES module in filename without
// evaluating it and returns the error require() of it from parent has to
// throw, if any. running are the CommonJS modules being evaluated, and
// runningESM the ES modules known to be.
//
// An ES module that imports a running module, at any depth, is itself
// waiting for it: so a module known before this load that reaches one is
// being evaluated right now, and one seen for the first time is not.
func (l *cjsLoader) checkRequire(filename, parent string, running, runningESM []string) error {
	if l.flags.noRequireModule {
		return requireDisabledError(filename, parent)
	}
	targets, awaited := map[string]bool{}, map[string]bool{}
	for _, f := range running {
		targets[f], awaited[f] = true, true
	}
	for _, f := range runningESM {
		awaited[f] = true
	}
	evaluating := l.importersOf(awaited)
	for _, f := range runningESM {
		evaluating[f] = true
	}
	if evaluating[filename] {
		return requireCycle(fmt.Sprintf("Cannot require() ES Module %s in a cycle.", filename), parent)
	}
	if _, err := l.p.LoadModule(pathToFileHref(filename), "."); err != nil {
		return nil // import() reports it
	}
	seen := map[string]bool{}
	var walk func(key string) error
	walk = func(key string) error {
		if seen[key] {
			return nil
		}
		seen[key] = true
		for _, e := range l.imports[key] {
			if !l.isStatic(key, e) {
				continue
			}
			if targets[e.to] {
				return requireCycle(fmt.Sprintf("Cannot import CommonJS Module %s in a cycle.", e.specifier), key)
			}
			if evaluating[e.to] {
				return requireCycle(fmt.Sprintf("Cannot import Module %s in a cycle.", e.specifier), key)
			}
			if err := walk(e.to); err != nil {
				return err
			}
		}
		return nil
	}
	if err := walk(filename); err != nil {
		return err
	}
	for key := range seen {
		if l.awaitsAtTopLevel(key) {
			return asyncModuleError(filename, parent)
		}
	}
	return nil
}

func requireCycle(what, from string) error {
	if from != "" {
		what += fmt.Sprintf(" (from %s)", from)
	}
	return &moduleError{code: "ERR_REQUIRE_CYCLE_MODULE", message: what +
		" A cycle involving require(esm) is not allowed to maintain invariants mandated by the ECMAScript specification." +
		" Try making at least part of the dependency in the graph lazily loaded."}
}

func (l *cjsLoader) awaitsAtTopLevel(key string) bool {
	if known, ok := l.topLevelAwait[key]; ok {
		return known
	}
	path := modulePathOf(moduleURL(key))
	if path == "" {
		return false
	}
	awaits := false
	if data, err := os.ReadFile(path); err == nil && strings.Contains(string(data), "await") {
		if format, err := l.fileFormat(path); err == nil && format == "module" {
			awaits = hasTopLevelAwait(StripShebang(string(data)))
		}
	}
	if l.topLevelAwait == nil {
		l.topLevelAwait = map[string]bool{}
	}
	l.topLevelAwait[key] = awaits
	return awaits
}

func asyncModuleError(filename, parent string) error {
	msg := "require() cannot be used on an ESM graph with top-level await. Use import() instead." +
		" To see where the top-level await comes from, use --experimental-print-required-tla."
	if parent != "" {
		msg += "\n  From " + parent + " "
	}
	msg += "\n  Requiring " + filename + " "
	return &moduleError{code: "ERR_REQUIRE_ASYNC_MODULE", message: msg}
}

// requireDisabledError is ERR_REQUIRE_ESM, for --no-require-module.
func requireDisabledError(filename, parent string) error {
	msg := "require() of ES Module " + filename
	if parent != "" {
		msg += " from " + parent
	}
	msg += " not supported."
	base := filename[strings.LastIndexByte(filename, '/')+1:]
	if strings.HasSuffix(filename, ".mjs") {
		msg += "\nInstead change the require of " + filename + " to a dynamic import() which is available in all CommonJS modules."
		return &moduleError{code: "ERR_REQUIRE_ESM", message: msg}
	}
	if data, err := os.ReadFile(filename); err == nil && hasESMSyntax(string(data)) {
		msg += fmt.Sprintf("\nInstead change the require of %s in %s to a dynamic import() which is available in all CommonJS modules.", base, parent)
		return &moduleError{code: "ERR_REQUIRE_ESM", message: msg}
	}
	pjson := ""
	if scope, err := packageScope(filename[:len(filename)-len(base)-1]); err == nil && scope != nil {
		pjson = scope.path
	}
	msg += fmt.Sprintf("\n%s is treated as an ES module file as it is a .js file whose nearest parent package.json contains "+
		"\"type\": \"module\" which declares all .js files in that package scope as ES modules.\n"+
		"Instead either rename %s to end in .cjs, change the requiring code to use dynamic import() which is available in all"+
		" CommonJS modules, or change \"type\": \"module\" to \"type\": \"commonjs\" in %s to treat all .js files as CommonJS"+
		" (using .mjs for all ES modules instead).\n", base, base, pjson)
	return &moduleError{code: "ERR_REQUIRE_ESM", message: msg}
}

// requiredFacade is the module require() returns the namespace of when an
// ES module has a default export: the same bindings plus __esModule, so
// that transpiled importers find the default.
const requiredFacadePrefix = "noderati-required:"

func requiredFacade(url string) *esmModule {
	quoted := fmt.Sprintf("%q", url)
	return &esmModule{key: requiredFacadePrefix + url,
		source: "export * from " + quoted + ";\nexport { default } from " + quoted + ";\nexport const __esModule = true;\n"}
}

var esmScopeRe = regexp.MustCompile(`^(require|exports|module|__filename|__dirname) is not defined$`)

// explainESMScope rewrites the ReferenceError for a CommonJS variable used
// in the ES module at filename into Node's, which says why it is missing.
func explainESMScope(vmInst *vm.VM, thrown vm.Value, filename string) {
	if !thrown.IsObject() || thrown.AsPlainObject() == nil {
		return
	}
	if name, err := vmInst.GetProperty(thrown, "name"); err != nil || !name.IsString() || name.ToString() != "ReferenceError" {
		return
	}
	message, err := vmInst.GetProperty(thrown, "message")
	if err != nil || !message.IsString() {
		return
	}
	m := esmScopeRe.FindStringSubmatch(message.ToString())
	if m == nil {
		return
	}
	text := message.ToString() + " in ES module scope"
	if m[1] == "require" {
		text += ", you can use import instead"
	}
	if strings.HasSuffix(filename, ".js") {
		if scope, err := packageScope(filename[:strings.LastIndexByte(filename, '/')]); err == nil && scope != nil && scope.typ == "module" {
			text += fmt.Sprintf("\nThis file is being treated as an ES module because it has a '.js' file extension and '%s' contains"+
				" \"type\": \"module\". To treat it as a CommonJS script, rename it to use the '.cjs' file extension.", scope.path)
		}
	}
	obj := thrown.AsPlainObject()
	obj.SetOwnNonEnumerable("message", vm.NewString(text))
	if stack, ok := obj.GetOwn("stack"); ok && stack.IsString() {
		obj.SetOwnNonEnumerable("stack", vm.NewString(strings.Replace(stack.ToString(), message.ToString(), text, 1)))
	}
}
