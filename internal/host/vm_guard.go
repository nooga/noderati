package host

import (
	"fmt"
	"os"
	"os/signal"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/nooga/paserati/pkg/lexer"
	"github.com/nooga/paserati/pkg/parser"
	"github.com/nooga/paserati/pkg/vm"
)

// vm_guard.go stops scripts run with the timeout or breakOnSigint option.
//
// The engine can be cancelled from outside but then stays so, together with
// the program that asked for the script (nooga/paserati#803). So the script
// is compiled with a call to a check at the start of every loop body, function
// body and catch block, which throws once time is up. The one in the catch
// blocks keeps the script from handling that exception. A script that spends
// its time in a function from outside is only stopped when that returns.

// guardName is the global the checks are called through. No identifier in
// source text can have this name, so it is out of the script's reach.
const guardName = "\x00vm-guard"

// runGuard is the limit on one run.
type runGuard struct {
	outer    *runGuard // of the run this one was started from
	host     *vmHost
	timeout  time.Duration
	deadline time.Time
	calls    int
	sigint   *atomic.Bool
}

func newRunGuard(h *vmHost, timeout time.Duration, breakOnSigint bool) *runGuard {
	g := &runGuard{host: h, timeout: timeout}
	if breakOnSigint {
		g.sigint = &atomic.Bool{}
	}
	return g
}

// enter puts the guard in force for a run on heap, and returns what ends that.
func (g *runGuard) enter(heap *vm.Heap) (leave func()) {
	h := g.host
	g.outer, h.guard = h.guard, g
	if g.timeout > 0 {
		g.deadline = time.Now().Add(g.timeout)
	}
	if slot, ok := heap.GetNameToIndex()[guardName]; ok {
		_ = heap.Set(slot, h.guardCheck())
	}
	stop := func() {}
	if g.sigint != nil {
		stop = takeSIGINT(g.sigint)
	}
	return func() {
		stop()
		h.guard = g.outer
	}
}

// guardCheck is the function that guarded code calls.
func (h *vmHost) guardCheck() vm.Value {
	return vm.NewNativeFunction(0, false, "", func([]vm.Value) (vm.Value, error) { return vm.Undefined, h.guard.check() })
}

// check is what the script calls. Reading the clock costs more than an
// iteration of a small loop, so it is done every 64th time.
func (g *runGuard) check() error {
	if g == nil {
		return nil // a function called after its script has ended
	}
	if g.calls++; g.calls%64 != 1 {
		return nil
	}
	err := g.failure()
	if err != nil {
		g.calls = 0 // the next check throws again
	}
	return err
}

// failure is the error that ends the run if it is to be stopped.
func (g *runGuard) failure() error {
	for ; g != nil; g = g.outer {
		if g.timeout > 0 && !time.Now().Before(g.deadline) {
			return g.error("ERR_SCRIPT_EXECUTION_TIMEOUT",
				fmt.Sprintf("Script execution timed out after %dms", g.timeout.Milliseconds()))
		}
		if g.sigint != nil && g.sigint.Load() {
			return g.error("ERR_SCRIPT_EXECUTION_INTERRUPTED", "Script execution was interrupted by `SIGINT`")
		}
	}
	return nil
}

// error is a Node error of the main program's.
func (g *runGuard) error(code, message string) (err error) {
	vmInst := g.host.p.GetVM()
	inMainRealm(vmInst, func() { err = simpleNodeError(vmInst, code, message) })
	return err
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

// addGuards puts the calls to the check into prog.
func addGuards(prog *parser.Program) { visitGuarded(prog, guardBlock) }

// guardEdits are the edits to source that do the same as addGuards, for a
// module, which the engine compiles from its text. A loop whose body is not a
// block goes unchecked, except for its condition if it is a while loop.
func guardEdits(prog *parser.Program, source string) (edits []sourceEdit) {
	check := strconv.Quote(guardMark)
	visitGuarded(prog, func(block *parser.BlockStatement, _ *lexer.Token, _ int) {
		if block == nil || block.Token == nil {
			return
		}
		if at := block.Token.StartPos; at < len(source) && source[at] == '{' {
			edits = append(edits, sourceEdit{at + 1, at + 1, ";" + check + "();"})
		}
	})
	walkProgram(prog, func(node any) {
		if n, ok := node.(*parser.WhileStatement); ok {
			if i := strings.IndexByte(source[n.Token.StartPos:], '('); i >= 0 {
				at := n.Token.StartPos + i + 1
				edits = append(edits, sourceEdit{at, at, check + "(),"})
			}
		}
	})
	return edits
}

// visitGuarded calls guardBlock for the blocks that get a check: with the
// token of what they belong to, and the number of statements to leave first.
func visitGuarded(prog *parser.Program, guardBlock func(*parser.BlockStatement, *lexer.Token, int)) {
	walkProgram(prog, func(node any) {
		switch n := node.(type) {
		case *parser.WhileStatement:
			guardBlock(n.Body, n.Token, 0)
		case *parser.DoWhileStatement:
			guardBlock(n.Body, n.Token, 0)
		case *parser.ForStatement:
			guardBlock(n.Body, n.Token, 0)
		case *parser.ForOfStatement:
			guardBlock(n.Body, n.Token, 0)
		case *parser.ForInStatement:
			guardBlock(n.Body, n.Token, 0)
		case *parser.CatchClause:
			guardBlock(n.Body, n.Token, 0)
		case *parser.FunctionLiteral:
			guardBlock(n.Body, n.Token, n.LoweredStmts)
		case *parser.ArrowFunctionLiteral:
			if body, ok := n.Body.(*parser.BlockStatement); ok {
				guardBlock(body, n.Token, n.LoweredStmts)
			}
		case *parser.ShorthandMethod:
			guardBlock(n.Body, n.Token, 0)
		}
	})
}

// guardBlock puts a check into block, after its first skip statements and
// any directives.
func guardBlock(block *parser.BlockStatement, token *lexer.Token, skip int) {
	if block == nil {
		return
	}
	for skip < len(block.Statements) {
		stmt, ok := block.Statements[skip].(*parser.ExpressionStatement)
		if !ok {
			break
		}
		if _, ok := stmt.Expression.(*parser.StringLiteral); !ok {
			break
		}
		skip++
	}
	check := &parser.ExpressionStatement{Token: token, Expression: &parser.CallExpression{
		Token: token, Function: &parser.Identifier{Token: token, Value: guardName}}}
	statements := append([]parser.Statement{}, block.Statements[:skip]...)
	block.Statements = append(append(statements, check), block.Statements[skip:]...)
}

// sigintTakers counts the runs that take SIGINT for themselves: while there
// are any, the process's own listeners do not get it.
var sigintTakers struct {
	sync.Mutex
	count   int
	bridges []*signalBridge
}

// takeSIGINT sets fired when the process gets a SIGINT, until stop is called.
func takeSIGINT(fired *atomic.Bool) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT)
	changeSIGINTTakers(1)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			fired.Store(true)
		case <-done:
		}
	}()
	return func() {
		changeSIGINTTakers(-1)
		signal.Stop(ch)
		close(done)
	}
}

func changeSIGINTTakers(by int) {
	sigintTakers.Lock()
	sigintTakers.count += by
	bridges := sigintTakers.bridges
	sigintTakers.Unlock()
	for _, b := range bridges {
		b.mu.Lock()
		b.resync()
		b.mu.Unlock()
	}
}

func sigintTaken() bool {
	sigintTakers.Lock()
	defer sigintTakers.Unlock()
	return sigintTakers.count > 0
}
