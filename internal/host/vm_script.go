package host

import (
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/nooga/paserati/pkg/compiler"
	"github.com/nooga/paserati/pkg/driver"
	perrors "github.com/nooga/paserati/pkg/errors"
	"github.com/nooga/paserati/pkg/lexer"
	"github.com/nooga/paserati/pkg/parser"
	psource "github.com/nooga/paserati/pkg/source"
	"github.com/nooga/paserati/pkg/vm"
)

// vm_script.go compiles and runs the code of node:vm.

// scriptOrigin says where code comes from: the name and position errors and
// stack traces give it, and what its import() calls are resolved against.
type scriptOrigin struct {
	filename     string
	lineOffset   int
	columnOffset int
	referrer     string
	// importer is the function import() calls instead of importing itself.
	importer vm.Value
}

// compiledScript is a script compiled once (vm.Script), to be run any number
// of times in any context.
type compiledScript struct {
	p      *driver.Paserati
	source string
	origin scriptOrigin
	// chunks are the forms it has been compiled to so far. They are not run
	// themselves.
	chunks map[scriptForm]*vm.Chunk
	// lexNames and varNames are the names it declares at the top level: with
	// let, const or class, and with var or function.
	lexNames, varNames []string
}

// scriptForm is a way to compile a script.
type scriptForm struct {
	noStrings bool // for a context that forbids eval
}

func compileScript(p *driver.Paserati, source string, origin scriptOrigin) (*compiledScript, error) {
	s := &compiledScript{p: p, source: source, origin: origin, chunks: map[scriptForm]*vm.Chunk{}}
	chunk, err := s.compile(scriptForm{})
	s.chunks[scriptForm{}] = chunk
	return s, err
}

// parse parses text, the script's source or something built from it, with
// its import() calls replaced if there is an importer.
func (s *compiledScript) parse(text string) (*parser.Program, []perrors.PaseratiError) {
	parse := func(text string) (*parser.Program, []perrors.PaseratiError) {
		file := psource.NewSourceFile(filepath.Base(s.origin.filename), s.origin.filename, text)
		ps := parser.NewParser(lexer.NewLexerWithSource(file))
		ps.SetDisallowModuleSyntax(true)
		return ps.ParseProgram()
	}
	prog, errs := parse(text)
	if len(errs) == 0 && s.origin.importer.IsCallable() {
		if edits := importCalls(prog, text); len(edits) > 0 {
			return parse(editSource(text, edits))
		}
	}
	return prog, errs
}

// setImporter puts the importer into chunk.
func (s *compiledScript) setImporter(chunk *vm.Chunk) {
	if s.origin.importer.IsCallable() {
		setConstants(chunk, map[string]vm.Value{importerMark: importerFunction(s.p.GetVM(), s.origin.importer)})
	}
}

func (s *compiledScript) compile(form scriptForm) (*vm.Chunk, error) {
	prog, errs := s.parse(s.source)
	if len(errs) > 0 {
		return nil, s.syntaxError(errs[0], s.source, 0)
	}
	s.lexNames, s.varNames = declaredNames(prog)
	if strings.Contains(s.source, "delete") {
		s.declareDeleted(prog)
	}
	if form.noStrings {
		// The replaced eval is a function like any other.
		walkProgram(prog, func(node any) {
			if call, ok := node.(*parser.CallExpression); ok {
				call.IsDirectEval = false
			}
		})
	}
	chunk, errs := s.p.CompileProgramAsScript(prog)
	if len(errs) > 0 {
		return nil, s.syntaxError(errs[0], s.source, 0)
	}
	relocateChunk(chunk, s.origin, 1)
	return chunk, nil
}

// declareDeleted makes the names that prog deletes as variables known to the
// compiler, which takes the deletion of one it has not seen before for done.
func (s *compiledScript) declareDeleted(prog *parser.Program) {
	var names strings.Builder
	walkProgram(prog, func(node any) {
		if del, ok := node.(*parser.PrefixExpression); ok && del.Operator == "delete" {
			if name, ok := del.Right.(*parser.Identifier); ok {
				names.WriteString(name.Value + ";")
			}
		}
	})
	if names.Len() > 0 {
		if prog, errs := parser.NewParser(lexer.NewLexer(names.String())).ParseProgram(); len(errs) == 0 {
			_, _ = s.p.CompileProgramAsScript(prog)
		}
	}
}

