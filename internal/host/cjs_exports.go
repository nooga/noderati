package host

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// cjs_exports.go finds the names a CommonJS file exports, without running
// it. An ES module's imports are bound before any code runs, so these are
// the names it can import besides the default. Which patterns count is
// Node's choice, and code depends on it in both directions: a missed name is
// a SyntaxError in the importer, and an extra one reads a property (perhaps
// a getter that warns) that Node leaves alone.
//
// The patterns are assignments to exports.x and exports['x'], object
// literals and require() calls assigned to module.exports, defineProperty
// with a plain value or a getter that returns a member, and the re-export
// loops TypeScript and Babel generate.

type jsTokenKind byte

const (
	jsWord jsTokenKind = iota // identifier, keyword or number
	jsStr                     // text is the string's value
	jsPunct
	jsOther // regular expression or template text
)

type jsToken struct {
	kind  jsTokenKind
	text  string
	depth int // how many brackets enclose it
}

// scanJS splits source into tokens, dropping comments. It stops quietly at
// the first thing it cannot make sense of.
func scanJS(source string) []jsToken {
	type bracket struct {
		open     string
		regexpOK bool // a / after the closing bracket starts a regexp
		template bool // the bracket is a template's ${
	}
	var (
		toks  []jsToken
		stack []bracket
		i     int
	)
	add := func(kind jsTokenKind, text string) {
		toks = append(toks, jsToken{kind, text, len(stack)})
	}
	regexpOK := true
	// template skips template text from i up to its end or its next ${.
	template := func() {
		for i < len(source) {
			switch {
			case source[i] == '\\':
				i += 2
			case source[i] == '`':
				i++
				add(jsOther, "`")
				regexpOK = false
				return
			case strings.HasPrefix(source[i:], "${"):
				i += 2
				add(jsPunct, "${")
				stack = append(stack, bracket{open: "{", template: true})
				regexpOK = true
				return
			default:
				i++
			}
		}
	}
	for i < len(source) {
		c := source[i]
		switch {
		case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\v' || c == '\f':
			i++
		case strings.HasPrefix(source[i:], "//"):
			end := strings.IndexByte(source[i:], '\n')
			if end < 0 {
				return toks
			}
			i += end
		case strings.HasPrefix(source[i:], "/*"):
			end := strings.Index(source[i+2:], "*/")
			if end < 0 {
				return toks
			}
			i += end + 4
		case c == '"' || c == '\'':
			start := i
			for i++; i < len(source) && source[i] != c; i++ {
				if source[i] == '\\' {
					i++
				} else if source[i] == '\n' {
					return toks
				}
			}
			if i >= len(source) {
				return toks
			}
			i++
			if value, ok := jsStrValue(source[start+1 : i-1]); ok {
				add(jsStr, value)
			} else {
				add(jsOther, "")
			}
			regexpOK = false
		case c == '`':
			i++
			template()
		case c == '/' && regexpOK:
			inClass := false
			for i++; i < len(source) && (source[i] != '/' || inClass); i++ {
				switch source[i] {
				case '\\':
					i++
				case '[':
					inClass = true
				case ']':
					inClass = false
				case '\n':
					return toks
				}
			}
			i++
			add(jsOther, "/")
			regexpOK = false
		case c == '(' || c == '[' || c == '{':
			b := bracket{open: string(c)}
			if len(toks) == 0 {
				b.regexpOK = c == '{'
			} else {
				prev := toks[len(toks)-1]
				switch c {
				case '(':
					b.regexpOK = prev.kind == jsWord && slices.Contains([]string{"if", "while", "for", "with"}, prev.text)
				case '{':
					b.regexpOK = prev.kind == jsPunct && slices.Contains([]string{")", ";", "{", "}", "=>"}, prev.text) ||
						prev.kind == jsWord && slices.Contains([]string{"else", "do", "try", "finally"}, prev.text)
				}
			}
			add(jsPunct, string(c))
			stack = append(stack, b)
			regexpOK = true
			i++
		case c == ')' || c == ']' || c == '}':
			if len(stack) == 0 {
				return toks
			}
			b := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			i++
			if b.template {
				template()
				continue
			}
			add(jsPunct, string(c))
			regexpOK = b.regexpOK
		case strings.HasPrefix(source[i:], "..."):
			add(jsPunct, "...")
			regexpOK = true
			i += 3
		case c == '=' || c == '!' || c == '&' || c == '|' || c == '+' || c == '-':
			start := i
			for i < len(source) && i-start < 3 && (source[i] == c || source[i] == '=' || source[i] == '>') {
				i++
			}
			text := source[start:i]
			add(jsPunct, text)
			regexpOK = text != "++" && text != "--"
		default:
			r, size := utf8.DecodeRuneInString(source[i:])
			if !isJSWordRune(r) {
				if !unicode.IsSpace(r) && r != '\ufeff' {
					add(jsPunct, string(r))
					regexpOK = true
				}
				i += size
				continue
			}
			start := i
			for i < len(source) {
				if r, size = utf8.DecodeRuneInString(source[i:]); !isJSWordRune(r) {
					break
				}
				i += size
			}
			word := source[start:i]
			member := len(toks) > 0 && toks[len(toks)-1].text == "." && toks[len(toks)-1].kind == jsPunct
			add(jsWord, word)
			regexpOK = !member && slices.Contains([]string{"return", "typeof", "case", "in", "of", "delete", "void",
				"throw", "new", "do", "else", "instanceof", "yield", "await"}, word)
		}
	}
	return toks
}

