//go:build !windows

package main

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// buildNoderati builds the real binary: node:test's run() spawns
// process.execPath, which must be a noderati that runs a script, not the Go
// test binary.
func buildNoderati(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "noderati")
	out, err := exec.Command("go", "build", "-o", bin, ".").CombinedOutput()
	if err != nil {
		t.Fatalf("go build: %v\n%s", err, out)
	}
	return bin
}

func pidAlive(pid int) bool {
	return syscall.Kill(pid, 0) == nil
}

// A run() whose default discovery matches the file that called it must not
// recurse: Node skips running files when run() is called inside a file the
// runner started, so the fixture file executes exactly once.
func TestRunSelfDiscoveryDoesNotRecurse(t *testing.T) {
	bin := buildNoderati(t)
	dir := t.TempDir()
	log := filepath.Join(dir, "log.txt")
	write := func(name, src string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("test-self.js", `
const fs = require('fs');
fs.appendFileSync(process.env.STORM_LOG, process.pid + '\n');
const { run } = require('node:test');
run({ cwd: __dirname }).on('data', () => {});
`)
	write("main.js", `
const { run } = require('node:test');
const s = run({ cwd: __dirname });
s.on('data', () => {});
s.on('end', () => console.log('done'));
`)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, filepath.Join(dir, "main.js"))
	cmd.Env = append(os.Environ(), "STORM_LOG="+log)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("run: %v\n%s", err, out)
	}
	data, _ := os.ReadFile(log)
	n := len(strings.Fields(string(data)))
	if n != 1 {
		t.Fatalf("fixture executed %d times, want 1\n%s", n, out)
	}
}

// Killing a runner outright (no chance to run handlers) must not leave its
// test processes running.
func TestRunChildrenDieWithKilledParent(t *testing.T) {
	bin := buildNoderati(t)
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "pid.txt")
	if err := os.WriteFile(filepath.Join(dir, "sleeper.js"), []byte(`
require('fs').writeFileSync(process.env.STORM_PID, String(process.pid));
setInterval(() => {}, 1000);
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "main.js"), []byte(`
const { run } = require('node:test');
run({ files: [__dirname + '/sleeper.js'] }).on('data', () => {});
`), 0o644); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, filepath.Join(dir, "main.js"))
	cmd.Env = append(os.Environ(), "STORM_PID="+pidFile)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	parentGroup := cmd.Process.Pid
	defer syscall.Kill(-parentGroup, syscall.SIGKILL)

	var child int
	for i := 0; i < 200 && child == 0; i++ {
		time.Sleep(100 * time.Millisecond)
		if b, err := os.ReadFile(pidFile); err == nil {
			child, _ = strconv.Atoi(strings.TrimSpace(string(b)))
		}
	}
	if child == 0 {
		t.Fatal("sleeper never started")
	}
	defer syscall.Kill(child, syscall.SIGKILL)
	if !pidAlive(child) {
		t.Fatal("sleeper not alive before the kill")
	}
	// SIGKILL only the runner, not its group: the child is in a group of its own anyway.
	if err := syscall.Kill(cmd.Process.Pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()
	deadline := time.Now().Add(10 * time.Second)
	for pidAlive(child) && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}
	if pidAlive(child) {
		t.Fatalf("test process %d survived its runner being killed", child)
	}
}