// walkProgram calls visit for every node in prog, a node's children first.
func walkProgram(prog *parser.Program, visit func(node any)) {
	seen := map[uintptr]bool{}
	pkg := reflect.TypeFor[parser.Program]().PkgPath()
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Interface:
			if !v.IsNil() {
				walk(v.Elem())
			}
		case reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i))
			}
		case reflect.Map:
			for it := v.MapRange(); it.Next(); {
				walk(it.Value())
			}
		case reflect.Pointer:
			// Tokens and types come from other packages.
			if v.IsNil() || v.Elem().Kind() != reflect.Struct || seen[v.Pointer()] || v.Elem().Type().PkgPath() != pkg {
				return
			}
			seen[v.Pointer()] = true
			for i := range v.Elem().NumField() {
				if v.Elem().Type().Field(i).IsExported() {
					walk(v.Elem().Field(i))
				}
			}
			visit(v.Interface())
		}
	}
	walk(reflect.ValueOf(prog.Statements))
	walk(reflect.ValueOf(prog.HoistedDeclarations))
}

// declaredNames are the names prog declares at its top level: those of its
// let, const and class declarations, and those of its var and function ones.
func declaredNames(prog *parser.Program) (lex, vars []string) {
	for _, stmt := range prog.Statements {
		switch s := stmt.(type) {
		case *parser.ClassDeclaration:
			if s.Name != nil {
				lex = append(lex, s.Name.Value)
			}
		case *parser.LetStatement, *parser.ConstStatement, *parser.ArrayDestructuringDeclaration,
			*parser.ObjectDestructuringDeclaration, *parser.DeclarationGroup:
			if stmt.TokenLiteral() != "var" {
				lex = append(lex, parser.DeclaredNames(stmt)...)
			}
		}
	}
	at := map[string]int{}
	for name, decl := range prog.HoistedDeclarations {
		vars = append(vars, name)
		if fn, ok := decl.(*parser.FunctionLiteral); ok {
			at[name] = fn.SourceStart
		}
	}
	slices.SortFunc(vars, func(a, b string) int { return at[a] - at[b] })
	for _, name := range compiler.VarDeclaredNames(prog.Statements) {
		if !slices.Contains(vars, name) {
			vars = append(vars, name)
		}
	}
	return lex, vars
}

// skipVarInit removes the instructions that set the var bindings of a script,
// except the ones keep says to, to undefined before its code runs. They would
// do so to a variable that exists already as well, where a declaration
// changes nothing (nooga/paserati#794). chunk has to be a private copy.
func skipVarInit(chunk *vm.Chunk, keep func(slot int) bool) {
	code := slices.Clone(chunk.Code)
	kept := []uint16{}
	for _, idx := range chunk.VarGlobalIndices {
		if keep(int(idx)) {
			kept = append(kept, idx)
			continue
		}
		for i := 0; i+6 <= len(code); i++ {
			if vm.OpCode(code[i]) == vm.OpLoadUndefined && vm.OpCode(code[i+2]) == vm.OpSetGlobalInit &&
				code[i+3] == byte(idx>>8) && code[i+4] == byte(idx) && code[i+5] == code[i+1] {
				// Two more loads of undefined into the same register take up
				// the space of the store.
				code[i+2], code[i+3] = byte(vm.OpLoadUndefined), code[i+1]
				code[i+4], code[i+5] = byte(vm.OpLoadUndefined), code[i+1]
				break
			}
		}
	}
	chunk.Code, chunk.VarGlobalIndices = code, kept
}

