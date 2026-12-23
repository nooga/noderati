package main

import (
	"fmt"
	"io"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/nooga/noderati/internal/host"
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/errors"
	"github.com/nooga/paserati/pkg/vm"
)

func main() {
	host.EnsureStdio()
	watchParent()
	if addr := os.Getenv("NODERATI_PPROF"); addr != "" {
		go func() {
			_ = http.ListenAndServe(addr, nil)
		}()
	}

	cli := parseNodeArgs(os.Args[1:])
	// NODE_OPTIONS count as if given first on the command line, but stay
	// out of process.execArgv.
	env := parseNodeArgs(host.SplitNodeOptions(os.Getenv("NODE_OPTIONS")))
	cli.conditions = append(env.conditions, cli.conditions...)
	cli.requires = append(env.requires, cli.requires...)
	cli.loaders = append(env.loaders, cli.loaders...)
	cli.imports = append(env.imports, cli.imports...)
	if cli.inputType == "" {
		cli.inputType = env.inputType
	}
	host.ExecArgv = cli.execArgv
	host.NodeOptions = env.execArgv
	host.UserConditions = cli.conditions
	startMemoryGuard(cli.execArgv)
	if cli.usage == "" {
		cli.usage = conflictingOptions(append(env.execArgv, cli.execArgv...))
	}
	if cli.usage != "" {
		fmt.Fprintf(os.Stderr, "%s: %s\n", os.Args[0], cli.usage)
		os.Exit(9)
	}

	execPath, err := os.Executable()
	if err != nil {
		execPath = os.Args[0]
	}

	switch {
	case cli.hasTestFlag() && !cli.hasEval:
		// `noderati --test [patterns]`: node:test's CLI, which runs each
		// matching file in a child process.
		patterns := cli.rest
		if cli.script != "" {
			patterns = append([]string{cli.script}, cli.rest...)
		}
		const src = `import { __cliMain } from "node:test"; await __cliMain(process.argv.slice(1));`
		os.Exit(runSource(execPath, "[test]", src, patterns, nodeArgs{}))
	case cli.interactive() && cli.script == "":
		// -i: the REPL even when stdin is not a terminal, after any -e code.
		os.Exit(runREPL(execPath, cli))
	case cli.hasEval:
		os.Exit(runSource(execPath, "[eval]", cli.eval, cli.rest, cli))
	case cli.script != "" && cli.script != "-":
		os.Exit(runFile(execPath, cli))
	default:
		os.Exit(runREPL(execPath, cli))
	}
}

func (n nodeArgs) interactive() bool {
	for _, a := range n.execArgv {
		if a == "-i" || a == "--interactive" {
			return true
		}
	}
	return false
}

type nodeArgs struct {
	execArgv   []string
	conditions []string
	requires   []string
	loaders    []string
	imports    []string
	inputType  string
	entryURL   bool
	check      bool
	eval       string
	hasEval    bool
	print      bool
	script     string
	rest       []string
	usage      string // what is wrong with the command line, if anything
}

func (n nodeArgs) hasTestFlag() bool {
	for _, a := range n.execArgv {
		if a == "--test" {
			return true
		}
	}
	return false
}

// nodeValueOptions are Node CLI options whose value may come as the next
// argument ("--conditions dev") rather than after "=".
var nodeValueOptions = map[string]bool{
	"-C": true, "--conditions": true, "-r": true, "--require": true, "--import": true,
	"--loader": true, "--experimental-loader": true, "--input-type": true, "--title": true,
	"--env-file": true, "--inspect-port": true, "--redirect-warnings": true,
	"--unhandled-rejections": true, "--diagnostic-dir": true, "--watch-path": true,
	"--test-reporter": true, "--test-reporter-destination": true, "--test-name-pattern": true,
	"--test-skip-pattern": true, "--test-concurrency": true, "--test-timeout": true,
	"--test-isolation": true, "--test-shard": true, "--test-rerun-failures": true,
	"--test-random-seed": true, "--test-global-setup": true,
	"--stack-trace-limit": true, "--max-http-header-size": true, "--tls-cipher-list": true, "--tls-keylog": true, "--dns-result-order": true,
}

// conflictingOptions names the first two options that cannot be used together.
func conflictingOptions(args []string) string {
	for _, pair := range [][2]string{{"--tls-min-v1.3", "--tls-max-v1.2"},
		{"--use-openssl-ca", "--use-system-ca"}, {"--use-openssl-ca", "--use-bundled-ca"}} {
		if slices.Contains(args, pair[0]) && slices.Contains(args, pair[1]) {
			return fmt.Sprintf("either %s or %s can be used, not both", pair[0], pair[1])
		}
	}
	return ""
}

