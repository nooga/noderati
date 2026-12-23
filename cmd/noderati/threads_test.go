//go:build !windows

package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Worker threads, message ports, child process handles and cluster. Each
// script in testdata/threads ran under Node v26 to make its .out file:
//
//	node [--expose-gc] script.js [arg] > script[-arg].out
func TestThreadsAndProcessesMatchNode(t *testing.T) {
	if testing.Short() {
		t.Skip("builds noderati")
	}
	bin := buildNoderati(t)
	for _, c := range []struct {
		script, arg string
		// anyOrder is for scripts whose lines come from threads or
		// processes that do not wait for one another.
		anyOrder bool
	}{
		{script: "messages.js", anyOrder: true},
		{script: "lifecycle.js"},
		{script: "imports.mjs"},
		{script: "memory.js"},
		{script: "handles.js", arg: "json", anyOrder: true},
		{script: "handles.js", arg: "advanced", anyOrder: true},
		{script: "cluster.js", arg: "rr"},
		{script: "cluster.js", arg: "none"},
		{script: "tls.js", arg: "rr"},
		{script: "tls.js", arg: "none"},
		{script: "tls.js", arg: "sockets"},
	} {
		name := strings.TrimSuffix(c.script, filepath.Ext(c.script))
		args := []string{"--expose-gc", filepath.Join("testdata", "threads", c.script)}
		if c.arg != "" {
			name += "-" + c.arg
			args = append(args, c.arg)
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			want, err := os.ReadFile(filepath.Join("testdata", "threads", name+".out"))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 90*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, bin, args...)
			cmd.WaitDelay = 5 * time.Second
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			out, err := cmd.Output()
			if err != nil {
				t.Fatalf("%v\n%s%s", err, out, stderr.Bytes())
			}
			g, w := string(out), string(want)
			if c.anyOrder {
				g, w = sortLines(g), sortLines(w)
			}
			if g != w {
				t.Errorf("got:\n%s\nwant:\n%s\nstderr: %s", g, w, stderr.Bytes())
			}
		})
	}
}

func sortLines(s string) string {
	lines := strings.Split(s, "\n")
	sort.Strings(lines)
	return strings.Join(lines, "\n")
}

// A cluster worker ends when its primary is killed, though it has work left.
func TestClusterWorkerEndsWithItsPrimary(t *testing.T) {
	if testing.Short() {
		t.Skip("builds noderati")
	}
	bin := buildNoderati(t)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, filepath.Join("testdata", "threads", "orphan.js"))
	cmd.WaitDelay = 20 * time.Second // the worker holds the pipe until it ends
	out, err := cmd.CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL {
		t.Fatalf("the primary ended with %v, want SIGKILL\n%s", err, out)
	}
	m := regexp.MustCompile(`^pid (\d+)\n`).FindSubmatch(out)
	if m == nil {
		t.Fatalf("no worker started: %s", out)
	}
	pid, _ := strconv.Atoi(string(m[1]))
	if pidAlive(pid) {
		// Someone still has to reap it.
		time.Sleep(time.Second)
		if pidAlive(pid) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Errorf("worker %d outlived its primary", pid)
		}
	}
	if got, want := string(out[len(m[0]):]), "disconnected\nworker exit 0\n"; got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}