// relocateChunk moves the positions in chunk, and in the functions inside it,
// to where origin says the code is; firstLine is the line the code starts on
// in what was compiled. It also sets what import() resolves against.
func relocateChunk(chunk *vm.Chunk, origin scriptOrigin, firstLine int) {
	delta := origin.lineOffset + 1 - firstLine
	forEachChunk(chunk, func(c *vm.Chunk) {
		c.ModulePath = origin.referrer
		if origin.columnOffset != 0 {
			for i := range c.Columns {
				if c.GetLine(c.Columns[i].Offset) == firstLine {
					c.Columns[i].Column += origin.columnOffset
				}
			}
		}
		if delta != 0 {
			lines := make([]int, c.LineBytes())
			for i := range lines {
				if lines[i] = c.GetLine(i); lines[i] > 0 {
					lines[i] += delta
				}
			}
			c.SetLines(lines...)
		}
	})
}

// forEachChunk calls fn for chunk and the chunk of every function in it.
func forEachChunk(chunk *vm.Chunk, fn func(*vm.Chunk)) {
	seen := map[*vm.Chunk]bool{}
	var visit func(*vm.Chunk)
	visit = func(c *vm.Chunk) {
		if c == nil || seen[c] {
			return
		}
		seen[c] = true
		fn(c)
		for _, k := range c.Constants {
			if k.Type() == vm.TypeFunction {
				visit(k.AsFunction().Chunk)
			}
		}
	}
	visit(chunk)
}

// instance is a private copy of the script's code for one run.
func (s *compiledScript) instance(form scriptForm) (*vm.Chunk, error) {
	pristine := s.chunks[form]
	if pristine == nil {
		var err error
		if pristine, err = s.compile(form); err != nil {
			return nil, err
		}
		s.chunks[form] = pristine
	}
	chunk, ok := vm.InstantiateChunk(pristine)
	if !ok {
		var err error
		if chunk, err = s.compile(form); err != nil {
			return nil, err
		}
	}
	s.setImporter(chunk)
	return chunk, nil
}

// runOptions are the options of the runIn*Context functions.
type runOptions struct {
	displayErrors bool
	guard         *runGuard // nil without a timeout and breakOnSigint
}

// run runs the script in c.
func (s *compiledScript) run(c *vmContext, opts runOptions) (result vm.Value, err error) {
	chunk, err := s.instance(scriptForm{noStrings: c.noStrings})
	if err != nil {
		return vm.Undefined, err
	}
	c.in(func() {
		s.p.SyncGlobalNamesFromCompiler()
		if err = c.settle(); err != nil {
			return
		}
		if err = c.prepare(s); err != nil {
			return
		}
		realm := s.p.GetVM().CurrentRealm()
		existing := map[int]bool{}
		for _, name := range s.varNames {
			if slot, ok := realm.Heap.GetNameToIndex()[name]; ok && realm.GlobalObject.HasOwn(name) {
				existing[slot] = true
			}
		}
		skipVarInit(chunk, func(slot int) bool {
			// Only the main realm's new variables are left for the engine to
			// make: prepare has made those of the others.
			if c.realm != nil {
				return false
			}
			value, ok := realm.Heap.Get(slot)
			return (!ok || value.Type() == vm.TypeUninitialized) && !existing[slot]
		})
		stopped := opts.guard.run(func() {
			var errs []perrors.PaseratiError
			result, errs = s.p.GetVM().Interpret(chunk)
			if len(errs) > 0 {
				err = thrownError(s.p.GetVM(), errs[0])
			} else if c.afterEvaluate {
				s.p.GetVM().DrainMicrotasks()
			}
		})
		if stopped != nil {
			err = stopped
		}
		if serr := c.settle(); err == nil {
			err = serr
		}
	})
	if err != nil {
		if opts.displayErrors {
			s.decorate(err, true)
		}
		return vm.Undefined, err
	}
	return result, nil
}

// thrownError is the exception behind an error of the engine's.
func thrownError(vmInst *vm.VM, err error) error {
	var exc vm.ExceptionError
	if errors.As(err, &exc) {
		value := exc.GetExceptionValue()
		return &simpleException{exception: value, message: value.Inspect()}
	}
	var rt *perrors.RuntimeError
	if errors.As(err, &rt) {
		if value, ok := rt.Thrown.(vm.Value); ok {
			return &simpleException{exception: value, message: value.Inspect()}
		}
	}
	var syn *perrors.SyntaxError
	if errors.As(err, &syn) {
		return simpleSyntaxError(vmInst, syn.Msg)
	}
	return err
}

