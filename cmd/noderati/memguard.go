package main

import (
	"fmt"
	"os"
	"time"

	"github.com/nooga/noderati/internal/memguard"
)

// exitCodeOOM is what Node exits with when V8 aborts on its heap limit
// (SIGABRT, 128+6).
const exitCodeOOM = 134

// startMemoryGuard installs the process-wide memory ceiling: 5 GiB by
// default, --max-old-space-size=<MiB> or NODERATI_MAX_MEMORY (0 or "off"
// disables it) to change it. Past the ceiling the process dies the way a
// Node process does when it hits its heap limit, instead of growing until
// the machine runs out of memory.
func startMemoryGuard(execArgv []string) {
	limit, source, err := memguard.Resolve(execArgv, os.Getenv)
	if err != nil {
		fmt.Fprintf(os.Stderr, "noderati: %v; using the default of %d MiB\n", err, memguard.DefaultLimit>>20)
	}
	memguard.Start(limit, 20*time.Millisecond, func(u memguard.Usage) {
		fmt.Fprintf(os.Stderr,
			"\nFATAL ERROR: Reached heap limit Allocation failed - JavaScript heap out of memory\n"+
				"noderati: %d MiB of heap in use, limit %d MiB (%s). "+
				"Raise it with --max-old-space-size=<MiB> or %s=<MiB>; %s=0 disables it.\n",
			max(u.Live, u.InUse)>>20, u.Limit>>20, source, memguard.EnvVar, memguard.EnvVar)
		os.Exit(exitCodeOOM)
	})
}
