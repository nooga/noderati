package host

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	whatwg "github.com/nlnwa/whatwg-url/url"
)

// package_resolve.go is Node's package resolution: the PACKAGE_RESOLVE,
// PACKAGE_EXPORTS_RESOLVE, PACKAGE_IMPORTS_RESOLVE and PACKAGE_TARGET_RESOLVE
// algorithms of the ES module specification in Node's documentation. import
// (esm_resolve.go) and require() (cjs_resolve.go) both use it; they differ
// only in the condition set and in how a miss is reported.

// packageConfig is what resolution reads from a package.json. Exports and
// Imports are nil when the field is absent or null.
type packageConfig struct {
	path    string // the package.json file itself
	dir     string
	name    string
	main    string
	typ     string
	exports json.RawMessage
	imports json.RawMessage
}

type cachedPackageConfig struct {
	mtime time.Time
	size  int64
	pkg   *packageConfig
	bad   bool
}

var packageConfigCache sync.Map // package.json path -> cachedPackageConfig

// readPackageConfig reads dir's package.json. A missing file is (nil, nil);
// one that is not a JSON object is ERR_INVALID_PACKAGE_CONFIG. while
// describes the import being resolved, for that message ("" for require).
func readPackageConfig(dir, while string) (*packageConfig, error) {
	file := filepath.Join(dir, "package.json")
	info, err := os.Stat(file)
	if err != nil || info.IsDir() {
		return nil, nil
	}
	cached, ok := packageConfigCache.Load(file)
	entry, _ := cached.(cachedPackageConfig)
	if !ok || entry.size != info.Size() || !entry.mtime.Equal(info.ModTime()) {
		data, err := os.ReadFile(file)
		if err != nil {
			return nil, nil
		}
		entry = cachedPackageConfig{mtime: info.ModTime(), size: info.Size()}
		entry.pkg, entry.bad = parsePackageConfig(file, data)
		packageConfigCache.Store(file, entry)
	}
	if entry.bad {
		return nil, invalidPackageConfig(file, while, "")
	}
	return entry.pkg, nil
}

func parsePackageConfig(file string, data []byte) (*packageConfig, bool) {
	var raw struct {
		Name    json.RawMessage `json:"name"`
		Main    json.RawMessage `json:"main"`
		Type    json.RawMessage `json:"type"`
		Exports json.RawMessage `json:"exports"`
		Imports json.RawMessage `json:"imports"`
	}
	if err := json.Unmarshal(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf")), &raw); err != nil {
		return nil, true
	}
	field := func(v json.RawMessage) json.RawMessage {
		if string(v) == "null" {
			return nil
		}
		return v
	}
	return &packageConfig{
		path: file, dir: filepath.Dir(file),
		// Any other JSON value counts as absent: `"main": false` is how an
		// exports-only package says it has no legacy entry point.
		name: stringField(raw.Name), main: stringField(raw.Main), typ: stringField(raw.Type),
		exports: field(raw.Exports), imports: field(raw.Imports),
	}, false
}

func stringField(raw json.RawMessage) string {
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	return s
}

// packageScope is LOOKUP_PACKAGE_SCOPE: the nearest package.json at or above
// dir, not looking past a node_modules directory. nil when there is none.
func packageScope(dir string) (*packageConfig, error) {
	for {
		if filepath.Base(dir) == "node_modules" {
			return nil, nil
		}
		if pkg, err := readPackageConfig(dir, ""); pkg != nil || err != nil {
			return pkg, err
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil, nil
		}
		dir = parent
	}
}

// packageResolver carries what stays the same through one resolution.
type packageResolver struct {
	conditions map[string]bool
	base       string // the importing file (or URL) named in messages; "" for none
	baseDir    string // where node_modules lookups start; "" when base is not a file
	request    string // the specifier as written
	// warn reports a deprecated but working construct.
	warn func(code, message string)
	// bare resolves a bare specifier an "imports" target names.
	bare func(specifier, fromDir string) (string, error)
}

func (r *packageResolver) while() string {
	if r.base == "" {
		return ""
	}
	return fmt.Sprintf("%q from %s", r.request, r.base)
}

func (r *packageResolver) importedFrom() string {
	if r.base == "" {
		return ""
	}
	return " imported from " + r.base
}

func (r *packageResolver) invalidSpecifier(request, reason string) error {
	return &moduleError{ctor: "TypeError", code: "ERR_INVALID_MODULE_SPECIFIER",
		message: fmt.Sprintf("Invalid module \"%s\" %s%s", request, reason, r.importedFrom())}
}

func invalidPackageConfig(file, while, reason string) error {
	msg := "Invalid package config " + file
	if while != "" {
		msg += " while importing " + while
	}
	msg += "."
	if reason != "" {
		msg += " " + reason
	}
	return &moduleError{code: "ERR_INVALID_PACKAGE_CONFIG", message: msg}
}