// decorate puts the place an error comes from in front of its stack, when
// that is in the script, as Node does for errors that leave a vm script.
// Without withSource it only words the stack trace as Node does.
func (s *compiledScript) decorate(err error, withSource bool) {
	exc, ok := err.(vm.ExceptionError)
	if !ok {
		return
	}
	vmInst := s.p.GetVM()
	holder, state := vmInst.ErrorStackHolder(exc.GetExceptionValue())
	if state == nil {
		return
	}
	frames := state.Frames()
	if _, formatted := state.Value(); formatted || len(frames) == 0 || frames[0].FileName != s.origin.filename {
		return
	}
	at := frames[0]
	value, gerr := vmInst.GetProperty(holder, "stack")
	if gerr != nil || !value.IsString() {
		return
	}
	stack := value.ToString()
	// The engine reports an error made by "throw new" at the start of the
	// statement.
	text, offset := s.line(at.Line)
	was := fmt.Sprintf("%s:%d:%d)", at.FileName, at.Line, at.Column)
	if at.Column <= offset+1 {
		// No column recorded: the first statement of the line.
		at.Column = offset + 1 + len(text) - len(strings.TrimLeft(text, " \t"))
	}
	markAt := at.Column
	if at.Column-offset <= len(text) {
		if m := throwNew.FindString(text[at.Column-offset-1:]); m != "" {
			at.Column += len(m) - len("new")
			stack = strings.Replace(stack, was, fmt.Sprintf("%s:%d:%d)", at.FileName, at.Line, at.Column), 1)
		}
	}
	// Code outside functions has no name in Node's stack traces.
	stack = scriptFrame.ReplaceAllString(stack, "    at $1")
	if withSource {
		stack = s.excerpt(at.Line, markAt, 1) + "\n" + stack
	}
	state.SetValue(vm.NewString(stack))
}

var (
	throwNew    = regexp.MustCompile(`^throw\s+new\b`)
	scriptFrame = regexp.MustCompile(`(?m)^    at (?:<script>|module:noderati-vm-module:\d+) \((.*)\)$`)
)

// line is the text of the source line at a reported line number, and what
// was added to the columns in it.
func (s *compiledScript) line(number int) (text string, offset int) {
	number -= s.origin.lineOffset
	if lines := strings.Split(s.source, "\n"); number >= 1 && number <= len(lines) {
		text = strings.TrimRight(lines[number-1], "\r")
	}
	if number == 1 {
		offset = s.origin.columnOffset
	}
	return text, offset
}

// excerpt is the source line at a reported position, under the file's name
// and with a marker below it.
func (s *compiledScript) excerpt(line, column, width int) string {
	text, offset := s.line(line)
	column -= offset
	marker := strings.Repeat(" ", max(column-1, 0)) + strings.Repeat("^", max(width, 1))
	return fmt.Sprintf("%s:%d\n%s\n%s\n", s.origin.filename, line, text, marker)
}

// syntaxError is the SyntaxError for code that does not compile. source is
// the text it was found in, which starts linesBefore lines into the script.
func (s *compiledScript) syntaxError(err perrors.PaseratiError, source string, linesBefore int) error {
	exc := simpleSyntaxError(s.p.GetVM(), v8SyntaxMessage(err, source))
	value := exc.(*simpleException).exception
	_, state := s.p.GetVM().ErrorStackHolder(value)
	if state == nil {
		return exc
	}
	pos := err.Pos()
	line, column := pos.Line-linesBefore+s.origin.lineOffset, pos.Column
	if pos.Line-linesBefore == 1 {
		column += s.origin.columnOffset
	}
	width := 1
	if pos.EndPos > pos.StartPos && pos.EndPos <= len(source) && !strings.Contains(source[pos.StartPos:pos.EndPos], "\n") {
		width = pos.EndPos - pos.StartPos
	}
	if stack, gerr := s.p.GetVM().GetProperty(value, "stack"); gerr == nil && stack.IsString() {
		state.SetValue(vm.NewString(s.excerpt(line, column, width) + "\n" + stack.ToString()))
	}
	return exc
}