// parseNodeArgs follows Node's own command line shape: options first
// (collected as process.execArgv), then the script, then the script's
// own arguments, which are never interpreted.
func parseNodeArgs(args []string) nodeArgs {
	var out nodeArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		dashes := a == "--"
		if dashes || !strings.HasPrefix(a, "-") || a == "-" {
			rest := args[i:]
			if dashes {
				rest = args[i+1:]
			}
			// With -e there is no script: what is left is its arguments.
			if !out.hasEval && len(rest) > 0 {
				out.script, rest = rest[0], rest[1:]
			}
			out.rest = rest
			return out
		}
		name, value, hasValue := strings.Cut(a, "=")
		switch name {
		case "-e", "--eval", "-p", "--print", "-pe":
			out.print = out.print || name != "-e" && name != "--eval"
			if !hasValue && i+1 < len(args) && !(name != "-e" && name != "--eval" && strings.HasPrefix(args[i+1], "-")) {
				i++
				value, hasValue = args[i], true
			}
			if hasValue {
				out.eval, out.hasEval = value, true
			}
			continue
		}
		out.execArgv = append(out.execArgv, a)
		if !hasValue && nodeValueOptions[name] {
			if i+1 == len(args) {
				out.usage = name + " requires an argument"
				return out
			}
			i++
			value = args[i]
			out.execArgv = append(out.execArgv, value)
		}
		switch name {
		case "-C", "--conditions":
			out.conditions = append(out.conditions, value)
		case "-r", "--require":
			out.requires = append(out.requires, value)
		case "--loader", "--experimental-loader":
			out.loaders = append(out.loaders, value)
		case "--import":
			out.imports = append(out.imports, value)
		case "--input-type":
			out.inputType = value
			switch value {
			case "module", "commonjs", "module-typescript", "commonjs-typescript":
			default:
				out.usage = `--input-type must be "module", "commonjs", "module-typescript" or "commonjs-typescript"`
			}
		case "--trace-require-module":
			if hasValue && value != "all" && value != "no-node-modules" {
				out.usage = "invalid value for --trace-require-module"
			}
		case "--entry-url", "--experimental-entry-url":
			out.entryURL = true
		case "-c", "--check":
			out.check = true
		}
	}
	return out
}

func newHost(argv []string) *driver.Paserati {
	return host.New(argv)
}

// runSource runs -e/-p code or a script piped on stdin. Like Node: code
// with import/export runs as an ES module, anything else as a script
// with CommonJS's require/module/exports globals, unless --input-type says.
func runSource(execPath, name, source string, rest []string, cli nodeArgs) int {
	// Node's process.argv for -e/-p is [execPath, ...args]: the flag and
	// the source aren't part of it.
	argv := append([]string{execPath}, rest...)
	p := newHost(argv)
	p.SetSkipTypeCheck(true)
	esm := host.IsESMEntry(name+".js", source)
	if cli.inputType != "" {
		esm = strings.HasPrefix(cli.inputType, "module")
		if esm && cli.print {
			return end(p, host.EntryError(p, "ERR_EVAL_ESM_CANNOT_PRINT", "--print cannot be used with ESM input"), "")
		}
	}
	if esm && name == "[eval]" {
		name = "[eval1]" // as Node names it
	}
	if errs := host.Preload(p, cli.requires, cli.loaders, cli.imports); len(errs) > 0 {
		return end(p, errs, "")
	}
	val, errs := host.RunEvalSource(p, name, source, esm)
	if len(errs) == 0 && cli.print && val != vm.Undefined {
		fmt.Println(val.Inspect())
	}
	return end(p, errs, source)
}

// end reports what stopped the program, if anything did, or runs the event
// loop to completion. It returns the status to exit with.
func end(p *driver.Paserati, errs []errors.PaseratiError, source string) int {
	if carryOn, status := host.ReportFatal(p, errs, source); !carryOn {
		return status
	}
	return host.Finish(p)
}

func runFile(execPath string, cli nodeArgs) int {
	script := cli.script
	if !cli.entryURL {
		if abs, err := filepath.Abs(script); err == nil {
			script = abs
		}
	}
	p := newHost(append([]string{execPath, script}, cli.rest...))
	// Native builtins (variadic Go funcs) and npm JS are not fully typed yet.
	p.SetSkipTypeCheck(true)
	if cli.inputType != "" {
		return end(p, host.EntryError(p, "ERR_INPUT_TYPE_NOT_ALLOWED",
			"--input-type can only be used with string input via --eval, --print, or STDIN"), "")
	}
	if errs := host.Preload(p, cli.requires, cli.loaders, cli.imports); len(errs) > 0 {
		return end(p, errs, "")
	}
	if cli.check {
		return host.CheckSyntax(p, cli.script, os.Stderr)
	}
	if cli.entryURL {
		host.WarnExperimental(p, "--entry-url")
		return end(p, host.RunEntryURL(p, host.ResolveEntryURL(cli.script)), "")
	}
	source, errs := host.RunEntryFile(p, cli.script)
	return end(p, errs, source)
}

// runREPL is what a bare "noderati" does: like Node, a piped stdin is read
// and run as a script, and a terminal (or -i) gets node:repl's REPL. "-" is
// stdin whatever it is.
func runREPL(execPath string, cli nodeArgs) int {
	if fi, err := os.Stdin.Stat(); cli.script == "-" || !cli.interactive() && err == nil && fi.Mode()&os.ModeCharDevice == 0 {
		src, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "noderati: %s\n", err)
			return 1
		}
		return runSource(execPath, "[stdin]", host.StripShebang(string(src)), append([]string{"-"}[:min(1, len(cli.script))], cli.rest...), cli)
	}
	p := newHost([]string{execPath})
	p.SetSkipTypeCheck(true)
	if errs := host.Preload(p, cli.requires, cli.loaders, cli.imports); len(errs) > 0 {
		return end(p, errs, "")
	}
	if err := host.PrepareEval(p, "<repl>"); err != nil {
		fmt.Fprintf(os.Stderr, "noderati: %s\n", err)
		return 1
	}
	host.ExposeBuiltinGlobals(p)
	start := `console.log("Welcome to Node.js " + process.version + ".\nType \".help\" for more information.");
const repl = require("repl"); repl._standalone = true; repl.repl = repl.start({ useGlobal: true });
repl.repl.on("exit", () => process.exit());`
	if cli.eval != "" {
		start = cli.eval + "\n;" + start
	}
	start = "{" + start + "}"
	if _, errs := p.RunCode(start, driver.RunOptions{Filename: "[repl]", Script: true, ModuleName: "[repl]"}); len(errs) > 0 {
		errors.DisplayErrors(errs, start)
		return 1
	}
	return host.Finish(p)
}