func (r *packageResolver) notExported(pkg *packageConfig, subpath string) error {
	msg := fmt.Sprintf("Package subpath '%s' is not defined by \"exports\" in %s", subpath, pkg.path)
	if subpath == "." {
		msg = `No "exports" main defined in ` + pkg.path
	}
	return &moduleError{code: "ERR_PACKAGE_PATH_NOT_EXPORTED", message: msg + r.importedFrom()}
}

func (r *packageResolver) invalidTarget(pkg *packageConfig, key string, target json.RawMessage, internal bool) error {
	var compact bytes.Buffer
	shown := string(target)
	if json.Compact(&compact, target) == nil {
		shown = compact.String()
	}
	field := "exports"
	if internal {
		field = "imports"
	}
	msg := fmt.Sprintf("Invalid %q target %s defined for '%s' in the package config %s", field, shown, key, pkg.path)
	if key == "." {
		msg = fmt.Sprintf(`Invalid "exports" main target %s defined in the package config %s`, shown, pkg.path)
	}
	msg += r.importedFrom()
	if s := stringField(target); !internal && s != "" && !strings.HasPrefix(s, "./") {
		msg += `; targets must start with "./"`
	}
	return &moduleError{code: "ERR_INVALID_PACKAGE_TARGET", message: msg}
}

