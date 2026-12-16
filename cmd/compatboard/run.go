package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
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

// sweepStragglers SIGKILLs every process whose command line mentions marker
// (the Node checkout or the scoreboard's temp dir). Tests that spawn
// detached children (setsid) escape the process-group kill; this runs once
// after a tier so none outlive the scoreboard.
func sweepStragglers(marker string) int {
	out, err := exec.Command("ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return 0
	}
	self := os.Getpid()
	n := 0
	for _, line := range bytes.Split(out, []byte("\n")) {
		line = bytes.TrimSpace(line)
		sp := bytes.IndexByte(line, ' ')
		if sp < 0 || !bytes.Contains(line[sp:], []byte(marker)) {
			continue
		}
		var pid int
		for _, c := range line[:sp] {
			pid = pid*10 + int(c-'0')
		}
		if pid > 1 && pid != self {
			if syscall.Kill(pid, syscall.SIGKILL) == nil {
				n++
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
			hasPrefix(kv, "NODE_DEBUG="), hasPrefix(kv, "DEBUG="):
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

func hasPrefix(s, p string) bool { return len(s) >= len(p) && s[:len(p)] == p }
