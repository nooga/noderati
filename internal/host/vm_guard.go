package host

import (
	"errors"
	"fmt"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/nooga/paserati/pkg/vm"
)

// vm_guard.go stops scripts run with the timeout or breakOnSigint option.

// runGuard is the limit on one run.
type runGuard struct {
	host    *vmHost
	timeout time.Duration
	sigint  bool
}

var (
	errRunTimeout = errors.New("script execution timed out")
	errRunSIGINT  = errors.New("script execution was interrupted")
)

// run calls fn, which runs code, and stops that code once the limit is
// reached. It returns the error for that, one of the current realm's as in
// Node, or nil if fn came to its end.
//
// Everything that runs in the meantime counts: functions from outside the
// script and the jobs that fn drains. A nil guard is no limit.
func (g *runGuard) run(fn func()) error {
	if g == nil {
		fn()
		return nil
	}
	vmInst := g.host.p.GetVM()
	interrupt, pop := vmInst.PushInterrupt()
	stopWaiting := func() {}
	if g.sigint {
		stopWaiting = takeSIGINT(func() { interrupt(errRunSIGINT) })
	}
	if g.timeout > 0 {
		timer := time.AfterFunc(g.timeout, func() { interrupt(errRunTimeout) })
		defer timer.Stop()
	}
	fn()
	stopWaiting()
	err := pop()
	switch err {
	case errRunTimeout:
		return simpleNodeError(vmInst, "ERR_SCRIPT_EXECUTION_TIMEOUT",
			fmt.Sprintf("Script execution timed out after %dms", g.timeout.Milliseconds()))
	case errRunSIGINT:
		return simpleNodeError(vmInst, "ERR_SCRIPT_EXECUTION_INTERRUPTED", "Script execution was interrupted by `SIGINT`")
	}
	return err
}

// guardOf is the guard for the options timeout and breakOnSigint, if any.
func guardOf(h *vmHost, timeout, breakOnSigint vm.Value) *runGuard {
	if timeout.IsUndefined() && !breakOnSigint.IsTruthy() {
		return nil
	}
	g := &runGuard{host: h, sigint: breakOnSigint.IsTruthy()}
	if !timeout.IsUndefined() {
		g.timeout = time.Duration(timeout.ToFloat()) * time.Millisecond
	}
	return g
}

// sigintTakers counts the runs that take SIGINT for themselves: while there
// are any, the process's own listeners do not get it.
var sigintTakers struct {
	sync.Mutex
	count   int
	bridges []*signalBridge
}

// takeSIGINT calls fired, on another goroutine, when the process gets a SIGINT,
// until stop is called.
func takeSIGINT(fired func()) (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT)
	changeSIGINTTakers(1)
	done := make(chan struct{})
	go func() {
		select {
		case <-ch:
			fired()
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
