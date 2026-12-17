//go:build !windows

package main

import (
	"os"
	"syscall"
	"time"
)

// watchParent makes a process started by the node:test runner die with its
// parent. The runner puts every child in its own process group (so that
// process.kill(-pid) can reach a whole tree), which means a signal sent to the
// runner never reaches its children; if the runner is killed outright they
// would run on forever. Polling the parent pid catches every way the parent
// can disappear, including SIGKILL.
//
// Enabled only when NODERATI_DIE_WITH_PARENT=1, which run() sets for its
// children. The variable is inherited by their own noderati children, so a
// whole tree unwinds within one poll interval per level.
func watchParent() {
	if os.Getenv("NODERATI_DIE_WITH_PARENT") != "1" {
		return
	}
	parent := os.Getppid()
	if parent <= 1 {
		return
	}
	go func() {
		for {
			time.Sleep(250 * time.Millisecond)
			if os.Getppid() != parent {
				// Take our own group down too, but only when we lead it;
				// a group we merely belong to may be someone else's.
				if syscall.Getpgrp() == os.Getpid() {
					_ = syscall.Kill(-os.Getpid(), syscall.SIGKILL)
				}
				os.Exit(137)
			}
		}
	}()
}
