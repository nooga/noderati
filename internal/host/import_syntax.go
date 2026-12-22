package host

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nooga/paserati/pkg/lexer"
	"github.com/nooga/paserati/pkg/parser"
)

// import_syntax.go knows what a module's own import and export declarations
// ask for. The engine tells a resolver only the specifier.

// importedName is one name a declaration takes from another module.
type importedName struct {
	imported string
	local    string
	oneLine  bool // the whole declaration is on one line
}

// importSyntax describes a module's import and export ... from declarations
// by specifier. A specifier that only has a namespace or a bare import is
// there with no names. Type-only imports, which the engine also makes out of
// JSDoc comments, are left out.
type importSyntax struct {
	source     string
	lines      map[string]int // where the specifier is first imported
	names      map[string][]importedName
	attributes map[string]map[string]string
}

// staticImports parses the module at fromPath. Modules never change once
// loaded, so it does that once.
func (l *cjsLoader) staticImports(fromPath string) *importSyntax {
	if known, ok := l.importSyntax[fromPath]; ok {
		return known
	}
	found := &importSyntax{lines: map[string]int{}, names: map[string][]importedName{}, attributes: map[string]map[string]string{}}
	if l.importSyntax == nil {
		l.importSyntax = map[string]*importSyntax{}
	}
	l.importSyntax[fromPath] = found
	source, ok := l.evalSources[fromPath]
	if !ok {
		var err error
		if _, source, err = l.readURL(moduleURL(fromPath)); err != nil {
			return found
		}
	}
	source = StripShebang(source)
	found.source = source
	prog, _ := parser.NewParser(lexer.NewLexer(source)).ParseProgram()
	if prog == nil {
		return found
	}
	add := func(token *lexer.Token, source *parser.StringLiteral, typeOnly bool, attributes map[string]string, names ...importedName) {
		if source == nil || typeOnly {
			return
		}
		if token != nil && found.lines[source.Value] == 0 {
			found.lines[source.Value] = token.Line
		}
		found.names[source.Value] = append(found.names[source.Value], names...)
		if len(attributes) > 0 {
			found.attributes[source.Value] = attributes
		}
	}
	for _, stmt := range prog.Statements {
		switch s := stmt.(type) {
		case *parser.ImportDeclaration:
			oneLine := s.Token != nil && s.Source != nil && s.Source.Token != nil && s.Token.Line == s.Source.Token.Line
			var names []importedName
			for _, sp := range s.Specifiers {
				switch is := sp.(type) {
				case *parser.ImportDefaultSpecifier:
					names = append(names, importedName{imported: "default"})
				case *parser.ImportNamedSpecifier:
					if is.IsTypeOnly || s.IsTypeOnly {
						continue
					}
					name := importedName{imported: is.Imported.Value, oneLine: oneLine}
					if is.Local != nil {
						name.local = is.Local.Value
					}
					names = append(names, name)
				}
			}
			add(s.Token, s.Source, s.IsTypeOnly, s.Attributes, names...)
		case *parser.ExportNamedDeclaration:
			var names []importedName
			for _, sp := range s.Specifiers {
				if es, ok := sp.(*parser.ExportNamedSpecifier); ok {
					switch n := es.Local.(type) {
					case *parser.Identifier:
						names = append(names, importedName{imported: n.Value})
					case *parser.StringLiteral:
						names = append(names, importedName{imported: n.Value})
					}
				}
			}
			add(s.Token, s.Source, s.IsTypeOnly, s.Attributes, names...)
		case *parser.ExportAllDeclaration:
			add(s.Token, s.Source, s.IsTypeOnly, s.Attributes)
		}
	}
	return found
}

// importAttributes is the attributes specifier is statically imported with.
// Those of an import() call are not known to the host.
func (l *cjsLoader) importAttributes(fromPath, specifier string) map[string]string {
	if fromPath == "" || fromPath == "." {
		return nil
	}
	return l.staticImports(fromPath).attributes[specifier]
}

// checkCJSNames is the SyntaxError for an import of a name that the CommonJS
// module mod does not visibly export, nil when all are there. TypeScript
// importers are let off: a name they import can turn out to be a type.
func (l *cjsLoader) checkCJSNames(mod *esmModule, specifier, fromPath string) error {
	if mod.cjsNames == nil || fromPath == "." || tsImporter(moduleURL(fromPath)) {
		return nil
	}
	names := l.staticImports(fromPath).names[specifier]
	missing := slices.IndexFunc(names, func(n importedName) bool { return !slices.Contains(mod.cjsNames, n.imported) })
	if missing < 0 {
		return nil
	}
	msg := fmt.Sprintf("Named export '%s' not found. The requested module '%s' is a CommonJS module, "+
		"which may not support all module.exports as named exports.\n"+
		"CommonJS modules can always be imported via the default export, for example using:\n\n"+
		"import pkg from '%[2]s';\n", names[missing].imported, specifier)
	if names[missing].oneLine {
		var parts []string
		for _, n := range names {
			switch {
			case n.imported == "default":
			case n.local == "" || n.local == n.imported:
				parts = append(parts, n.imported)
			default:
				parts = append(parts, n.imported+": "+n.local)
			}
		}
		msg += "const { " + strings.Join(parts, ", ") + " } = pkg;\n"
	}
	return &moduleError{ctor: "SyntaxError", message: msg}
}
