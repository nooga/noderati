package host

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	whatwg "github.com/nlnwa/whatwg-url/url"
	"github.com/nooga/paserati/pkg/driver"
	perrors "github.com/nooga/paserati/pkg/errors"
	"github.com/nooga/paserati/pkg/source"
	"github.com/nooga/paserati/pkg/vm"
)

// entry.go starts a program: it runs the modules preloaded with --require
// and --import, finds and runs the entry point, and reports what stopped it.

// SplitNodeOptions splits NODE_OPTIONS as Node does: on spaces, with double
// quotes grouping and a backslash escaping inside them.
func SplitNodeOptions(s string) []string {
	var out []string
	var cur strings.Builder
	inString, started := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && inString && i+1 < len(s):
			i++
			cur.WriteByte(s[i])
		case c == '"':
			inString, started = !inString, true
		case c == ' ' && !inString:
			if started {
				out = append(out, cur.String())
			}
			cur.Reset()
			started = false
		default:
			cur.WriteByte(c)
			started = true
		}
	}
	if started {
		out = append(out, cur.String())
	}
	return out
}

// Preload is what comes before the program: a forked process gets its channel.
// Then Preload loads the --require modules, then installs the
// --experimental-loader hooks, then loads the --import modules, each after
// the one before has finished.
func Preload(p *driver.Paserati, requires, loaders, imports []string) []perrors.PaseratiError {
	startForkedProcess(p)
	l := loaderFor(p)
	l.requires = requires
	if len(requires) > 0 {
		if _, err := l.callInternal("preload", stringArray(requires)); err != nil {
			return []perrors.PaseratiError{newModuleThrow(err)}
		}
	}
	if len(loaders) > 0 {
		if _, err := l.callInternal("addLoaders", stringArray(loaders)); err != nil {
			return []perrors.PaseratiError{newModuleThrow(err)}
		}
	}
	if len(imports) == 0 {
		return nil
	}
	var b strings.Builder
	for _, specifier := range imports {
		quoted, _ := json.Marshal(specifier)
		fmt.Fprintf(&b, "await import(%s);\n", quoted)
	}
	_, errs := p.RunCode(b.String(), driver.RunOptions{ModuleName: "noderati:preload"})
	return errs
}

// RunEntryFile runs the program in file, a path as given on the command
// line: completed the way require() would, and an ES module or CommonJS by
// Node's format rules.
func RunEntryFile(p *driver.Paserati, file string) (string, []perrors.PaseratiError) {
	l := loaderFor(p)
	abs, err := filepath.Abs(file)
	if err != nil {
		abs = file
	}
	preserve := l.flags.preserveSymlinks
	l.flags.preserveSymlinks = l.flags.preserveSymlinksMain
	found, err := l.resolveCJSPath(abs, file, strings.HasSuffix(file, "/"), defaultRequireExtensions)
	l.flags.preserveSymlinks = preserve
	if err == nil && found == "" {
		err = &moduleError{code: "MODULE_NOT_FOUND", message: fmt.Sprintf("Cannot find module '%s'", abs)}
	}
	if err != nil {
		return "", l.thrown(err)
	}
	data, err := os.ReadFile(found)
	if err != nil {
		return "", l.thrown(fmt.Errorf("%s", err))
	}
	source := StripShebang(string(data))
	ext := strings.ToLower(filepath.Ext(found))
	esm := ext == ".ts" || ext == ".mts" || IsESMEntry(found, source)
	if _, err := l.fileFormat(found); err != nil && packageTypeFor(filepath.Dir(found)) == "module" {
		esm = true // an unknown extension: the ES module loader rejects it
	}
	if esm || l.hooked() {
		return source, RunEntryURL(p, pathToFileHref(found))
	}
	_, errs := RunCJS(p, source, found)
	return source, errs
}

// ResolveEntryURL is the URL --entry-url names, relative to the working
// directory.
func ResolveEntryURL(entry string) string {
	if u, err := whatwg.ParseRef(pathToFileHref(mustCwd()+"/"), entry); err == nil {
		return u.Href(false)
	}
	return entry
}