func isJSWordRune(r rune) bool {
	return r == '$' || r == '_' || r == '\u200c' || r == '\u200d' ||
		r != utf8.RuneError && (unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Mc, r) || unicode.Is(unicode.Nl, r))
}

func isJSIdentifier(tok jsToken) bool {
	return tok.kind == jsWord && (tok.text[0] < '0' || tok.text[0] > '9')
}

// jsStrValue decodes the inside of a string literal. A string with half
// of a surrogate pair is not well formed, and so not a possible export name.
func jsStrValue(raw string) (string, bool) {
	if !strings.Contains(raw, "\\") {
		return raw, true
	}
	var b strings.Builder
	var high rune
	write := func(r rune) bool {
		switch {
		case high != 0:
			if r < 0xdc00 || r > 0xdfff {
				return false
			}
			b.WriteRune((high-0xd800)<<10 + (r - 0xdc00) + 0x10000)
			high = 0
		case r >= 0xd800 && r <= 0xdbff:
			high = r
		case r >= 0xdc00 && r <= 0xdfff:
			return false
		default:
			b.WriteRune(r)
		}
		return true
	}
	hex := func(digits string) bool {
		n, err := strconv.ParseUint(digits, 16, 32)
		return err == nil && n <= unicode.MaxRune && write(rune(n))
	}
	for i := 0; i < len(raw); {
		if raw[i] != '\\' {
			r, size := utf8.DecodeRuneInString(raw[i:])
			if !write(r) {
				return "", false
			}
			i += size
			continue
		}
		if i+1 >= len(raw) {
			return "", false
		}
		c, rest := raw[i+1], raw[i+2:]
		i += 2
		ok := true
		switch {
		case c == 'u' && strings.HasPrefix(rest, "{"):
			end := strings.IndexByte(rest, '}')
			if end < 0 {
				return "", false
			}
			ok = hex(rest[1:end])
			i += end + 1
		case c == 'u' && len(rest) >= 4:
			ok = hex(rest[:4])
			i += 4
		case c == 'x' && len(rest) >= 2:
			ok = hex(rest[:2])
			i += 2
		case c == '\n':
		case strings.IndexByte("nrtbfv0", c) >= 0:
			ok = write(rune("\n\r\t\b\f\v\x00"[strings.IndexByte("nrtbfv0", c)]))
		default:
			ok = write(rune(c))
		}
		if !ok {
			return "", false
		}
	}
	return b.String(), high == 0
}

// cjsExportScan is what one CommonJS file exports: names of its own, and the
// modules whose names it passes on.
type cjsExportScan struct {
	names     []string
	reexports []string
}

func scanCJSExports(source string) cjsExportScan {
	s := cjsScanner{toks: scanJS(source), required: map[string]string{}}
	s.scan()
	return cjsExportScan{s.names, append(s.assigned, s.starred...)}
}

type cjsScanner struct {
	toks     []jsToken
	names    []string
	assigned []string          // from the last assignment to module.exports
	starred  []string          // from export-star helpers and loops
	required map[string]string // variable -> what it was set to require()
}

func (s *cjsScanner) addName(name string) {
	if !slices.Contains(s.names, name) {
		s.names = append(s.names, name)
	}
}

// at reports whether the tokens from i on are these. "$id" stands for any
// identifier and "$str" for any string.
func (s *cjsScanner) at(i int, want ...string) bool {
	if i < 0 || i+len(want) > len(s.toks) {
		return false
	}
	for n, w := range want {
		tok := s.toks[i+n]
		switch w {
		case "$id":
			if !isJSIdentifier(tok) {
				return false
			}
		case "$str":
			if tok.kind != jsStr {
				return false
			}
		default:
			if tok.kind != jsWord && tok.kind != jsPunct || tok.text != w {
				return false
			}
		}
	}
	return true
}

// exportsObject is the index after an expression naming the exports object
// at i: exports, or module.exports.
func (s *cjsScanner) exportsObject(i int) (int, bool) {
	if i > 0 && s.at(i-1, ".") {
		return i, false
	}
	if s.at(i, "exports") {
		return i + 1, true
	}
	if s.at(i, "module", ".", "exports") {
		return i + 3, true
	}
	return i, false
}

