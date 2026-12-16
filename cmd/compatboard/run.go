package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// runResult is one child process run, killed hard at the deadline.
type runResult struct {
	Stdout   []byte
	Stderr   []byte
	Exit     int // -1 when killed by a signal or not started
	TimedOut bool
	Elapsed  time.Duration
	StartErr error
}

// maxOutput caps what is kept of each stream: a test that loops printing
// must not grow the scoreboard's memory without bound.
const maxOutput = 256 << 10

type capWriter struct {
	buf bytes.Buffer
}

func (w *capWriter) Write(p []byte) (int, error) {
	if room := maxOutput - w.buf.Len(); room > 0 {
		if len(p) > room {
			w.buf.Write(p[:room])
		} else {
			w.buf.Write(p)
		}
	}
	return len(p), nil
}

// run starts bin with args in dir and waits at most timeout. The child gets
// its own process group, and the whole group is sent SIGKILL at the
// deadline (and after a normal exit, to reap servers a test forgot), since
// a SIGTERM may be ignored.
func run(ctx context.Context, bin string, args []string, dir string, env []string, timeout time.Duration) runResult {
	var stdout, stderr capWriter
	cmd := exec.Command(bin, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = nil
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	// Grandchildren holding the pipes open must not stall Wait forever.
	cmd.WaitDelay = 2 * time.Second

	start := time.Now()
	if err := cmd.Start(); err != nil {
		return runResult{Exit: -1, StartErr: err}
	}
	pgid := cmd.Process.Pid
	killGroup := func() { _ = syscall.Kill(-pgid, syscall.SIGKILL) }

	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	res := runResult{}
	var err error
	select {
	case err = <-done:
	case <-timer.C:
		res.TimedOut = true
		killGroup()
		err = <-done
	case <-ctx.Done():
		killGroup()
		err = <-done
	}
	killGroup()
	res.Elapsed = time.Since(start)
	res.Stdout = stdout.buf.Bytes()
	res.Stderr = stderr.buf.Bytes()
	res.Exit = 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		res.Exit = ee.ExitCode()
	} else if err != nil && !errors.Is(err, exec.ErrWaitDelay) {
		res.Exit = -1
		res.StartErr = err
	}
	return res
}

// runMarker is put in every child's environment as runMarkerVar=<id>, with
// an id unique to this scoreboard run. Children inherit it, so it also tags
// the grandchildren tests spawn, including detached ones.
const runMarkerVar = "COMPATBOARD_RUN"

var runMarker = func() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return fmt.Sprintf("%d-%x", os.Getpid(), b)
}()

// sweepStragglers SIGKILLs the processes this run started that are still
// alive: tests that spawn detached children (setsid) escape the
// process-group kill. A process qualifies only if its environment holds
// this run's exact COMPATBOARD_RUN=<id> token (read with ps -E, which shows
// the environment of the user's own processes), so nothing outside this run,
// such as another session's shell or editor, or a second compatboard, is
// ever touched. A child whose test replaced its whole environment loses the
// marker and is left alone.
func sweepStragglers() int {
	out, err := exec.Command("ps", "-axwwE", "-o", "pid=,command=").Output()
	if err != nil {
		return 0
	}
	return killMarked(out, runMarkerVar+"="+runMarker, func(pid int) error {
		return syscall.Kill(pid, syscall.SIGKILL)
	})
}

// killMarked applies kill to every pid in ps output whose fields include
// token exactly (not as a substring of a longer field).
func killMarked(psOut []byte, token string, kill func(int) error) int {
	self := os.Getpid()
	n := 0
	for _, line := range strings.Split(string(psOut), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil || pid <= 1 || pid == self {
			continue
		}
		for _, f := range fields[1:] {
			if f == token {
				if kill(pid) == nil {
					n++
				}
				break
			}
		}
	}
	return n
}

// baseEnv is the environment every child starts from: the scoreboard's own,
// minus variables that would change a child's behaviour between machines.
func baseEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		switch {
		case hasPrefix(kv, "NODE_OPTIONS="), hasPrefix(kv, "NODE_PATH="),
			hasPrefix(kv, "FORCE_COLOR="), hasPrefix(kv, "NO_COLOR="),
			hasPrefix(kv, "NODE_DEBUG="), hasPrefix(kv, "DEBUG="),
			hasPrefix(kv, runMarkerVar+"="): // a scoreboard run inside another's child

			continue
		}
		env = append(env, kv)
	}
	env = append(env, runMarkerVar+"="+runMarker)
	return append(env, extra...)
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }
