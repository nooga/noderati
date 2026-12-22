package host

import (
	"os"
	"sync"

	"github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
)

// fs_task.go runs the asynchronous fs calls that can wait for long - opening,
// reading and writing a pipe, a device or a slow disk - off the JS thread, so
// that timers and other callbacks go on meanwhile.

// fsSlots bounds the calls in progress, and so the OS threads they block.
var fsSlots = make(chan struct{}, 64)

// fsQueue holds, for a file being written or an fd being read, a channel that
// is closed when the last such call so far is over. Those calls run in the
// order they were made, whether or not the program waited in between. Node
// does not promise that and mixes up a long run of them, but nothing is lost by
// it, and a log written without waiting stays readable. The keys are fsReadsFrom,
// fsWritesTo and, for writes to a path, the path. Reads and writes do not wait
// for each other, or a program could not use both ends of a pipe.
var (
	fsQueueMu sync.Mutex
	fsQueue   = map[any]chan struct{}{}
)

type (
	fsReadsFrom struct{ *os.File }
	fsWritesTo  struct{ *os.File }
)

// joinFSQueue adds a call to the queue of key. It returns what to wait for
// first, nil if nothing, and what to call when the call is over.
func joinFSQueue(key any) (previous <-chan struct{}, over func()) {
	mine := make(chan struct{})
	fsQueueMu.Lock()
	defer fsQueueMu.Unlock()
	if last, ok := fsQueue[key]; ok {
		previous = last
	}
	fsQueue[key] = mine
	return previous, func() {
		fsQueueMu.Lock()
		if fsQueue[key] == mine {
			delete(fsQueue, key)
		}
		fsQueueMu.Unlock()
		close(mine)
	}
}

// fsQueued says whether a call in the queue of key is waiting or in progress.
func fsQueued(key any) bool {
	fsQueueMu.Lock()
	defer fsQueueMu.Unlock()
	_, ok := fsQueue[key]
	return ok
}

// startFSTask runs work on another goroutine and then done on the JS thread,
// in the async context of the caller. work must not touch the VM; it may be
// nil. order is nil, or a key of fsQueue.
func startFSTask(vmInst *vm.VM, order any, work, done func()) {
	rt := vmInst.GetAsyncRuntime()
	done = bindAsyncContext(rt, "FSREQCALLBACK", done)
	var previous <-chan struct{}
	over := func() {}
	if order != nil {
		previous, over = joinFSQueue(order)
	}
	rt.BeginExternalOp()
	go func() {
		if previous != nil {
			<-previous
		}
		if work != nil {
			fsSlots <- struct{}{}
			work()
			<-fsSlots
		}
		over()
		scheduleBound(rt, func() {
			defer rt.EndExternalOp()
			done()
		})
	}()
}

// scheduleBound queues a macrotask that already has its async context.
func scheduleBound(rt runtime.AsyncRuntime, fn func()) {
	if r, ok := rt.(*asyncContextRuntime); ok {
		rt = r.AsyncRuntime
	}
	rt.ScheduleMacrotask(fn)
}

// callFSCallback calls the callback of an fs function.
func callFSCallback(vmInst *vm.VM, callback vm.Value, args ...vm.Value) {
	if _, err := vmInst.Call(callback, vm.Undefined, args); err != nil {
		reportUncaughtCallbackException(vmInst, err)
	}
}

// fsFailure is a failed step of an fs task, to be made a JS error on the JS
// thread.
type fsFailure struct {
	syscall, path string
	err           error
	tooLarge      int64 // the size of a file that is over the limit
}

func (e *fsFailure) toJS(vmInst *vm.VM) error {
	if e.tooLarge > 0 {
		return fileTooLarge(vmInst, e.tooLarge)
	}
	return wrapFsErr(vmInst, e.syscall, e.path, e.err)
}
