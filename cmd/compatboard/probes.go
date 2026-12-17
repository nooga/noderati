package main

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// A probe is a self-terminating script that exercises a real, unmodified
// npm package. It runs under real Node and under noderati, and passes when
// both exit with the same code and print byte-identical stdout.
type probe struct {
	Name    string
	Script  string // relative to the repo root
	Dir     string // working directory, relative to the repo root
	Timeout time.Duration
}

// probes is the tier-2 manifest. Paths are relative to the repo root; the
// packages live in examples/node_modules (npm ci in examples/).
var probes = []probe{
	// examples/*_probe.mjs: the per-package probes the real-node rounds used.
	{Name: "bcryptjs", Script: "examples/bcryptjs_probe.mjs", Dir: "examples"},
	{Name: "chokidar", Script: "examples/chokidar_probe.mjs", Dir: "examples"},
	{Name: "esbuild", Script: "examples/esbuild_probe.mjs", Dir: "examples"},
	{Name: "eslint-typescript-eslint", Script: "examples/eslint_typescript_eslint_probe.mjs", Dir: "examples", Timeout: 90 * time.Second},
	{Name: "express", Script: "examples/express_probe.mjs", Dir: "examples"},
	{Name: "jsonwebtoken", Script: "examples/jsonwebtoken_probe.mjs", Dir: "examples"},
	{Name: "marked", Script: "examples/marked_probe.mjs", Dir: "examples"},
	{Name: "tar", Script: "examples/tar_probe.mjs", Dir: "examples"},
	{Name: "vite-server", Script: "examples/vite_server_probe.mjs", Dir: "examples", Timeout: 60 * time.Second},
	{Name: "vitest", Script: "examples/vitest_api_probe.mjs", Dir: "examples", Timeout: 90 * time.Second},
	// examples/compat: the older smoke scripts.
	{Name: "chalk", Script: "examples/compat/chalk.ts", Dir: "examples"},
	{Name: "connect", Script: "examples/compat/connect-server.cjs", Dir: "examples"},
	{Name: "koa", Script: "examples/compat/koa-server.mjs", Dir: "examples"},
	{Name: "semver", Script: "examples/compat/semver.ts", Dir: "examples"},
	{Name: "spawn-readline", Script: "examples/compat/spawn-readline.ts", Dir: "examples"},
	{Name: "tsc", Script: "examples/compat/tsc.ts", Dir: "examples", Timeout: 90 * time.Second},
	{Name: "yaml", Script: "examples/compat/yaml.ts", Dir: "examples"},
	// examples/probes: the "next candidate slate" from docs/real-node-plan.md.
	{Name: "axios", Script: "examples/probes/axios.mjs", Dir: "examples"},
	{Name: "commander", Script: "examples/probes/commander.mjs", Dir: "examples"},
	{Name: "date-fns", Script: "examples/probes/date-fns.mjs", Dir: "examples"},
	{Name: "ejs", Script: "examples/probes/ejs.mjs", Dir: "examples"},
	{Name: "execa", Script: "examples/probes/execa.mjs", Dir: "examples"},
	{Name: "fastify", Script: "examples/probes/fastify.mjs", Dir: "examples"},
	{Name: "ioredis", Script: "examples/probes/ioredis.mjs", Dir: "examples"},
	{Name: "lodash", Script: "examples/probes/lodash.mjs", Dir: "examples"},
	{Name: "pg", Script: "examples/probes/pg.mjs", Dir: "examples"},
	{Name: "postcss", Script: "examples/probes/postcss.mjs", Dir: "examples"},
	{Name: "terser", Script: "examples/probes/terser.mjs", Dir: "examples"},
	{Name: "ws", Script: "examples/probes/ws.mjs", Dir: "examples"},
	{Name: "yargs", Script: "examples/probes/yargs.mjs", Dir: "examples"},
	{Name: "zod", Script: "examples/probes/zod.mjs", Dir: "examples"},
	// Wave 3: libraries already in examples/node_modules (some only as the
	// dependency of another package) that no probe covered.
	{Name: "acorn", Script: "examples/probes/acorn.mjs", Dir: "examples"},
	{Name: "ajv", Script: "examples/probes/ajv.mjs", Dir: "examples"},
	{Name: "chai", Script: "examples/probes/chai.mjs", Dir: "examples"},
	{Name: "iconv-lite", Script: "examples/probes/iconv-lite.mjs", Dir: "examples"},
	{Name: "js-yaml", Script: "examples/probes/js-yaml.mjs", Dir: "examples"},
	{Name: "minimatch", Script: "examples/probes/minimatch.mjs", Dir: "examples"},
	{Name: "pino", Script: "examples/probes/pino.mjs", Dir: "examples"},
	{Name: "qs", Script: "examples/probes/qs.mjs", Dir: "examples"},
	{Name: "rollup", Script: "examples/probes/rollup.mjs", Dir: "examples", Timeout: 60 * time.Second},
	{Name: "source-map", Script: "examples/probes/source-map.mjs", Dir: "examples"},
}

