package host

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// cjs_resolve.go is require()'s resolution: Node's documented
// "require(X) from module at path Y" algorithm. Packages with "exports" or
// "imports" go through package_resolve.go, as import's do.

var defaultRequireExtensions = []string{".js", ".json", ".node"}

// resolveCJS resolves request as required from the file fromFile. It returns
// "" when nothing matches, for the caller to report in its own way, and an
// error for the failures that have a code of their own. extensions are the
// ones Module._extensions has, nil for Node's defaults.
func (l *cjsLoader) resolveCJS(request, fromFile string, extensions []string) (string, error) {
	if extensions == nil {
		extensions = defaultRequireExtensions
	}
	r := &packageResolver{conditions: l.conditions(false), base: fromFile, request: request,
		baseDir: filepath.Dir(fromFile), warn: l.pendingDeprecation()}
	r.bare = func(s, fromDir string) (string, error) {
		if isBuiltinSpecifier(s) {
			return "node:" + strings.TrimPrefix(s, "node:"), nil
		}
		return l.resolveBareImport(r, s, fromDir)
	}

	if isRelativeSpecifier(request) || filepath.IsAbs(request) {
		target := request
		if !filepath.IsAbs(target) {
			target = filepath.Join(r.baseDir, target)
		}
		slash := strings.HasSuffix(request, "/") || strings.HasSuffix(request, "/.") || strings.HasSuffix(request, "/..") ||
			request == "." || request == ".."
		return l.resolveCJSPath(target, request, slash, extensions)
	}

	scope, err := packageScope(r.baseDir)
	if err != nil {
		return "", err
	}
	// "#name" is only special in a package with an imports map: there are
	// real packages called #something.
	if strings.HasPrefix(request, "#") && scope != nil && scope.imports != nil {
		url, err := r.resolveImports(scope, request)
		if err != nil {
			return "", asRequireMiss(err)
		}
		return l.finalizeRequireURL(url, r)
	}
	name, sub := splitPackageSpecifier(request)
	if scope != nil && scope.exports != nil && scope.name == name {
		return l.resolveRequireExports(scope, sub, r)
	}
	// Every node_modules from here up is tried: a package that is present
	// but has no such file does not end the search, as it would for import.
	for _, dir := range nodeModulePaths(r.baseDir) {
		if info, err := os.Stat(dir); err != nil || !info.IsDir() {
			continue
		}
		pkgDir := filepath.Join(dir, filepath.FromSlash(name))
		pkg, err := readPackageConfig(pkgDir, "")
		if err != nil {
			return "", err
		}
		if pkg != nil && pkg.exports != nil {
			return l.resolveRequireExports(pkg, sub, r)
		}
		found, err := l.resolveCJSPath(filepath.Join(dir, filepath.FromSlash(request)), request, strings.HasSuffix(request, "/"), extensions)
		if err != nil || found != "" {
			return found, err
		}
	}
	return "", nil
}

func (l *cjsLoader) resolveRequireExports(pkg *packageConfig, sub string, r *packageResolver) (string, error) {
	key := "."
	if len(r.request) > len(pkg.name) && sub != "" {
		key = "./" + sub
	} else if strings.HasSuffix(r.request, "/") {
		key = "./"
	}
	url, err := r.resolveExports(pkg, key)
	if err != nil {
		return "", err
	}
	return l.finalizeRequireURL(url, r)
}

// finalizeRequireURL is the file an exports or imports target names, which
// has to exist exactly as written.
func (l *cjsLoader) finalizeRequireURL(url string, r *packageResolver) (string, error) {
	if strings.HasPrefix(url, "node:") {
		return url, nil
	}
	resolved, err := l.finalizeFileURL(url, r.base, false, l.flags.preserveSymlinks)
	if err != nil {
		return "", asRequireMiss(err)
	}
	return modulePathOf(resolved), nil
}

// asRequireMiss turns import's not-found errors into require()'s.
func asRequireMiss(err error) error {
	me, ok := err.(*moduleError)
	if !ok || (me.code != "ERR_MODULE_NOT_FOUND" && me.code != "ERR_UNSUPPORTED_DIR_IMPORT") {
		return err
	}
	path := modulePathOf(me.url)
	if path == "" {
		return &moduleError{code: "MODULE_NOT_FOUND", message: me.message, requireStack: true}
	}
	return &moduleError{code: "MODULE_NOT_FOUND", message: fmt.Sprintf("Cannot find module '%s'", path), requireStack: true}
}

// resolveCJSPath is LOAD_AS_FILE then LOAD_AS_DIRECTORY for a path; "" when
// neither finds anything. dirOnly is set for a request that ends in a slash.
func (l *cjsLoader) resolveCJSPath(target, request string, dirOnly bool, extensions []string) (string, error) {
	done := func(path string) (string, error) {
		if l.flags.preserveSymlinks {
			return path, nil
		}
		return canonicalPath(path)
	}
	complete := func(path string) string {
		for _, ext := range extensions {
			if isFile(path + ext) {
				return path + ext
			}
		}
		return ""
	}
	info, err := os.Stat(target)
	if !dirOnly {
		if err == nil && !info.IsDir() {
			return done(target)
		}
		if found := complete(target); found != "" {
			return done(found)
		}
	}
	if err != nil || !info.IsDir() {
		return "", nil
	}
	pkg, err := readPackageConfig(target, "")
	if err != nil {
		return "", err
	}
	index := complete(filepath.Join(target, "index"))
	if pkg == nil || pkg.main == "" {
		if index == "" {
			return "", nil
		}
		return done(index)
	}
	main := pkg.main
	if !filepath.IsAbs(main) {
		main = filepath.Join(target, filepath.FromSlash(main))
	}
	if isFile(main) {
		return done(main)
	}
	for _, candidate := range []string{main, filepath.Join(main, "index")} {
		if found := complete(candidate); found != "" {
			return done(found)
		}
	}
	if index == "" {
		return "", &moduleError{code: "MODULE_NOT_FOUND", path: pkg.path,
			message: fmt.Sprintf("Cannot find module '%s'. Please verify that the package.json has a valid \"main\" entry", main)}
	}
	l.emitWarning("DEP0128", fmt.Sprintf("Invalid 'main' field in '%s' of '%s'. Please either fix that or report it to the module author", pkg.path, pkg.main))
	return done(index)
}
