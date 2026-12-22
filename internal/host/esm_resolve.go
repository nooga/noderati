package host

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"

	whatwg "github.com/nlnwa/whatwg-url/url"
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/modules"
	"github.com/nooga/paserati/pkg/vm"
)

// esm_resolve.go is the ES module loader's host half: it turns a specifier
// into a URL the way Node's ESM_RESOLVE does, decides the format of what the
// URL names, and hands the engine source text for it.
//
// Identity. The engine keeps one module per ResolvedPath, and Node keeps one
// per URL, query and fragment included. A plain file is therefore known by
// its real path (what the rest of the host, and stack traces, expect), and
// anything a path cannot express - a file URL with a query or fragment, a
// data: URL - by the URL itself. moduleURL and modulePathOf convert.
//
// Failures. An ordinary error from a resolver makes the engine try the next
// one and end in its own "no resolver could handle" message, so failures are
// returned as modules.ImportError, with the exception Node would throw.

// ESMResolver resolves every import that is not a builtin: the engine's own
// resolver for native modules and JSShimResolver come before it.
type ESMResolver struct {
	l *cjsLoader
}

func NewESMResolver(p *driver.Paserati) *ESMResolver {
	return &ESMResolver{l: loaderFor(p)}
}

func (r *ESMResolver) Name() string                     { return "NodeESM" }
func (r *ESMResolver) Priority() int                    { return 0 }
func (r *ESMResolver) CanResolve(specifier string) bool { return true }

// ConcurrentSafe keeps the engine from holding its resolver lock during
// Resolve, which can run JS (process.emitWarning) that loads modules.
func (r *ESMResolver) ConcurrentSafe() bool { return true }

func (r *ESMResolver) Resolve(specifier, fromPath string) (*modules.ResolvedModule, error) {
	return r.ResolveImport(modules.ImportRequest{Specifier: specifier, Referrer: fromPath})
}

// ResolveImport implements modules.RequestResolver.
func (r *ESMResolver) ResolveImport(req modules.ImportRequest) (*modules.ResolvedModule, error) {
	if url, ok := strings.CutPrefix(req.Specifier, requiredFacadePrefix); ok {
		return r.l.resolved(r, req, requiredFacade(url), nil)
	}
	mod, err := r.l.loadESM(req)
	return r.l.resolved(r, req, mod, err)
}

// resolved is a resolver's answer to req: the module mod, or if err is not
// nil, the refusal to import it.
func (l *cjsLoader) resolved(r modules.ModuleResolver, req modules.ImportRequest, mod *esmModule, err error) (*modules.ResolvedModule, error) {
	if err == nil {
		err = l.checkNames(mod, req)
	}
	if err != nil {
		return nil, l.refuse(req, err)
	}
	l.recordImport(req, mod.key)
	key, text := mod.key, mod.source
	if mod.json && len(req.Attributes) == 0 && !(strings.HasSuffix(req.Specifier, ".json") && strings.HasSuffix(key, ".json")) {
		// The engine does not know that this is JSON. It is the same module
		// as when imported with the attribute, which the engine calls this.
		if !strings.HasSuffix(key, ".json") {
			key += "\x00json"
		}
		text = "export default JSON.parse(" + jsQuote(text) + ");\n"
	}
	return &modules.ResolvedModule{
		Specifier:    req.Specifier,
		ResolvedPath: key,
		Source:       io.NopCloser(strings.NewReader(text)),
		Resolver:     r.Name(),
	}, nil
}

// refusedImport is an import that failed, for the message about it.
type refusedImport struct {
	thrown    vm.Value
	from      string
	specifier string
}

func (l *cjsLoader) refuse(req modules.ImportRequest, err error) error {
	thrown := vm.Undefined
	if exc, ok := jsModuleError(l.p.GetVM(), err).(vm.ExceptionError); ok {
		thrown = exc.GetExceptionValue()
	}
	if l.linking && !req.Dynamic {
		l.refused = append(l.refused, refusedImport{thrown, req.Referrer, req.Specifier})
	}
	return &modules.ImportError{Thrown: thrown}
}

