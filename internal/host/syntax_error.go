package host

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"github.com/nooga/paserati/pkg/driver"
	perrors "github.com/nooga/paserati/pkg/errors"
	"github.com/nooga/paserati/pkg/vm"
)

// syntax_error.go makes the SyntaxError for code that does not compile what
// it is in Node: V8's message, and the place in front of the stack.

// locatedSyntaxError is the SyntaxError for err, which the engine found in
// source. That starts linesBefore lines into the code origin tells about.
func locatedSyntaxError(vmInst *vm.VM, err perrors.PaseratiError, source string, origin scriptOrigin, linesBefore int) error {
	message := v8SyntaxMessage(err, source)
	exc := simpleSyntaxError(vmInst, message)
	value := exc.(*simpleException).exception
	_, state := vmInst.ErrorStackHolder(value)
	pos := err.Pos()
	lines := strings.Split(source, "\n")
	if state == nil || pos.Line < 1 {
		return exc
	}
	width := 1
	if pos.Line > len(lines) || message == "Unexpected end of input" {
		// At the end, which is where V8 has the last, empty line.
		pos.Line, pos.Column, width = len(lines), 1, 0
	}
	if pos.EndPos > pos.StartPos && pos.EndPos <= len(source) && !strings.Contains(source[pos.StartPos:pos.EndPos], "\n") {
		width = pos.EndPos - pos.StartPos
	}
	if stack, gerr := vmInst.GetProperty(value, "stack"); gerr == nil && stack.IsString() {
		excerpt := excerptOf(origin.filename, strings.TrimRight(lines[pos.Line-1], "\r"), pos.Line-linesBefore+origin.lineOffset, pos.Column, width)
		state.SetValue(vm.NewString(excerpt + "\n" + stack.ToString()))
	}
	return exc
}

// excerptOf shows text, a line of a file, with a marker below the column.
func excerptOf(filename, text string, line, column, width int) string {
	marker := strings.Repeat(" ", max(column-1, 0)) + strings.Repeat("^", width)
	return fmt.Sprintf("%s:%d\n%s\n%s\n", filename, line, text, marker)
}

// cjsWrapper goes around the source of a CommonJS module. There is no newline
// at its end, so the line numbers are the file's own.
const (
	cjsWrapper    = "(function (exports, require, module, __filename, __dirname) {"
	cjsWrapperEnd = "\n})"
)

// cjsSyntaxError is the SyntaxError for the source of a CommonJS module, found
// in it with the wrapper around it.
func cjsSyntaxError(vmInst *vm.VM, err perrors.PaseratiError, source, filename string) error {
	return locatedSyntaxError(vmInst, unwrapped{err, len(cjsWrapper), len(source)}, source, scriptOrigin{filename: filename}, 0)
}

// unwrapped is an error in wrapped source, with the position it has in the
// source without the wrapper.
type unwrapped struct {
	perrors.PaseratiError
	before, size int
}

func (e unwrapped) Pos() perrors.Position {
	pos := e.PaseratiError.Pos()
	if pos.Line == 1 {
		pos.Column = max(pos.Column-e.before, 1)
	}
	pos.StartPos = min(max(pos.StartPos-e.before, 0), e.size)
	pos.EndPos = min(max(pos.EndPos-e.before, 0), e.size)
	return pos
}

// asSyntaxError is the SyntaxError to throw for an error the engine reported
// instead of throwing: one that kept the program, or a module of it, from
// compiling. source is the program's, for an error that does not name a file.
func asSyntaxError(p *driver.Paserati, err error, source string) (exc *notCompiledError, ok bool) {
	if exc, ok = err.(*notCompiledError); ok {
		return exc, true
	}
	if _, thrown := err.(vm.ExceptionError); thrown {
		return nil, false
	}
	var found perrors.PaseratiError
	var syn *perrors.SyntaxError
	var comp *perrors.CompileError
	switch {
	case errors.As(err, &syn):
		found = syn
	case errors.As(err, &comp) && !comp.Resolution:
		found = comp
	default:
		return nil, false
	}
	name := ""
	if src := found.Pos().Source; src != nil {
		name, source = src.Path, src.Content
	}
	if strings.HasPrefix(name, "/") {
		name = pathToFileHref(modulePathOf(name))
	}
	return &notCompiledError{newModuleThrow(locatedSyntaxError(p.GetVM(), found, source, scriptOrigin{filename: name}, 0))}, true
}

// notCompiledError is what asSyntaxError made of the engine's error.
type notCompiledError struct{ *moduleThrow }

// v8SyntaxMessage words the parser's errors as V8 does. It names what it
// found where the parser says what it expected.
func v8SyntaxMessage(err perrors.PaseratiError, source string) string {
	message, at := strings.TrimPrefix(err.Message(), "SyntaxError: "), err.Pos().StartPos
	for _, m := range v8Messages {
		if strings.Contains(message, m.engine) {
			return m.v8
		}
	}
	if !strings.Contains(message, "expected") && !strings.Contains(message, "nexpected") || at < 0 || at > len(source) {
		return message
	}
	rest := strings.TrimLeftFunc(source[at:], unicode.IsSpace)
	if message == "',' expected." && inCall(source[:at]) {
		return "missing ) after argument list"
	}
	if constName.MatchString(source[:at]) {
		return "Missing initializer in const declaration"
	}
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

// v8Messages are V8's words for errors of the engine that say the same.
var v8Messages = []struct{ engine, v8 string }{
	{"invalid argument for prefix", "Invalid left-hand side expression in prefix operation"},
	{"invalid argument for postfix", "Invalid left-hand side expression in postfix operation"},
	{"invalid left-hand side in assignment", "Invalid left-hand side in assignment"},
	{"'const' declarations must be initialized", "Missing initializer in const declaration"},
	{"Unterminated string literal", "Invalid or unexpected token"},
}

// inCall reports whether the innermost bracket open at the end of source is
// that of a call's arguments.
func inCall(source string) bool {
	depth := 0
	for i := len(source) - 1; i >= 0; i-- {
		switch source[i] {
		case ')', ']', '}':
			depth++
		case '(', '[', '{':
			if depth--; depth >= 0 {
				continue
			}
			before := lastWord.FindStringSubmatch(source[:i])
			return source[i] == '(' && before != nil && !slices.Contains(reservedWords, before[2]) &&
				!functionWord.MatchString(before[1])
		}
	}
	return false
}

var (
	// lastWord is what a call's bracket comes after: a name, or the end of
	// another expression.
	lastWord        = regexp.MustCompile(`^((?s:.*?))([\p{L}\p{Nd}_$]+|[)\]])\s*$`)
	constName       = regexp.MustCompile(`\bconst\s+[\p{L}_$][\p{L}\p{Nd}_$]*\s*$`)
	functionWord    = regexp.MustCompile(`\bfunction\b[\s*]*$`)
	identifierStart = regexp.MustCompile(`^[\p{L}_$][\p{L}\p{Nd}_$]*`)
	punctuator      = regexp.MustCompile(`^(?:>>>=|\.\.\.|===|!==|\*\*=|<<=|>>=|>>>|&&=|\|\|=|\?\?=|=>|==|!=|<=|>=|&&|\|\||\?\?|\?\.|\+\+|--|\+=|-=|\*=|/=|%=|&=|\|=|\^=|<<|>>|\*\*|.)`)
	reservedWords   = strings.Fields("break case catch class const continue debugger default delete do else enum export extends " +
		"false finally for function if import in instanceof new null return super switch this throw true try typeof var void while with")
)
