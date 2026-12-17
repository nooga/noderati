// Package memguard is noderati's process-wide memory ceiling: the stand-in
// for V8's heap limit. Node aborts with "JavaScript heap out of memory" when
// a script outgrows --max-old-space-size; Go has no such limit (only a soft
// GC target), so a runaway script or a host bug grows until the machine
// swaps. A guard goroutine watches the Go heap and aborts the process with a
// clear error once the live heap passes the ceiling.
package memguard

import (
	"fmt"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"strconv"
	"strings"
	"time"
)

// EnvVar sets the ceiling for every noderati process (and, through the
// environment, the children it spawns): a size in MiB, or with a unit
// ("4GiB", "512MB"), or "0"/"off" for no ceiling.
const EnvVar = "NODERATI_MAX_MEMORY"

// DefaultLimit is the ceiling when neither the flag nor the environment
// variable says otherwise: 5 GiB. It is above the 4 GiB Buffer that some of
// Node's own tests allocate on purpose (Go counts a lazily-zeroed Buffer as
// heap), below the 6 GiB the machine-level watchdog uses, and low enough
// that the four tests the scoreboard runs at once stay well inside a 32 GB
// machine even if all four are runaways.
const DefaultLimit int64 = 5 << 30

// FlagFloor is the smallest ceiling --max-old-space-size can set.
const FlagFloor int64 = 512 << 20

const (
	mib = 1 << 20
	gib = 1 << 30
)

// ParseSize reads a size: a bare number is MiB (like --max-old-space-size),
// with an optional unit (B, KB/KiB, MB/MiB, GB/GiB, TB/TiB; powers of 1024
// either way). "0" and "off"/"none"/"unlimited" mean no ceiling (0).
func ParseSize(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	switch t {
	case "off", "none", "unlimited", "false":
		return 0, nil
	case "":
		return 0, fmt.Errorf("empty size")
	}
	units := []struct {
		suffix string
		mult   float64
	}{
		{"tib", 1 << 40}, {"tb", 1 << 40}, {"t", 1 << 40},
		{"gib", gib}, {"gb", gib}, {"g", gib},
		{"mib", mib}, {"mb", mib}, {"m", mib},
		{"kib", 1 << 10}, {"kb", 1 << 10}, {"k", 1 << 10},
		{"b", 1},
	}
	mult := float64(mib)
	for _, u := range units {
		if strings.HasSuffix(t, u.suffix) {
			t, mult = strings.TrimSpace(strings.TrimSuffix(t, u.suffix)), u.mult
			break
		}
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid size %q", s)
	}
	return int64(v * mult), nil
}

// Resolve picks the ceiling in bytes (0 = none) and says where it came
// from: --max-old-space-size=<MiB> in execArgv wins over the environment
// variable, which wins over DefaultLimit. A malformed value is reported
// through err (and the default is returned) so the caller can warn.
func Resolve(execArgv []string, getenv func(string) string) (limit int64, source string, err error) {
	for i := len(execArgv) - 1; i >= 0; i-- {
		name, value, ok := strings.Cut(execArgv[i], "=")
		if name == "--max-old-space-size" || name == "--max_old_space_size" {
			if !ok {
				break
			}
			mb, perr := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
			if perr != nil || mb < 0 {
				return DefaultLimit, "default", fmt.Errorf("invalid %s value %q", name, value)
			}
			// Node's flag sizes V8's old space, not the process: Node's own
			// tests pass values like 16 that leave a Node process far more
			// room than 16 MiB of resident memory, and 0 means "default"
			// there. So 0 keeps the default ceiling (only the environment
			// variable turns the guard off) and small values are raised to
			// FlagFloor, which is above what the host itself needs.
			if mb == 0 {
				return DefaultLimit, "default", nil
			}
			if mb*mib < FlagFloor {
				return FlagFloor, name, nil
			}
			return mb * mib, name, nil
		}
	}
	if v := getenv(EnvVar); v != "" {
		n, perr := ParseSize(v)
		if perr != nil {
			return DefaultLimit, "default", fmt.Errorf("invalid %s: %v", EnvVar, perr)
		}
		return n, EnvVar, nil
	}
	return DefaultLimit, "default", nil
}

// Usage is what the guard saw when it fired.
type Usage struct {
	Live  int64 // live heap at the last collection
	InUse int64 // heap in use when the guard looked
	Limit int64
}

// Start applies limit as Go's soft memory limit (so the collector works
// harder before the ceiling is reached) and watches the heap every
// interval. When the heap in use passes the limit it forces a collection
// and, if what survives is still over the limit, calls onExceed once (the
// caller normally exits from it). A limit of 0 starts nothing. The returned
// func stops the watcher.
func Start(limit int64, interval time.Duration, onExceed func(Usage)) (stop func()) {
	if limit <= 0 {
		return func() {}
	}
	debug.SetMemoryLimit(limit)
	done := make(chan struct{})
	go func() {
		samples := []metrics.Sample{
			{Name: "/memory/classes/heap/objects:bytes"},
			{Name: "/memory/classes/heap/unused:bytes"},
			{Name: "/gc/heap/live:bytes"},
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		var lastGC time.Time
		for {
			select {
			case <-done:
				return
			case <-t.C:
			}
			metrics.Read(samples)
			inUse := int64(samples[0].Value.Uint64() + samples[1].Value.Uint64())
			if inUse <= limit {
				continue
			}
			// With the soft limit set, the collector keeps the heap at the
			// limit unless live data alone exceeds it; this far over, there
			// is nothing left to collect and a full GC would only let a
			// fast allocator run further past the ceiling while it works.
			if inUse > limit+limit/4 {
				onExceed(Usage{Live: int64(samples[2].Value.Uint64()), Limit: limit, InUse: inUse})
				return
			}
			// Garbage the collector has not swept yet counts in the
			// figure above; only what survives a collection is a leak.
			if time.Since(lastGC) < 200*time.Millisecond {
				continue
			}
			runtime.GC()
			lastGC = time.Now()
			metrics.Read(samples)
			if live := int64(samples[2].Value.Uint64()); live > limit {
				onExceed(Usage{Live: live, Limit: limit, InUse: inUse})
				return
			}
		}
	}()
	return func() { close(done) }
}
