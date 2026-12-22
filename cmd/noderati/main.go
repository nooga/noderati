package main

import (
	"fmt"
	"io"
	"net/http"
	_ "net/http/pprof"
	"os"
	"path/filepath"
	"strings"

	"github.com/nooga/noderati/internal/host"
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/errors"
	"github.com/nooga/paserati/pkg/vm"
)

func main() {
	watchParent()
	if addr := os.Getenv("NODERATI_PPROF"); addr != "" {
		go func() {
			_ = http.ListenAndServe(addr, nil)
		}()
	}

	cli := parseNodeArgs(os.Args[1:])
	host.ExecArgv = cli.execArgv
	host.UserConditions = cli.conditions
	startMemoryGuard(cli.execArgv)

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
		os.Exit(runSource(execPath, "[test]", src, false, patterns))
	case cli.interactive() && cli.script == "":
		// -i: the REPL even when stdin is not a terminal, after any -e code.
		os.Exit(runREPL(execPath, true, cli.eval))
	case cli.hasEval && cli.print:
		os.Exit(runEval(execPath, cli.eval, true, cli.rest))
	case cli.hasEval:
		os.Exit(runEval(execPath, cli.eval, false, cli.rest))
	case cli.script != "":
		os.Exit(runFile(execPath, cli.script, cli.rest))
	default:
		os.Exit(runREPL(execPath, false, ""))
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
	eval       string
	hasEval    bool
	print      bool
	script     string
	rest       []string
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
	"--stack-trace-limit": true, "--max-http-header-size": true, "--dns-result-order": true,
}

// parseNodeArgs follows Node's own command line shape: options first
// (collected as process.execArgv), then the script, then the script's
// own arguments, which are never interpreted.
func parseNodeArgs(args []string) nodeArgs {
	var out nodeArgs
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			if i+1 < len(args) {
				out.script = args[i+1]
				out.rest = args[i+2:]
			}
			return out
		}
		if !strings.HasPrefix(a, "-") || a == "-" {
			out.script = a
			out.rest = args[i+1:]
			return out
		}
		name, value, hasValue := strings.Cut(a, "=")
		switch name {
		case "-e", "--eval", "-p", "--print":
			out.print = out.print || name == "-p" || name == "--print"
			if !hasValue && i+1 < len(args) {
				i++
				value = args[i]
			}
			out.eval, out.hasEval = value, true
			out.rest = args[i+1:]
			return out
		}
		out.execArgv = append(out.execArgv, a)
		if !hasValue && nodeValueOptions[name] && i+1 < len(args) {
			i++
			value = args[i]
			out.execArgv = append(out.execArgv, value)
		}
		if name == "-C" || name == "--conditions" {
			out.conditions = append(out.conditions, value)
		}
	}
	return out
}

func newHost(argv []string) *driver.Paserati {
	return host.New(argv)
}

func runEval(execPath, source string, print bool, rest []string) int {
	return runSource(execPath, "[eval]", source, print, rest)
}

// runSource runs -e/-p code or a script piped on stdin. Like Node: code
// with import/export runs as an ES module, anything else as a script
// with CommonJS's require/module/exports globals.
func runSource(execPath, name, source string, print bool, rest []string) int {
	// Node's process.argv for -e/-p is [execPath, ...args]: the flag and
	// the source aren't part of it.
	argv := append([]string{execPath}, rest...)
	p := newHost(argv)
	p.SetSkipTypeCheck(true)
	script := !host.IsESMEntry(name+".js", source)
	if script {
		if err := host.PrepareEval(p, name); err != nil {
			fmt.Fprintf(os.Stderr, "noderati: %s\n", err)
			return 1
		}
	}
	// -e and -p (not a script on stdin) see the built-in modules as globals.
	if name == "[eval]" {
		host.ExposeBuiltinGlobals(p)
	}
	val, errs := p.RunCode(source, driver.RunOptions{Filename: name, Script: script, ModuleName: name})
	if len(errs) > 0 && !host.HandleTopLevelErrors(p, errs) {
		errors.DisplayErrors(errs, source)
		return host.ExitAfterUncaught(p)
	}
	if print && val != vm.Undefined {
		fmt.Println(val.Inspect())
	}
	return host.Finish(p)
}

func runFile(execPath, filename string, extra []string) int {
	abs, err := filepath.Abs(filename)
	if err != nil {
		abs = filename
	}
	srcBytes, err := os.ReadFile(filename)
	if err != nil {
		fmt.Fprintf(os.Stderr, "noderati: %s\n", err)
		return 1
	}
	source := host.StripShebang(string(srcBytes))

	argv := append([]string{execPath, abs}, extra...)
	p := newHost(argv)
	// Native builtins (variadic Go funcs) and npm JS are not fully typed yet.
	p.SetSkipTypeCheck(true)
	ext := strings.ToLower(filepath.Ext(filename))

	var val vm.Value
	var errs []errors.PaseratiError
	if ext == ".ts" || ext == ".mts" || host.IsESMEntry(abs, source) {
		host.PrepareESMEntry(p)
		val, errs = host.RunESMEntry(p, source, abs)
	} else {
		val, errs = host.RunCJS(p, source, abs)
	}
	_ = val
	if len(errs) > 0 && !host.HandleTopLevelErrors(p, errs) {
		errors.DisplayErrors(errs, source)
		return host.ExitAfterUncaught(p)
	}
	return host.Finish(p)
}

// runREPL is what a bare "noderati" does: like Node, a piped stdin is read
// and run as a script, and a terminal (or -i) gets node:repl's REPL.
func runREPL(execPath string, interactive bool, eval string) int {
	if fi, err := os.Stdin.Stat(); !interactive && err == nil && fi.Mode()&os.ModeCharDevice == 0 {
		src, err := io.ReadAll(os.Stdin)
		if err != nil {
			fmt.Fprintf(os.Stderr, "noderati: %s\n", err)
			return 1
		}
		return runSource(execPath, "[stdin]", host.StripShebang(string(src)), false, nil)
	}
	p := newHost([]string{execPath})
	p.SetSkipTypeCheck(true)
	if err := host.PrepareEval(p, "<repl>"); err != nil {
		fmt.Fprintf(os.Stderr, "noderati: %s\n", err)
		return 1
	}
	host.ExposeBuiltinGlobals(p)
	start := `console.log("Welcome to Node.js " + process.version + ".\nType \".help\" for more information.");
const repl = require("repl"); repl._standalone = true; repl.repl = repl.start({ useGlobal: true });
repl.repl.on("exit", () => process.exit());`
	if eval != "" {
		start = eval + "\n;" + start
	}
	start = "{" + start + "}"
	if _, errs := p.RunCode(start, driver.RunOptions{Filename: "[repl]", Script: true, ModuleName: "[repl]"}); len(errs) > 0 {
		errors.DisplayErrors(errs, start)
		return 1
	}
	return host.Finish(p)
}