// RunEntryURL runs the module at url as the program's entry point.
//
// It is loaded through the module loader rather than compiled as the
// session's own code: paserati keeps a session module's top-level
// declarations under their bare names in the global heap, so an entry's
// `const src` showed up in `for (k in globalThis)` (Node's leaked-globals
// check), while a loaded module's declarations are keyed by its path.
func RunEntryURL(p *driver.Paserati, url string) []perrors.PaseratiError {
	PrepareESMEntry(p)
	l := loaderFor(p)
	l.mainURL = url
	// Load everything the entry point statically imports before running any
	// of it, to report an import that fails where it is. RunModuleWithValue
	// reports the engine's own errors.
	l.linking, l.refused = true, nil
	record, err := p.LoadModule(url, ".")
	l.linking = false
	if err == nil && record != nil {
		err = record.GetError()
	}
	if exc, ok := vm.ImportErrorValue(err); ok && exc.IsObject() {
		thrown := newModuleThrow(&simpleException{exception: exc, message: err.Error()})
		thrown.Position = l.importPosition(exc)
		return []perrors.PaseratiError{thrown}
	}
	if exc, ok := asSyntaxError(p, err, ""); ok {
		return []perrors.PaseratiError{exc}
	}
	_, compileErrs, runErrs := p.RunModuleWithValue(url)
	return append(compileErrs, runErrs...)
}

var stackPlaceRe = regexp.MustCompile(`\n    at (?:.*\()?(/[^\n]+):(\d+):(\d+)\)?(?:\n|$)`)

// importPosition is where the import declaration is that failed with exc, or
// for the entry point itself, where a loader hook threw it.
func (l *cjsLoader) importPosition(exc vm.Value) perrors.Position {
	for _, r := range l.refused {
		if r.thrown.Is(exc) && r.from != "" && r.from != "." {
			syntax := l.staticImports(r.from)
			return perrors.Position{Line: syntax.lines[r.specifier], Column: 1, Source: source.NewSourceFile(r.from, r.from, syntax.source)}
		}
	}
	stack, err := l.p.GetVM().GetProperty(exc, "stack")
	if err != nil || !stack.IsString() {
		return perrors.Position{}
	}
	m := stackPlaceRe.FindStringSubmatch(stack.ToString())
	if m == nil {
		return perrors.Position{}
	}
	text, err := os.ReadFile(m[1])
	if err != nil {
		return perrors.Position{}
	}
	line, _ := strconv.Atoi(m[2])
	column, _ := strconv.Atoi(m[3])
	return perrors.Position{Line: line, Column: column, Source: source.NewSourceFile(m[1], m[1], string(text))}
}

// RunEvalSource runs code that has no file: -e, or a script on stdin.
func RunEvalSource(p *driver.Paserati, name, source string, esm bool) (vm.Value, []perrors.PaseratiError) {
	l := loaderFor(p)
	l.evalSources[name] = source
	if esm {
		l.mainURL = moduleURL(name)
	} else if err := PrepareEval(p, name); err != nil {
		return vm.Undefined, l.thrown(err)
	}
	// -e and -p (not a script on stdin) see the built-in modules as globals,
	// after the module and require that PrepareEval sets.
	if strings.HasPrefix(name, "[eval") {
		ExposeBuiltinGlobals(p)
	}
	keepDeclaredGlobals(p.GetVM(), source)
	return p.RunCode(source, driver.RunOptions{Filename: name, Script: !esm, ModuleName: name})
}

// EntryError builds the loader error with this class, code and message, in
// the form the Run functions return.
func EntryError(p *driver.Paserati, code, message string) []perrors.PaseratiError {
	return loaderFor(p).thrown(&moduleError{ctor: "SyntaxError", code: code, message: message})
}

// WarnExperimental warns that feature is experimental, in Node's words.
func WarnExperimental(p *driver.Paserati, feature string) {
	vmInst := p.GetVM()
	proc, _ := vmInst.GetGlobal("process")
	if fn, err := vmInst.GetProperty(proc, "emitWarning"); err == nil && fn.IsCallable() {
		_, _ = vmInst.Call(fn, proc, []vm.Value{
			vm.NewString(feature + " is an experimental feature and might change at any time"), vm.NewString("ExperimentalWarning")})
	}
}

func (l *cjsLoader) thrown(err error) []perrors.PaseratiError {
	return []perrors.PaseratiError{newModuleThrow(jsModuleError(l.p.GetVM(), err))}
}