// Probe statuses beyond pass/fail/timeout: "inconclusive" when the probe
// fails or times out under real Node itself (not counted in the rate).
const stInconclusive = "inconclusive"

func runProbes(ctx context.Context, repo, noderati, node string, sel []probe, jobs int, timeout time.Duration, progress func(int, int)) []result {
	results := make([]result, len(sel))
	idx := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := 0
	for w := 0; w < jobs; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range idx {
				results[i] = runProbe(ctx, repo, noderati, node, sel[i], timeout)
				mu.Lock()
				done++
				if progress != nil {
					progress(done, len(sel))
				}
				mu.Unlock()
			}
		}()
	}
	for i := range sel {
		if ctx.Err() != nil {
			break
		}
		idx <- i
	}
	close(idx)
	wg.Wait()
	return results
}

func runProbe(ctx context.Context, repo, noderati, node string, p probe, timeout time.Duration) result {
	r := result{ID: "probe/" + p.Name, Tier: "probe", Group: p.Name}
	if p.Timeout > timeout {
		timeout = p.Timeout
	}
	script := filepath.Join(repo, p.Script)
	dir := filepath.Join(repo, p.Dir)
	env := baseEnv("NODE_NO_WARNINGS=1")
	// Sequential, not concurrent: some probes use fixed temp paths.
	want := run(ctx, node, []string{script}, dir, env, timeout)
	got := run(ctx, noderati, []string{script}, dir, env, timeout)
	r.Exit, r.Elapsed = got.Exit, got.Elapsed
	switch {
	case want.TimedOut || want.Exit != 0:
		r.Status = stInconclusive
		r.Reason = fmt.Sprintf("fails under real node (exit %d, timeout %v)", want.Exit, want.TimedOut)
		r.Output = tail(string(want.Stderr), 2048)
	case got.TimedOut:
		r.Status, r.Reason = stTimeout, "timeout"
		r.Output = tail(string(got.Stderr)+"\n"+string(got.Stdout), 4096)
	case got.Exit != want.Exit:
		r.Status = stFail
		out := string(got.Stderr) + "\n" + string(got.Stdout)
		r.Message = extractError(out, got.Exit)
		r.Reason = normaliseError(r.Message)
		r.Output = tail(out, 4096)
	case !bytes.Equal(got.Stdout, want.Stdout):
		r.Status = stFail
		r.Message = describeDiff(want.Stdout, got.Stdout)
		r.Reason = "stdout differs from node"
		r.Output = tail(string(got.Stderr), 2048)
	default:
		r.Status = stPass
	}
	return r
}

// describeDiff says where two outputs first diverge, line by line.
func describeDiff(want, got []byte) string {
	wl := strings.Split(string(want), "\n")
	gl := strings.Split(string(got), "\n")
	for i := 0; i < len(wl) || i < len(gl); i++ {
		var w, g string
		if i < len(wl) {
			w = wl[i]
		}
		if i < len(gl) {
			g = gl[i]
		}
		if w != g {
			return fmt.Sprintf("%d bytes vs node's %d; first difference on line %d: node %q, noderati %q",
				len(got), len(want), i+1, clip(w, 100), clip(g, 100))
		}
	}
	return fmt.Sprintf("%d bytes vs node's %d", len(got), len(want))
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

func selectProbes(pattern string) []probe {
	var out []probe
	for _, p := range probes {
		if pattern != "" {
			if ok, _ := filepath.Match(pattern, p.Name); !ok {
				continue
			}
		}
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