func (s *cjsScanner) scan() {
	for i := range s.toks {
		if s.toks[i].kind != jsWord {
			continue
		}
		if next, ok := s.exportsObject(i); ok {
			switch {
			case s.at(next, ".", "$id", "="):
				s.addName(s.toks[next+1].text)
			case s.at(next, "[", "$str", "]", "="):
				s.addName(s.toks[next+1].text)
			case next == i+3 && s.at(next, "="):
				s.assigned = nil
				if s.at(next+1, "{") {
					s.objectLiteral(next + 2)
				} else if s.at(next+1, "require", "(", "$str", ")") {
					s.assigned = append(s.assigned, s.toks[next+3].text)
				}
			}
			continue
		}
		switch {
		case s.at(i, "Object", ".", "defineProperty", "("):
			s.defineProperty(i + 4)
		case s.toks[i].depth > 0:
			// The rest only counts at the top level.
		case s.at(i, "__exportStar", "(", "require", "(", "$str", ")"), s.at(i, "__export", "(", "require", "(", "$str", ")"):
			s.starred = append(s.starred, s.toks[i+4].text)
		case s.at(i, "$id", "=", "require", "(", "$str", ")"):
			s.required[s.toks[i].text] = s.toks[i+4].text
		case s.at(i, "$id", "=", "$id", "(", "require", "(", "$str", ")"):
			s.required[s.toks[i].text] = s.toks[i+6].text
		case s.at(i, "Object", ".", "keys", "(", "$id", ")", ".", "forEach", "(", "function", "(", "$id", ")", "{"):
			if from, ok := s.required[s.toks[i+4].text]; ok && s.copiesExports(i+14, s.toks[i+4].text, s.toks[i+11].text) {
				s.starred = append(s.starred, from)
			}
		}
	}
}

// objectLiteral reads the names of module.exports = { ... } from i, just
// inside the brace, for as long as the values are plain identifiers.
func (s *cjsScanner) objectLiteral(i int) {
	for {
		switch {
		case s.at(i, "...", "require", "(", "$str", ")"):
			s.assigned = append(s.assigned, s.toks[i+3].text)
			i += 5
		case s.at(i, "get", "$id"):
			return
		case s.at(i, "$id", ":", "$id"), s.at(i, "$str", ":", "$id"):
			s.addName(s.toks[i].text)
			i += 3
		case s.at(i, "$id") && !s.at(i, "$id", ":"):
			s.addName(s.toks[i].text)
			i++
		default:
			return
		}
		if !s.at(i, ",") {
			return
		}
		i++
	}
}

// defineProperty reads the arguments of Object.defineProperty from i.
func (s *cjsScanner) defineProperty(i int) {
	i, ok := s.exportsObject(i)
	if !ok || !s.at(i, ",", "$str", ",", "{") {
		return
	}
	name := s.toks[i+1].text
	i += 4
	if s.at(i, "enumerable", ":", "true", ",") {
		i += 4
	} else if s.at(i, "enumerable", ":", "!", "0", ",") {
		i += 5
	}
	switch {
	case s.at(i, "value", ":"):
		s.addName(name)
		return
	case s.at(i, "get", "(", ")", "{"):
		i += 4
	case s.at(i, "get", ":", "function", "(", ")", "{"):
		i += 6
	case s.at(i, "get", ":", "function", "$id", "(", ")", "{"):
		i += 7
	default:
		return
	}
	if !s.at(i, "return", "$id") {
		return
	}
	switch i += 2; {
	case s.at(i, ".", "$id"):
		i += 2
	case s.at(i, "[", "$str", "]"):
		i += 3
	default:
		return
	}
	if s.at(i, ";") {
		i++
	}
	if s.at(i, "}") {
		s.addName(name)
	}
}

// copiesExports reports whether the loop body from i copies from[key], for
// every key but the default, to the exports object.
func (s *cjsScanner) copiesExports(i int, from, key string) bool {
	if !s.at(i, "if", "(", key) || !s.at(i+3, "===", "$str") && !s.at(i+3, "!==", "$str") || s.toks[i+4].text != "default" {
		return false
	}
	depth := s.toks[i].depth
	for ; i < len(s.toks) && s.toks[i].depth >= depth; i++ {
		if s.at(i, "exports", "[", key, "]", "=", from, "[", key, "]") ||
			s.at(i, "Object", ".", "defineProperty", "(", "exports", ",", key, ",", "{") {
			return true
		}
	}
	return false
}

// cjsExportNames is every name the CommonJS module at path can be imported
// by, the ones it passes on from other CommonJS modules included.
func (l *cjsLoader) cjsExportNames(path, source string) []string {
	seen := map[string]bool{path: true}
	var names []string
	var visit func(path, source string)
	visit = func(path, source string) {
		scan := scanCJSExports(source)
		for _, name := range scan.names {
			if name != "default" && name != "module.exports" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		for _, specifier := range scan.reexports {
			if isBuiltinSpecifier(specifier) {
				continue
			}
			found, err := l.resolveCJS(specifier, path, nil)
			if err != nil || seen[found] {
				continue
			}
			seen[found] = true
			data, err := os.ReadFile(found)
			if err != nil {
				continue
			}
			if text := StripShebang(string(data)); cjsFormat(found, text) == "commonjs" {
				visit(found, text)
			}
		}
	}
	visit(path, source)
	return names
}