// checkAttributes is the error for importing url, which has the given
// format, with attributes that do not fit it.
func checkAttributes(url, format string, attributes map[string]string) error {
	refusal := func(code, message string, args ...any) error {
		return &moduleError{ctor: "TypeError", code: "ERR_IMPORT_ATTRIBUTE_" + code, message: fmt.Sprintf(message, args...)}
	}
	for _, key := range slices.Sorted(maps.Keys(attributes)) {
		if value := attributes[key]; key != "type" || value != "json" {
			return refusal("UNSUPPORTED", `Import attribute "%s" with value "%s" is not supported in %s`, key, value, url)
		}
	}
	switch _, typed := attributes["type"]; {
	case typed && format != "json":
		return refusal("TYPE_INCOMPATIBLE", `Module "%s" is not of type "json"`, url)
	case !typed && format == "json":
		return refusal("MISSING", `Module "%s" needs an import attribute of "type: json"`, url)
	}
	return nil
}

// esmModule is a loaded module: its identity and the text to compile.
type esmModule struct {
	key    string
	source string
	json   bool // source is JSON text
	// cjsNames are the names a CommonJS module can be imported by.
	cjsNames []string
}

// moduleError is a loader error in Node's shape: what class, code and
// message the JS error gets, and the extra own properties some carry.
type moduleError struct {
	ctor         string // "Error" when empty
	code         string
	message      string
	url          string
	path         string
	requireStack bool // require() appends its "Require stack"
	thrown       error
}

func (e *moduleError) Error() string { return e.message }

// jsError is err as the exception to throw into JS.
func jsModuleError(vmInst *vm.VM, err error) error {
	me, ok := err.(*moduleError)
	if !ok {
		if _, isJS := err.(vm.ExceptionError); isJS {
			return err
		}
		return simpleNodeError(vmInst, "ERR_INTERNAL_ASSERTION", err.Error())
	}
	name := me.ctor
	if name == "" {
		name = "Error"
	}
	ctor, _ := vmInst.GetGlobal(name)
	exc, cerr := vmInst.Construct(ctor, []vm.Value{vm.NewString(me.message)})
	if cerr != nil {
		return cerr
	}
	obj := exc.AsPlainObject()
	if obj == nil {
		return &simpleException{exception: exc, message: me.message}
	}
	if me.code != "" {
		// Node's internal errors carry the code in the stack's first line only.
		if stack, ok := obj.GetOwn("stack"); ok && stack.IsString() {
			if rest, found := strings.CutPrefix(stack.ToString(), name+": "); found {
				obj.SetOwnNonEnumerable("stack", vm.NewString(name+" ["+me.code+"]: "+rest))
			}
		}
		obj.SetOwn("code", vm.NewString(me.code))
	}
	if me.url != "" {
		obj.SetOwn("url", vm.NewString(me.url))
	}
	if me.path != "" {
		obj.SetOwn("path", vm.NewString(me.path))
	}
	return &simpleException{exception: exc, message: me.message}
}

// --- URLs ---