// ReportFatal gives the errors that ended the program to the process's
// uncaught exception handlers, and when they do not take it, prints the
// first one. It returns whether the process goes on, and if not the status
// to exit with.
func ReportFatal(p *driver.Paserati, errs []perrors.PaseratiError, source string) (carryOn bool, status int) {
	if len(errs) == 0 {
		return true, 0
	}
	vmInst := p.GetVM()
	err := errs[0]
	if strings.HasPrefix(err.Message(), "Top-level await: promise remains pending") {
		return false, exitUnsettled(p, err, source)
	}
	exc, notCompiled := asSyntaxError(p, err, source)
	if notCompiled {
		err = exc
		errs = []perrors.PaseratiError{err}
	}
	if HandleTopLevelErrors(p, errs) {
		return true, 0
	}
	thrown := vm.Undefined
	if ex, ok := err.(vm.ExceptionError); ok {
		thrown = ex.GetExceptionValue()
	} else if rt, ok := err.(*perrors.RuntimeError); ok && rt.Thrown != nil {
		thrown, _ = rt.Thrown.(vm.Value)
	}
	if ts := threadOf(vmInst); ts != nil && ts.worker != nil {
		reportWorkerError(vmInst, thrownValue(vmInst, err))
		return false, ExitAfterUncaught(p)
	}
	if !thrown.IsObject() {
		perrors.DisplayErrors(errs, source)
		return false, ExitAfterUncaught(p)
	}
	if file := modulePathOf(loaderFor(p).mainURL); file != "" {
		explainESMScope(vmInst, thrown, file)
	}
	if frame := sourceFrame(err, source); frame != "" {
		fmt.Fprintln(os.Stderr, frame)
	}
	description := describeThrown(vmInst, thrown)
	if notCompiled {
		// Its stack has the place but no frames, which inspect() puts
		// brackets around.
		if stack, err := vmInst.GetProperty(thrown, "stack"); err == nil && stack.IsString() {
			description = stack.ToString()
		}
	}
	fmt.Fprintf(os.Stderr, "%s\n\nNode.js %s\n", description, nodeVersion(vmInst))
	return false, ExitAfterUncaught(p)
}

func nodeVersion(vmInst *vm.VM) string {
	if proc, ok := vmInst.GetGlobal("process"); ok {
		if v, err := vmInst.GetProperty(proc, "version"); err == nil {
			return v.ToString()
		}
	}
	return ""
}

// sourceFrame quotes the line an error is at, under the file's name.
func sourceFrame(err perrors.PaseratiError, source string) string {
	pos := err.Pos()
	name, lines := "", strings.Split(source, "\n")
	if pos.Source != nil {
		name, lines = pos.Source.Path, pos.Source.Lines()
	}
	if name == "" || pos.Line < 1 || pos.Line > len(lines) {
		return ""
	}
	caret := ""
	if pos.Column > 0 {
		caret = strings.Repeat(" ", pos.Column-1) + "^"
	}
	return fmt.Sprintf("%s:%d\n%s\n%s\n", name, pos.Line, strings.TrimRight(lines[pos.Line-1], "\r\n"), caret)
}

// exitUnsettled ends a program whose event loop ran dry while its entry
// point was still awaiting: status 13, with a warning saying where, unless
// the program chose a status itself.
func exitUnsettled(p *driver.Paserati, err perrors.PaseratiError, source string) int {
	vmInst := p.GetVM()
	state := processStateFor(vmInst)
	if state.exitCode.Type() == vm.TypeUndefined || state.exitCode.Type() == vm.TypeNull {
		state.exitCode = vm.NumberValue(13)
		if !warningsDisabled(vmInst) {
			if frame := sourceFrame(err, source); frame != "" {
				if strings.HasPrefix(frame, "/") {
					frame = pathToFileHref(modulePathOf(frame[:strings.IndexByte(frame, '\n')])) + frame[strings.IndexByte(frame, '\n'):]
				}
				fmt.Fprintf(programStderr(vmInst), "Warning: Detected unsettled top-level await at %s\n\n\n", frame)
			}
		}
	}
	emitProcessExit(vmInst, ProcessExitCodeVM(vmInst))
	return ProcessExitCodeVM(vmInst)
}

func warningsDisabled(vmInst *vm.VM) bool {
	return hasExecArg(vmInst, "--no-warnings") || os.Getenv("NODE_NO_WARNINGS") == "1"
}

// CheckSyntax is --check: it parses the file without running it.
func CheckSyntax(p *driver.Paserati, file string, stderr io.Writer) int {
	l := loaderFor(p)
	abs, _ := filepath.Abs(file)
	found, err := l.resolveCJSPath(abs, file, false, defaultRequireExtensions)
	if err != nil || found == "" {
		fmt.Fprintf(stderr, "Error: Cannot find module '%s'\n", abs)
		return 1
	}
	data, err := os.ReadFile(found)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	source := StripShebang(string(data))
	if !IsESMEntry(found, source) {
		source = cjsWrapper + source + cjsWrapperEnd
	}
	if msg, _, ok := syntaxCheck(source); !ok {
		fmt.Fprintf(stderr, "%s\n\nSyntaxError: %s\n", found, msg)
		return 1
	}
	return 0
}