// v8SyntaxMessage words the parser's "x expected" errors as V8 does, which
// names what it found instead.
func v8SyntaxMessage(err perrors.PaseratiError, source string) string {
	message, at := err.Message(), err.Pos().StartPos
	if !strings.Contains(message, "expected") && !strings.Contains(message, "nexpected") || at < 0 || at > len(source) {
		return message
	}
	rest := strings.TrimLeftFunc(source[at:], unicode.IsSpace)
	if rest == "" {
		return "Unexpected end of input"
	}
	switch c := rest[0]; {
	case c == '"' || c == '\'':
		return "Unexpected string"
	case c == '`':
		return "Unexpected template string"
	case c >= '0' && c <= '9':
		return "Unexpected number"
	}
	if word := identifierStart.FindString(rest); word != "" {
		if slices.Contains(reservedWords, word) {
			return "Unexpected token '" + word + "'"
		}
		return "Unexpected identifier '" + word + "'"
	}
	return "Unexpected token '" + punctuator.FindString(rest) + "'"
}

var (
	identifierStart = regexp.MustCompile(`^[\p{L}_$][\p{L}\p{Nd}_$]*`)
	punctuator      = regexp.MustCompile(`^(?:>>>=|\.\.\.|===|!==|\*\*=|<<=|>>=|>>>|&&=|\|\|=|\?\?=|=>|==|!=|<=|>=|&&|\|\||\?\?|\?\.|\+\+|--|\+=|-=|\*=|/=|%=|&=|\|=|\^=|<<|>>|\*\*|.)`)
	reservedWords   = strings.Fields("break case catch class const continue debugger default delete do else enum export extends " +
		"false finally for function if import in instanceof new null return super switch this throw true try typeof var void while with")
)

// compileVMFunction is vm.compileFunction: a function with the given
// parameters and body, in whose scope are the members of each of extensions.
func compileVMFunction(p *driver.Paserati, body string, params []string, origin scriptOrigin, c *vmContext, extensions vm.Value) (fn vm.Value, err error) {
	s := &compiledScript{p: p, source: body, origin: origin}
	// The body and the parameters have to be complete by themselves.
	file := psource.NewSourceFile(filepath.Base(origin.filename), origin.filename, body)
	ps := parser.NewParser(lexer.NewLexerWithSource(file))
	ps.SetDisallowModuleSyntax(true)
	ps.SetAllowTopLevelReturn(true)
	ps.SetAllowNewTarget(true)
	if _, errs := ps.ParseProgram(); len(errs) > 0 {
		return vm.Undefined, s.syntaxError(errs[0], body, 0)
	}
	list := strings.Join(params, ",")
	if _, errs := parser.NewParser(lexer.NewLexer("(function (" + list + "\n) {})")).ParseProgram(); len(errs) > 0 {
		return vm.Undefined, simpleSyntaxError(p.GetVM(), errs[0].Message())
	}

	const scope = "__vm_extensions__"
	text := "(function (" + list + ") {\n" + body + "\n})"
	count := 0
	if extensions.Type() == vm.TypeArray {
		count = extensions.AsArray().Length()
	}
	if count > 0 {
		var with strings.Builder
		for i := range count {
			fmt.Fprintf(&with, "with (%s[%d]) ", scope, i)
		}
		text = "(function (" + scope + ") { " + with.String() + "return " + text + "})"
	}
	prog, errs := s.parse(text)
	if len(errs) > 0 {
		return vm.Undefined, s.syntaxError(errs[0], text, 1)
	}
	chunk, errs := p.CompileProgramAsScript(prog)
	if len(errs) > 0 {
		return vm.Undefined, s.syntaxError(errs[0], text, 1)
	}
	relocateChunk(chunk, origin, 2)
	s.setImporter(chunk)

	vmInst := p.GetVM()
	c.in(func() {
		p.SyncGlobalNamesFromCompiler()
		if err = c.settle(); err != nil {
			return
		}
		var errs []perrors.PaseratiError
		if fn, errs = vmInst.Interpret(chunk); len(errs) > 0 {
			err = thrownError(vmInst, errs[0])
			return
		}
		if count > 0 {
			fn, err = vmInst.Call(fn, vm.Undefined, []vm.Value{extensions})
		}
	})
	return fn, err
}
