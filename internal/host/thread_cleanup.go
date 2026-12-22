package host

import (
	"fmt"
	"sync"

	"github.com/nooga/paserati/pkg/vm"
)

// thread_cleanup.go frees what a worker leaves behind. The process outlives
// it, so every registry keyed by VM has to let go of it, and the descriptors
// its handles hold have to be closed.

// vmRegistries are the package's tables keyed by *vm.VM.
var vmRegistries = []*sync.Map{
	&inspectLimits, &ipcDrivers, &fsClassSets, &fsConstantsObjects, &statWatchers, &nativeExportSweepers,
	&processStates, &rejectionInspect, &wasmGlobalProtos, &threadsByVM, &shareEnvSymbols,
}

// atThreadEnd has free run when the thread of vmInst ends, unless forget is
// called first: for what a handle holds that no garbage collector frees. The
// main thread's end is the process's, so nothing happens there. Call both on
// the VM's goroutine.
func atThreadEnd(vmInst *vm.VM, handle any, free func()) {
	if ts := threadOf(vmInst); ts != nil && ts.worker != nil {
		ts.atEnd[handle] = free
	}
}

func forgetAtThreadEnd(vmInst *vm.VM, handle any) {
	if ts := threadOf(vmInst); ts != nil && ts.worker != nil {
		delete(ts.atEnd, handle)
	}
}

// releaseVM drops every reference the package has to vmInst, whose thread
// has ended.
func releaseVM(vmInst *vm.VM) {
	if ts := threadOf(vmInst); ts != nil {
		cjsLoaders.Delete(ts.p)
		jsShimMu.Lock()
		for id, c := range vmExoticContexts {
			if c.p == ts.p {
				delete(vmExoticContexts, id)
			}
		}
		jsShimMu.Unlock()
	}
	for _, m := range vmRegistries {
		m.Delete(vmInst)
	}
}

// fdOpened and fdClosed keep the list of the descriptors a worker has open
// (its trackUnmanagedFds option), which are closed when it ends.
func fdOpened(vmInst *vm.VM, fd int64) {
	ts := threadOf(vmInst)
	if ts == nil || ts.worker == nil || !ts.worker.tracksFds {
		return
	}
	if ts.fds[fd] {
		emitProcessWarning(vmInst, fmt.Sprintf("File descriptor %d opened in unmanaged mode twice", fd), "Warning")
	}
	ts.fds[fd] = true
}

func fdClosed(vmInst *vm.VM, fd int64) {
	ts := threadOf(vmInst)
	if ts == nil || ts.worker == nil || !ts.worker.tracksFds {
		return
	}
	if !ts.fds[fd] {
		emitProcessWarning(vmInst, fmt.Sprintf("File descriptor %d closed but not opened in unmanaged mode", fd), "Warning")
	}
	delete(ts.fds, fd)
}