// parsePackageName splits a bare specifier into the package name and the
// subpath below it ("." for the package itself).
func (r *packageResolver) parsePackageName(specifier string) (name, subpath string, err error) {
	sep := strings.IndexByte(specifier, '/')
	valid := true
	if strings.HasPrefix(specifier, "@") {
		if sep < 0 {
			valid = false
		} else if next := strings.IndexByte(specifier[sep+1:], '/'); next < 0 {
			sep = -1
		} else {
			sep += 1 + next
		}
	}
	name, subpath = specifier, "."
	if sep >= 0 {
		name, subpath = specifier[:sep], "."+specifier[sep:]
	}
	if !valid || strings.HasPrefix(name, ".") || strings.ContainsAny(name, `%\`) {
		return "", "", r.invalidSpecifier(specifier, "is not a valid package name")
	}
	return name, subpath, nil
}

// targetResult is the outcome of resolving one target: a file URL, a
// builtin or bare result, or one of the two kinds of nothing. null (an
// explicitly excluded subpath) stops the search; undefined (no condition
// matched) lets an enclosing conditions object or array carry on.
type targetResult int

const (
	targetFound targetResult = iota
	targetNull
	targetUndefined
)

// resolveExports is PACKAGE_EXPORTS_RESOLVE. The result is a file: URL.
func (r *packageResolver) resolveExports(pkg *packageConfig, subpath string) (string, error) {
	keys, targets, isObject := orderedJSONObject(pkg.exports)
	if first := firstByte(pkg.exports); first == '"' || first == '[' {
		keys, targets = []string{"."}, map[string]json.RawMessage{".": pkg.exports}
	} else if isObject && len(keys) > 0 {
		// Keys are all subpaths, or all conditions for "."; never a mix.
		sugar := !strings.HasPrefix(keys[0], ".")
		for _, k := range keys {
			if sugar == strings.HasPrefix(k, ".") {
				return "", invalidPackageConfig(pkg.path, r.while(), `"exports" cannot contain some keys starting with '.' and some not.`+
					" The exports object must either be an object of package subpath keys or an object of main entry condition name keys only.")
			}
		}
		if sugar {
			keys, targets = []string{"."}, map[string]json.RawMessage{".": pkg.exports}
		}
	}
	key, match, isPattern := r.matchKey(pkg, keys, targets, subpath, false)
	if key == "" {
		return "", r.notExported(pkg, subpath)
	}
	url, res, err := r.resolveTarget(pkg, targets[key], match, key, isPattern, false, isPattern && strings.HasSuffix(subpath, "/"))
	if err != nil {
		return "", err
	}
	if res != targetFound {
		return "", r.notExported(pkg, subpath)
	}
	return url, nil
}

// resolveImports is PACKAGE_IMPORTS_RESOLVE for a "#name" specifier. pkg is
// the importer's package scope, nil when it has none.
func (r *packageResolver) resolveImports(pkg *packageConfig, name string) (string, error) {
	if name == "#" || strings.HasSuffix(name, "/") {
		return "", r.invalidSpecifier(name, "is not a valid internal imports specifier name")
	}
	if pkg != nil && pkg.imports != nil {
		keys, targets, _ := orderedJSONObject(pkg.imports)
		if key, match, isPattern := r.matchKey(pkg, keys, targets, name, true); key != "" {
			url, res, err := r.resolveTarget(pkg, targets[key], match, key, isPattern, true, false)
			if err != nil {
				return "", err
			}
			if res == targetFound {
				return url, nil
			}
		}
	}
	in := ""
	if pkg != nil {
		in = " in package " + pkg.path
	}
	return "", &moduleError{ctor: "TypeError", code: "ERR_PACKAGE_IMPORT_NOT_DEFINED",
		message: fmt.Sprintf("Package import specifier \"%s\" is not defined%s%s", name, in, r.importedFrom())}
}

// matchKey finds the entry of an exports or imports object that name
// selects: the name itself, else the most specific pattern. match is the
// text the pattern's "*" stands for.
func (r *packageResolver) matchKey(pkg *packageConfig, keys []string, targets map[string]json.RawMessage, name string, internal bool) (key, match string, isPattern bool) {
	if _, ok := targets[name]; ok && !strings.Contains(name, "*") && (internal || !strings.HasSuffix(name, "/")) {
		return name, "", false
	}
	for _, k := range keys {
		star := strings.IndexByte(k, '*')
		if star < 0 || strings.LastIndexByte(k, '*') != star || !strings.HasPrefix(name, k[:star]) {
			continue
		}
		if !internal && strings.HasSuffix(name, "/") {
			r.warnTrailingSlash(pkg, name)
		}
		trailer := k[star+1:]
		if len(name) >= len(k) && strings.HasSuffix(name, trailer) && patternMoreSpecific(k, key) {
			key, match = k, name[star:len(name)-len(trailer)]
		}
	}
	return key, match, true
}

// patternMoreSpecific is PATTERN_KEY_COMPARE: whether a wins over b.
func patternMoreSpecific(a, b string) bool {
	if b == "" {
		return true
	}
	if sa, sb := strings.IndexByte(a, '*'), strings.IndexByte(b, '*'); sa != sb {
		return sa > sb
	}
	return len(a) > len(b)
}

func firstByte(raw json.RawMessage) byte {
	if t := bytes.TrimSpace(raw); len(t) > 0 {
		return t[0]
	}
	return 0
}

// resolveTarget is PACKAGE_TARGET_RESOLVE.
func (r *packageResolver) resolveTarget(pkg *packageConfig, target json.RawMessage, match, key string, isPattern, internal, isPathMap bool) (string, targetResult, error) {
	switch firstByte(target) {
	case '"':
		url, err := r.resolveTargetString(pkg, target, match, key, isPattern, internal, isPathMap)
		return url, targetFound, err
	case '[':
		// Alternatives in order; only an invalid target moves on to the next.
		var items []json.RawMessage
		_ = json.Unmarshal(target, &items)
		if len(items) == 0 {
			return "", targetNull, nil
		}
		var lastErr error
		last := targetUndefined
		for _, item := range items {
			url, res, err := r.resolveTarget(pkg, item, match, key, isPattern, internal, isPathMap)
			if err != nil {
				if me, ok := err.(*moduleError); !ok || me.code != "ERR_INVALID_PACKAGE_TARGET" {
					return "", res, err
				}
				lastErr = err
				continue
			}
			if res == targetFound {
				return url, res, nil
			}
			if res == targetNull {
				lastErr, last = nil, targetNull
			}
		}
		return "", last, lastErr
	case '{':
		keys, conds, ok := orderedJSONObject(target)
		if !ok {
			break
		}
		for _, k := range keys {
			if isArrayIndex(k) {
				return "", targetUndefined, invalidPackageConfig(pkg.path, r.while(), `"exports" cannot contain numeric property keys.`)
			}
		}
		// The first active condition in the object's own order wins.
		for _, k := range keys {
			if k != "default" && !r.conditions[k] {
				continue
			}
			url, res, err := r.resolveTarget(pkg, conds[k], match, key, isPattern, internal, isPathMap)
			if err != nil || res != targetUndefined {
				return url, res, err
			}
		}
		return "", targetUndefined, nil
	case 'n':
		return "", targetNull, nil
	}
	return "", targetUndefined, r.invalidTarget(pkg, key, target, internal)
}

func isArrayIndex(key string) bool {
	if key == "" || len(key) > 10 || (key[0] == '0' && len(key) > 1) {
		return false
	}
	return strings.Trim(key, "0123456789") == ""
}

func (r *packageResolver) resolveTargetString(pkg *packageConfig, raw json.RawMessage, match, key string, isPattern, internal, isPathMap bool) (string, error) {
	target := stringField(raw)
	invalid := func() error { return r.invalidTarget(pkg, key, raw, internal) }
	fill := func(s string) string {
		if isPattern {
			return strings.ReplaceAll(s, "*", match)
		}
		return s
	}
	if !strings.HasPrefix(target, "./") {
		if internal && !strings.HasPrefix(target, "../") && !strings.HasPrefix(target, "/") {
			if _, err := whatwg.Parse(target); err != nil {
				return r.bare(fill(target), pkg.dir)
			}
		}
		return "", invalid()
	}
	request := strings.Replace(key, "*", match, 1)
	switch pathSegments(target[2:]) {
	case segmentsEscape:
		return "", invalid()
	case segmentsEmpty:
		if !isPathMap {
			r.warnSegments(pkg, fill(target), request, key, target, internal)
		}
	}
	pkgURL := pathToFileHref(pkg.dir + "/")
	resolved, err := whatwg.ParseRef(pkgURL, target)
	if err != nil || !strings.HasPrefix(resolved.Href(false), pkgURL) {
		return "", invalid()
	}
	if match == "" {
		return resolved.Href(false), nil
	}
	switch pathSegments(match) {
	case segmentsEscape:
		field := "exports"
		if internal {
			field = "imports"
		}
		return "", r.invalidSpecifier(request, fmt.Sprintf(
			`request is not a valid match in pattern "%s" for the "%s" resolution of %s`, key, field, pkg.path))
	case segmentsEmpty:
		if !isPathMap {
			r.warnSegments(pkg, fill(target), request, key, request, internal)
		}
	}
	filled, err := whatwg.Parse(fill(resolved.Href(false)))
	if err != nil {
		return "", invalid()
	}
	return filled.Href(false), nil
}

type segmentKind int

const (
	segmentsPlain  segmentKind = iota
	segmentsEmpty              // a doubled, leading or trailing slash (deprecated)
	segmentsEscape             // ".", ".." or "node_modules", percent-encoded or not
)

// pathSegments classifies the segments of a target or pattern match, which
// must not be able to step out of what the package exposes.
func pathSegments(path string) segmentKind {
	kind := segmentsPlain
	for _, seg := range strings.Split(strings.ReplaceAll(path, `\`, "/"), "/") {
		switch strings.ToLower(percentDecode(seg)) {
		case ".", "..", "node_modules":
			return segmentsEscape
		case "":
			kind = segmentsEmpty
		}
	}
	return kind
}

// percentDecode decodes every valid %XX and leaves anything else alone.
func percentDecode(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	hex := func(c byte) int {
		switch {
		case c >= '0' && c <= '9':
			return int(c - '0')
		case c|0x20 >= 'a' && c|0x20 <= 'f':
			return int(c|0x20-'a') + 10
		}
		return -1
	}
	out := make([]byte, 0, len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) {
			if hi, lo := hex(s[i+1]), hex(s[i+2]); hi >= 0 && lo >= 0 {
				out = append(out, byte(hi<<4|lo))
				i += 2
				continue
			}
		}
		out = append(out, s[i])
	}
	return string(out)
}

func (r *packageResolver) warnTrailingSlash(pkg *packageConfig, subpath string) {
	if r.warn == nil {
		return
	}
	r.warn("DEP0155", fmt.Sprintf(`Use of deprecated trailing slash pattern mapping "%s" in the "exports" field module resolution of the package at %s%s.`+
		` Mapping specifiers ending in "/" is no longer supported.`, subpath, pkg.path, r.importedFrom()))
}

// warnSegments reports an empty path segment; where is the text it is in.
func (r *packageResolver) warnSegments(pkg *packageConfig, target, request, key, where string, internal bool) {
	if r.warn == nil {
		return
	}
	what, matched, field := "leading or trailing slash matching", "", "exports"
	if strings.Contains(strings.ReplaceAll(where, `\`, "/"), "//") {
		what = "double slash"
	}
	if request != key {
		matched = fmt.Sprintf(`matched to "%s" `, key)
	}
	if internal {
		field = "imports"
	}
	r.warn("DEP0166", fmt.Sprintf(`Use of deprecated %s resolving "%s" for module request "%s" %sin the "%s" field module resolution of the package at %s%s.`,
		what, target, request, matched, field, pkg.path, r.importedFrom()))
}

// orderedJSONObject decodes a JSON object keeping its keys in source
// order, which is what export condition matching is defined over.
func orderedJSONObject(raw json.RawMessage) ([]string, map[string]json.RawMessage, bool) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return nil, nil, false
	}
	var keys []string
	m := map[string]json.RawMessage{}
	for dec.More() {
		kt, err := dec.Token()
		if err != nil {
			return nil, nil, false
		}
		k, _ := kt.(string)
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, nil, false
		}
		if _, dup := m[k]; !dup {
			keys = append(keys, k)
		}
		m[k] = v
	}
	return keys, m, true
}