// pathToFileHref is url.pathToFileURL(path).href for an absolute path.
func pathToFileHref(path string) string {
	escaped := strings.NewReplacer("%", "%25", `\`, "%5C", "\n", "%0A", "\r", "%0D", "\t", "%09", "#", "%23", "?", "%3F").
		Replace(filepath.ToSlash(path))
	u, err := whatwg.Parse("file://" + escaped)
	if err != nil {
		return "file://" + escaped
	}
	return u.Href(false)
}

var urlSchemeRe = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9+.\-]*:`)

// moduleURL is the URL of the module the engine knows as key. Code without
// a file ("[eval]") counts as a file in the working directory, as in Node,
// and so do the host's own modules, which import on behalf of user code.
func moduleURL(key string) string {
	internal := strings.HasPrefix(key, "noderati")
	if !filepath.IsAbs(key) && !internal && urlSchemeRe.MatchString(key) {
		return key
	}
	if key == "" || key == "." || internal {
		return pathToFileHref(mustCwd() + "/")
	}
	if !filepath.IsAbs(key) {
		key = filepath.Join(mustCwd(), key)
	}
	return pathToFileHref(key)
}

// modulePathOf is the file behind a module URL or key, "" when there is none.
func modulePathOf(key string) string {
	if filepath.IsAbs(key) {
		return key
	}
	if !strings.HasPrefix(key, "file:") {
		return ""
	}
	path, err := fileURLStringToPath(key)
	if err != nil {
		return ""
	}
	return path
}

// moduleKey is the engine-side identity of a resolved URL.
func moduleKey(url string) string {
	if strings.HasPrefix(url, "file:") && !strings.ContainsAny(url, "?#") {
		if path, err := fileURLStringToPath(url); err == nil {
			return path
		}
	}
	return url
}

// importerName is how messages name the importing module.
func importerName(fromPath string) string {
	if fromPath == "" || fromPath == "." {
		return ""
	}
	url := moduleURL(fromPath)
	if path := modulePathOf(url); path != "" {
		return path
	}
	return url
}

// --- resolution ---

// loadESM resolves the specifier of req and loads the result.
func (l *cjsLoader) loadESM(req modules.ImportRequest) (*esmModule, error) {
	url, err := l.resolveESM(req.Specifier, moduleURL(req.Referrer), importerName(req.Referrer))
	if err != nil {
		return nil, err
	}
	return l.loadURL(url, req)
}

// resolveESM is the default resolve step: specifier as imported from the
// module at parentURL (which messages call base) to a URL that can be loaded.
func (l *cjsLoader) resolveESM(specifier, parentURL, base string) (string, error) {
	url, err := l.resolveESMURL(specifier, parentURL, base)
	if err != nil {
		return "", l.addCommonJSHint(err, specifier, parentURL)
	}
	if err := checkURLScheme(url); err != nil {
		return "", err
	}
	return url, nil
}

// checkURLScheme is the error for a URL the default load step cannot load.
func checkURLScheme(url string) error {
	switch scheme, _, _ := strings.Cut(url, ":"); scheme {
	case "file", "data", "node":
		return nil
	default:
		supported := "file, data, and node are"
		if scheme == "http" || scheme == "https" {
			supported = "file and data are"
		}
		return &moduleError{code: "ERR_UNSUPPORTED_ESM_URL_SCHEME", message: fmt.Sprintf(
			"Only URLs with a scheme in: %s supported by the default ESM loader. Received protocol '%s:'", supported, scheme)}
	}
}

func isRelativeSpecifier(s string) bool {
	return s == "." || s == ".." || strings.HasPrefix(s, "/") || strings.HasPrefix(s, "./") || strings.HasPrefix(s, "../")
}

// resolveESMURL is ESM_RESOLVE, up to but not including the scheme check.
func (l *cjsLoader) resolveESMURL(specifier, parentURL, base string) (string, error) {
	unsupported := func() error {
		return &moduleError{ctor: "TypeError", code: "ERR_UNSUPPORTED_RESOLVE_REQUEST", message: fmt.Sprintf(
			`Failed to resolve module specifier "%s" from "%s": Invalid relative URL or base scheme is not hierarchical.`, specifier, parentURL)}
	}
	r := l.importResolver(specifier, parentURL, base)
	var target string
	switch {
	case isRelativeSpecifier(specifier):
		u, err := whatwg.ParseRef(parentURL, specifier)
		if err != nil {
			return "", unsupported()
		}
		target = u.Href(false)
	case strings.HasPrefix(specifier, "#") && r.baseDir != "":
		scope, err := packageScope(r.baseDir)
		if err != nil {
			return "", err
		}
		if target, err = r.resolveImports(scope, specifier); err != nil {
			return "", err
		}
	default:
		if u, err := whatwg.Parse(specifier); err == nil {
			target = u.Href(false)
			break
		}
		if isBuiltinSpecifier(specifier) {
			return "node:" + specifier, nil
		}
		if r.baseDir == "" {
			return "", unsupported()
		}
		var err error
		if target, err = l.resolveBareImport(r, specifier, r.baseDir); err != nil {
			return "", err
		}
	}
	if strings.HasPrefix(target, "node:") {
		if !isBuiltinSpecifier(target) {
			return "", &moduleError{code: "ERR_UNKNOWN_BUILTIN_MODULE", message: "No such built-in module: " + target}
		}
		return target, nil
	}
	if !strings.HasPrefix(target, "file:") {
		return target, nil
	}
	if target == l.mainURL {
		// The entry point's path was settled when it was started; it has
		// its own symlink option.
		if info, err := os.Stat(modulePathOf(target)); err == nil && !info.IsDir() {
			return target, nil
		}
	}
	return l.finalizeFileURL(target, base, tsImporter(parentURL), l.flags.preserveSymlinks)
}

// importResolver is a package resolver for an import from parentURL.
func (l *cjsLoader) importResolver(specifier, parentURL, base string) *packageResolver {
	r := &packageResolver{conditions: l.conditions(true), base: base, request: specifier, warn: l.pendingDeprecation()}
	if path := modulePathOf(parentURL); path != "" {
		r.baseDir = filepath.Dir(path)
		if strings.HasSuffix(path, "/") {
			r.baseDir = filepath.Clean(path)
		}
	}
	r.bare = func(s, fromDir string) (string, error) {
		if isBuiltinSpecifier(s) {
			return "node:" + strings.TrimPrefix(s, "node:"), nil
		}
		return l.resolveBareImport(r, s, fromDir)
	}
	return r
}

// resolveBareImport is PACKAGE_RESOLVE.
func (l *cjsLoader) resolveBareImport(r *packageResolver, specifier, fromDir string) (string, error) {
	name, subpath, err := r.parsePackageName(specifier)
	if err != nil {
		return "", err
	}
	// A package may import itself by name, through its own exports.
	self, err := packageScope(fromDir)
	if err != nil {
		return "", err
	}
	if self != nil && self.exports != nil && self.name == name {
		return r.resolveExports(self, subpath)
	}
	dir := findPackageDirFrom(fromDir, name)
	if dir == "" {
		return "", &moduleError{code: "ERR_MODULE_NOT_FOUND", message: fmt.Sprintf("Cannot find package '%s'%s", name, r.importedFrom())}
	}
	pkg, err := readPackageConfig(dir, r.while())
	if err != nil {
		return "", err
	}
	if pkg != nil && pkg.exports != nil {
		return r.resolveExports(pkg, subpath)
	}
	if subpath != "." {
		u, err := whatwg.ParseRef(pathToFileHref(dir+"/"), subpath)
		if err != nil {
			return "", r.invalidSpecifier(specifier, "is not a valid package name")
		}
		return u.Href(false), nil
	}
	return l.resolveLegacyMain(r, dir, pkg)
}

// findPackageDirFrom walks up from dir to the first node_modules directory
// holding a directory called name; "" when there is none.
func findPackageDirFrom(dir, name string) string {
	for {
		candidate := filepath.Join(dir, "node_modules", filepath.FromSlash(name))
		if info, err := os.Stat(candidate); err == nil && info.IsDir() && filepath.Base(dir) != "node_modules" {
			return candidate
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}

// resolveLegacyMain finds the entry point of a package without "exports":
// "main" as given or completed, else index. Only "main" is consulted;
// "module" is a bundler convention Node ignores.
func (l *cjsLoader) resolveLegacyMain(r *packageResolver, dir string, pkg *packageConfig) (string, error) {
	var candidates []string
	main := ""
	if pkg != nil && pkg.main != "" {
		main = pkg.main
		if !filepath.IsAbs(main) {
			main = filepath.Join(dir, filepath.FromSlash(main))
		}
		candidates = append(candidates, main, main+".js", main+".json", main+".node",
			filepath.Join(main, "index.js"), filepath.Join(main, "index.json"), filepath.Join(main, "index.node"))
	}
	for _, name := range []string{"index.js", "index.json", "index.node"} {
		candidates = append(candidates, filepath.Join(dir, name))
	}
	for _, c := range candidates {
		if !isFile(c) {
			continue
		}
		if c != main {
			l.warnLegacyMain(r, dir, pkg, c)
		}
		return pathToFileHref(c), nil
	}
	return "", &moduleError{code: "ERR_MODULE_NOT_FOUND", message: fmt.Sprintf(
		"Cannot find package '%s'%s", filepath.Join(dir, "index.js"), r.importedFrom())}
}

// warnLegacyMain is DEP0151: an ES module reached through a completed main.
func (l *cjsLoader) warnLegacyMain(r *packageResolver, dir string, pkg *packageConfig, found string) {
	if format, err := l.fileFormat(found); err != nil || format != "module" {
		return
	}
	rel, _ := filepath.Rel(dir, found)
	if pkg == nil || pkg.main == "" {
		l.emitWarning("DEP0151", fmt.Sprintf("No \"main\" or \"exports\" field defined in the package.json for %s/ resolving the main entry point \"%s\"%s.\n"+
			"Default \"index\" lookups for the main are deprecated for ES modules.", dir, rel, commaImportedFrom(r)))
		return
	}
	l.emitWarning("DEP0151", fmt.Sprintf("Package %s/ has a \"main\" field set to \"%s\", excluding the full filename and extension to the resolved file at \"%s\"%s.\n"+
		"Automatic extension resolution of the \"main\" field is deprecated for ES modules.", dir, pkg.main, rel, commaImportedFrom(r)))
}

func commaImportedFrom(r *packageResolver) string {
	if from := r.importedFrom(); from != "" {
		return "," + from
	}
	return ""
}

var encodedSeparatorRe = regexp.MustCompile(`(?i)%2F|%5C`)

// finalizeFileURL checks that a file: URL names a loadable file and makes it
// canonical: one URL per real file, with the query and fragment kept.
func (l *cjsLoader) finalizeFileURL(url, base string, complete, preserveSymlinks bool) (string, error) {
	importedFrom := ""
	if base != "" {
		importedFrom = " imported from " + base
	}
	u, err := whatwg.Parse(url)
	if err != nil {
		return "", &moduleError{ctor: "TypeError", code: "ERR_INVALID_URL", message: "Invalid URL"}
	}
	if u.Host() != "" && runtime.GOOS != "windows" {
		return "", &moduleError{ctor: "TypeError", code: "ERR_INVALID_FILE_URL_HOST",
			message: `File URL host must be "localhost" or empty on ` + runtime.GOOS}
	}
	if encodedSeparatorRe.MatchString(u.Pathname()) {
		return "", &moduleError{ctor: "TypeError", code: "ERR_INVALID_MODULE_SPECIFIER", message: fmt.Sprintf(
			"Invalid module \"%s\" must not include encoded \"/\" or \"\\\" characters%s", u.Pathname(), importedFrom)}
	}
	path := percentDecode(u.Pathname())
	info, err := os.Stat(path)
	if (err != nil || info.IsDir()) && complete {
		if found, ferr := completeTSPath(path); ferr == nil {
			path = found
			info, err = os.Stat(path)
		}
	}
	if err != nil {
		return "", &moduleError{code: "ERR_MODULE_NOT_FOUND", url: url,
			message: fmt.Sprintf("Cannot find module '%s'%s", path, importedFrom)}
	}
	if info.IsDir() {
		return "", &moduleError{code: "ERR_UNSUPPORTED_DIR_IMPORT", url: url,
			message: fmt.Sprintf("Directory import '%s' is not supported resolving ES modules%s", path, importedFrom)}
	}
	if !preserveSymlinks {
		if path, err = canonicalPath(path); err != nil {
			return "", err
		}
	}
	return pathToFileHref(path) + u.Search() + u.Hash(), nil
}

// canonicalPath follows every symlink in filename, so that one file is one
// module however it was reached. (A real global npm install has a
// node_modules/node_modules -> node_modules link, through which a cycle of
// requires would otherwise see an ever longer path, and a new module, on
// every turn.)
func canonicalPath(filename string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(filename); err == nil {
		return filepath.Abs(resolved)
	}
	return filepath.Abs(filename)
}

// tsImporter reports whether the importing module is TypeScript, whose
// specifiers noderati completes as bundlers and tsc do; Node has no such
// lookup, and JavaScript importers get none.
func tsImporter(parentURL string) bool {
	switch strings.ToLower(filepath.Ext(modulePathOf(parentURL))) {
	case ".ts", ".tsx", ".mts", ".cts":
		return true
	}
	return false
}

func completeTSPath(target string) (string, error) {
	candidates := []string{
		target + ".js", target + ".mjs", target + ".cjs", target + ".ts", target + ".tsx", target + ".json",
		filepath.Join(target, "index.js"), filepath.Join(target, "index.mjs"),
		filepath.Join(target, "index.cjs"), filepath.Join(target, "index.ts"),
	}
	if stem, ok := strings.CutSuffix(target, ".js"); ok {
		candidates = append(candidates, stem+".ts", stem+".tsx")
	}
	for _, c := range candidates {
		if isFile(c) {
			return c, nil
		}
	}
	return "", fmt.Errorf("module not found: %s", target)
}

// addCommonJSHint is Node's "Did you mean to import": the specifier that
// would have worked, when require() finds what import did not.
func (l *cjsLoader) addCommonJSHint(err error, specifier, parentURL string) error {
	me, ok := err.(*moduleError)
	if !ok || (me.code != "ERR_MODULE_NOT_FOUND" && me.code != "ERR_UNSUPPORTED_DIR_IMPORT") {
		return err
	}
	parent := modulePathOf(parentURL)
	if parent == "" || isBuiltinSpecifier(specifier) {
		return err
	}
	request := specifier
	if strings.HasPrefix(request, "file:") {
		return err
	}
	found, ferr := l.resolveCJS(request, parent, nil)
	if ferr != nil || found == "" {
		return err
	}
	encode := func(p string) string { return strings.TrimPrefix(pathToFileHref("/"+filepath.ToSlash(p)), "file:///") }
	var hint string
	parentDir, _ := canonicalPath(filepath.Dir(parent))
	switch {
	case strings.HasPrefix(specifier, "/"):
		hint = "/" + encode(strings.TrimPrefix(found, "/"))
	case isRelativeSpecifier(specifier):
		rel, rerr := filepath.Rel(parentDir, found)
		if rerr != nil {
			return err
		}
		up := ""
		for strings.HasPrefix(rel, "../") {
			up, rel = up+"../", rel[len("../"):]
		}
		if up == "" {
			up = "./"
		}
		hint = up + encode(rel)
	default:
		name, _ := splitPackageSpecifier(specifier)
		if i := strings.LastIndex(found, "/node_modules/"+name+"/"); i >= 0 {
			hint = encode(found[i+len("/node_modules/"):])
		} else if rel, rerr := filepath.Rel(parentDir, found); rerr == nil {
			// A lone file in node_modules has no package specifier.
			if hint = encode(rel); !strings.HasPrefix(hint, "../") {
				hint = "./" + hint
			}
		}
	}
	if hint == "" {
		return err
	}
	withHint := *me
	quoted, _ := json.Marshal(hint)
	withHint.message += "\nDid you mean to import " + string(quoted) + "?"
	return &withHint
}

func splitPackageSpecifier(specifier string) (pkgName, subpath string) {
	n := 2
	if strings.HasPrefix(specifier, "@") {
		n = 3
	}
	parts := strings.SplitN(specifier, "/", n)
	if len(parts) == n {
		return strings.Join(parts[:n-1], "/"), parts[n-1]
	}
	return specifier, ""
}

// --- loading ---

var dataURLRe = regexp.MustCompile(`^data:([^/,;]+/[^;,]+)(?:[^,]*?)(;base64)?,`)

// loadURL loads a resolved URL, as asked for by req.
func (l *cjsLoader) loadURL(url string, req modules.ImportRequest) (*esmModule, error) {
	if strings.HasPrefix(url, "node:") {
		if err := checkAttributes(url, "builtin", req.Attributes); err != nil {
			return nil, err
		}
		return &esmModule{key: "noderati-builtin:" + url,
			source: "export * from " + strconv.Quote(url) + "; export { default } from " + strconv.Quote(url) + ";"}, nil
	}
	format, source, err := l.readURL(url)
	if err != nil {
		return nil, err
	}
	// Bundlers let TypeScript import JSON as it is, and so does noderati.
	if format != "json" || len(req.Attributes) > 0 || !tsImporter(moduleURL(req.Referrer)) {
		if err := checkAttributes(url, format, req.Attributes); err != nil {
			return nil, err
		}
	}
	mod, err := l.moduleFrom(url, format, source)
	if err == nil {
		l.rememberModule(url, req.Attributes["type"], mod)
	}
	return mod, err
}

// readURL is the default load step: the format and source text of a URL.
func (l *cjsLoader) readURL(url string) (format, source string, err error) {
	if strings.HasPrefix(url, "data:") {
		return readDataURL(url)
	}
	path := modulePathOf(url)
	if format, err = l.fileFormat(path); err != nil {
		return "", "", err
	}
	source, err = readModuleFile(path)
	return format, source, err
}

func readModuleFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", &moduleError{code: "ENOENT", path: path, message: fmt.Sprintf("ENOENT: no such file or directory, open '%s'", path)}
	}
	return string(data), nil
}

func readDataURL(url string) (format, source string, err error) {
	content, _, _ := strings.Cut(url, "#")
	m := dataURLRe.FindStringSubmatchIndex(content)
	mime := ""
	if m != nil {
		mime = content[m[2]:m[3]]
	}
	switch mime {
	case "text/javascript":
		format = "module"
	case "application/json":
		format = "json"
	case "application/wasm":
		format = "wasm"
	default:
		if mime == "" {
			mime = "undefined"
		}
		return "", "", unknownFormat(mime, url)
	}
	source = percentDecode(content[m[1]:])
	if m[4] >= 0 {
		clean := strings.TrimRight(strings.Join(strings.Fields(source), ""), "=")
		raw, derr := base64.RawStdEncoding.DecodeString(clean)
		if derr != nil {
			raw, _ = base64.RawURLEncoding.DecodeString(clean)
		}
		source = string(raw)
	}
	return format, source, nil
}

func unknownFormat(format, url string) error {
	return &moduleError{ctor: "RangeError", code: "ERR_UNKNOWN_MODULE_FORMAT",
		message: fmt.Sprintf("Unknown module format: %s for URL %s", format, url)}
}

// fileFormat is the format import gives a file: like cjsFormat, but an
// unknown extension is an error instead of CommonJS.
func (l *cjsLoader) fileFormat(path string) (string, error) {
	switch ext := strings.ToLower(filepath.Ext(path)); ext {
	case ".js", "":
		if packageTypeFor(filepath.Dir(path)) == "" {
			data, err := os.ReadFile(path)
			if err != nil {
				return "commonjs", nil
			}
			return cjsFormat(path, string(data)), nil
		}
		return cjsFormat(path, ""), nil
	case ".mjs", ".cjs", ".json", ".wasm", ".mts", ".cts":
		return cjsFormat(path, ""), nil
	case ".ts", ".tsx", ".jsx":
		return "module", nil
	default:
		return "", &moduleError{ctor: "TypeError", code: "ERR_UNKNOWN_FILE_EXTENSION",
			message: fmt.Sprintf(`Unknown file extension "%s" for %s`, filepath.Ext(path), path)}
	}
}

// moduleFrom builds the engine-side module for a loaded URL.
func (l *cjsLoader) moduleFrom(url, format, source string) (*esmModule, error) {
	key := moduleKey(url)
	switch format {
	case "module":
		return &esmModule{key: key, source: strings.TrimPrefix(StripShebang(source), "\ufeff")}, nil
	case "json":
		// The engine parses the source of a JSON module itself.
		source = strings.TrimPrefix(source, "\ufeff")
		if err := l.checkJSON(url, source); err != nil {
			return nil, err
		}
		return &esmModule{key: key, source: source, json: true}, nil
	case "commonjs":
		path := cjsFilename(url)
		names := l.cjsExportNames(path, patchCJSSource(StripShebang(source), path))
		return &esmModule{key: key, source: cjsESMWrapper(path, names), cjsNames: append(names, "default", "module.exports")}, nil
	}
	return nil, unknownFormat(format, url)
}

// checkJSON is the SyntaxError for text that is not JSON.
func (l *cjsLoader) checkJSON(url, text string) error {
	if json.Valid([]byte(text)) {
		return nil
	}
	name := url
	if path := modulePathOf(url); path != "" {
		name = path
	}
	message := "Unexpected token in JSON"
	vmInst := l.p.GetVM()
	inMainRealm(vmInst, func() {
		object, _ := vmInst.GetGlobal("JSON")
		parse, _ := vmInst.GetProperty(object, "parse")
		_, err := vmInst.Call(parse, object, []vm.Value{vm.NewString(text)})
		if exc, ok := err.(vm.ExceptionError); ok {
			if m, err := vmInst.GetProperty(exc.GetExceptionValue(), "message"); err == nil {
				message = m.ToString()
			}
		}
	})
	return &moduleError{ctor: "SyntaxError", message: name + ": " + message}
}

// --- per-host options ---

// loaderFlags are the command line options the loader obeys.
type loaderFlags struct {
	noAddons             bool
	noRequireModule      bool
	preserveSymlinks     bool
	preserveSymlinksMain bool
	pendingDeprecation   bool
	importMetaResolve    bool // import.meta.resolve takes a parent URL
	traceRequireModule   string
}

// NodeOptions are the options from the NODE_OPTIONS environment variable;
// they act like ExecArgv but do not show up in process.execArgv.
var NodeOptions []string

func parseLoaderFlags(args []string) loaderFlags {
	f := loaderFlags{pendingDeprecation: os.Getenv("NODE_PENDING_DEPRECATION") == "1",
		preserveSymlinks:     os.Getenv("NODE_PRESERVE_SYMLINKS") == "1",
		preserveSymlinksMain: os.Getenv("NODE_PRESERVE_SYMLINKS_MAIN") == "1"}
	// The permission model turns addons off unless they are allowed.
	f.noAddons = slices.Contains(args, "--permission") && !slices.Contains(args, "--allow-addons")
	for _, a := range args {
		if mode, ok := strings.CutPrefix(a, "--trace-require-module="); ok {
			f.traceRequireModule = mode
		}
		switch a {
		case "--trace-require-module":
			f.traceRequireModule = "all"
		case "--no-addons":
			f.noAddons = true
		case "--no-experimental-require-module", "--no-require-module":
			f.noRequireModule = true
		case "--experimental-require-module", "--require-module":
			f.noRequireModule = false
		case "--preserve-symlinks":
			f.preserveSymlinks = true
		case "--preserve-symlinks-main":
			f.preserveSymlinksMain = true
		case "--pending-deprecation":
			f.pendingDeprecation = true
		case "--experimental-import-meta-resolve":
			f.importMetaResolve = true
		}
	}
	return f
}

// UserConditions are extra export conditions from --conditions/-C on the
// command line (real Node adds them to every resolution).
var UserConditions []string

// conditionNames is the active condition list in Node's order.
func (l *cjsLoader) conditionNames(isImport bool) []string {
	if l.hookConditions != nil {
		return l.hookConditions
	}
	names := []string{"require", "node"}
	if isImport {
		names = []string{"node", "import"}
	}
	if !l.flags.noAddons {
		names = append(names, "node-addons")
	}
	if !l.flags.noRequireModule {
		names = append(names, "module-sync")
	}
	return append(names, UserConditions...)
}

func (l *cjsLoader) conditions(isImport bool) map[string]bool {
	set := map[string]bool{}
	for _, name := range l.conditionNames(isImport) {
		set[name] = true
	}
	return set
}

// emitWarning is process.emitWarning(message, "DeprecationWarning", code).
func (l *cjsLoader) emitWarning(code, message string) {
	vmInst := l.p.GetVM()
	proc, ok := vmInst.GetGlobal("process")
	if !ok {
		return
	}
	if fn, err := vmInst.GetProperty(proc, "emitWarning"); err == nil && fn.IsCallable() {
		_, _ = vmInst.Call(fn, proc, []vm.Value{vm.NewString(message), vm.NewString("DeprecationWarning"), vm.NewString(code)})
	}
}

// pendingDeprecation returns the reporter for deprecations Node only shows
// under --pending-deprecation, nil without it. DEP0155 is reported once per
// package and pattern.
func (l *cjsLoader) pendingDeprecation() func(code, message string) {
	if !l.flags.pendingDeprecation {
		return nil
	}
	return func(code, message string) {
		if code == "DEP0155" {
			mapping, _, _ := strings.Cut(message, " imported from ")
			if l.warned[mapping] {
				return
			}
			if l.warned == nil {
				l.warned = map[string]bool{}
			}
			l.warned[mapping] = true
		}
		l.emitWarning(code, message)
	}
}
