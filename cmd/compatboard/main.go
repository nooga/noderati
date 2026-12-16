// Command compatboard is noderati's compatibility scoreboard: one number to
// steer by and a diffable baseline, the way paserati-test262 -dump/-diff
// works for the engine. See docs/scoreboard.md.
//
// Tier 1 runs Node's own test suite (test/parallel, test/es-module, ...,
// from a checkout made by scripts/scoreboard/setup-node-tests.sh) under
// noderati. A test passes when it exits 0 within the timeout. Tests that
// need things noderati cannot have (internals, the inspector, addons), and
// tests that fail or skip under real Node on this machine (the reference
// dump), are skipped with a recorded reason.
//
// Tier 2 runs self-terminating package probes under real Node and under
// noderati and compares stdout byte for byte.
//
// Both tiers write one dump ("+id" pass, "-id" fail, "~id<TAB>reason"
// skipped), which is diffed against the committed baseline.
//
// Usage (from the repo root):
//
//	go run ./cmd/compatboard                       # both tiers, diff vs baseline
//	go run ./cmd/compatboard -tier node -pattern 'test-fs-*'
//	go run ./cmd/compatboard -update-baseline      # accept the current results
//	go run ./cmd/compatboard -make-ref             # re-run tier 1 under real node
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const (
	defaultBaseline = "scripts/scoreboard/baseline.dump"
	defaultRef      = "scripts/scoreboard/node-ref.dump"
	dumpVersion     = 1
)

func main() {
	var (
		tier       = flag.String("tier", "all", "which tier to run: all, node or probes")
		binFlag    = flag.String("bin", "", "noderati binary (default: build ./cmd/noderati into a temp dir)")
		nodeFlag   = flag.String("node", "", "real node binary (default: /opt/homebrew/bin/node, else node on PATH)")
		nodeTest   = flag.String("nodetest", ".nodetest/node", "Node source checkout holding test/ (scripts/scoreboard/setup-node-tests.sh)")
		suites     = flag.String("suites", "parallel,es-module,sequential", "comma-separated test/ subdirectories to run")
		pattern    = flag.String("pattern", "", "glob on tier-1 test file names, e.g. 'test-fs-*'")
		probePat   = flag.String("probe", "", "glob on tier-2 probe names, e.g. 'ws'")
		jobs       = flag.Int("j", 4, "parallel workers")
		timeout    = flag.Duration("timeout", 10*time.Second, "hard per-test timeout (SIGKILL to the process group)")
		probeTO    = flag.Duration("probe-timeout", 30*time.Second, "default hard per-probe timeout")
		dumpFile   = flag.String("dump", ".nodetest/last.dump", "write this run's dump here")
		diffFile   = flag.String("diff", defaultBaseline, "diff against this dump ('' to skip)")
		jsonFile   = flag.String("json", ".nodetest/last.jsonl", "write one JSON record per test/probe here ('' to skip)")
		flakyFile  = flag.String("flaky", "scripts/scoreboard/flaky.txt", "ids whose flips the diff reports but does not count as regressions")
		refFile    = flag.String("ref", defaultRef, "reference dump of tier 1 under real node ('' to not use one)")
		makeRef    = flag.Bool("make-ref", false, "run tier 1 under real node and write -ref instead of scoring noderati")
		update     = flag.Bool("update-baseline", false, "also write this run's dump to the -diff baseline")
		clusters   = flag.Int("clusters", 15, "failure clusters to print")
		modules    = flag.Int("modules", 40, "per-module rows to print (0 for all)")
		verbose    = flag.Bool("v", false, "print every failing test with its message")
		listFailed = flag.Bool("list", false, "print every result line (+/-/~), sorted")
	)
	flag.Parse()

	repo, err := os.Getwd()
	if err != nil {
		fatal(err)
	}
	if _, err := os.Stat(filepath.Join(repo, "cmd", "noderati")); err != nil {
		fatal(fmt.Errorf("run compatboard from the noderati repo root (no cmd/noderati in %s)", repo))
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	node := *nodeFlag
	if node == "" {
		node = "/opt/homebrew/bin/node"
		if _, err := os.Stat(node); err != nil {
			if p, err := exec.LookPath("node"); err == nil {
				node = p
			}
		}
	}
	nodeVersion := "unknown"
	if out, err := exec.Command(node, "--version").Output(); err == nil {
		nodeVersion = strings.TrimSpace(string(out))
	}

	runNode := *tier == "all" || *tier == "node" || *makeRef
	runProbe := (*tier == "all" || *tier == "probes") && !*makeRef
	if !runNode && !runProbe {
		fatal(fmt.Errorf("-tier must be all, node or probes"))
	}
	suiteList := strings.Split(*suites, ",")
	nodeRoot, _ := filepath.Abs(*nodeTest)
	nodeTag := checkoutTag(nodeRoot)

	bin := *binFlag
	if *makeRef {
		bin = node
	} else if bin == "" {
		tmp, err := os.MkdirTemp("", "compatboard-")
		if err != nil {
			fatal(err)
		}
		defer os.RemoveAll(tmp)
		bin = filepath.Join(tmp, "noderati")
		fmt.Fprintf(os.Stderr, "building noderati...\n")
		b := exec.Command("go", "build", "-o", bin, "./cmd/noderati")
		b.Stdout, b.Stderr = os.Stderr, os.Stderr
		if err := b.Run(); err != nil {
			fatal(fmt.Errorf("go build ./cmd/noderati: %w", err))
		}
	}
	bin, _ = filepath.Abs(bin)

	start := time.Now()
	var all []result

	if runNode {
		tests, err := discoverNodeTests(nodeRoot, suiteList, *pattern)
		if err != nil {
			fatal(err)
		}
		var ref map[string]refEntry
		if !*makeRef && *refFile != "" {
			if ref, _, err = loadDump(*refFile); err != nil {
				fmt.Fprintf(os.Stderr, "warning: no reference dump (%v); tests that fail under real node count as failures\n", err)
				ref = nil
			}
		}
		// A short root: tests put Unix sockets under it (common.PIPE), and
		// macOS caps a socket path at 104 bytes, which a $TMPDIR under
		// /var/folders/... already nearly uses up.
		shortTmp := ""
		if st, err := os.Stat("/tmp"); err == nil && st.IsDir() {
			shortTmp = "/tmp"
		}
		tmpRoot, err := os.MkdirTemp(shortTmp, "cb")
		if err != nil {
			fatal(err)
		}
		defer os.RemoveAll(tmpRoot)
		label := "noderati"
		if *makeRef {
			label = "real node"
		}
		fmt.Fprintf(os.Stderr, "tier 1: %d tests from %s (%s) under %s, -j %d, timeout %v\n",
			len(tests), strings.Join(suiteList, ","), nodeTag, label, *jobs, *timeout)
		res := runNodeTests(ctx, bin, tests, ref, *jobs, *timeout, tmpRoot, progressPrinter("tier 1"))
		if n := sweepStragglers(); n > 0 {
			fmt.Fprintf(os.Stderr, "  killed %d detached processes left behind by tests\n", n)
		}
		all = append(all, res...)
	}

	if *makeRef {
		writeRef(*refFile, all, nodeVersion, nodeTag, *suites)
		return
	}

	if runProbe {
		sel := selectProbes(*probePat)
		fmt.Fprintf(os.Stderr, "tier 2: %d probes, node %s vs noderati\n", len(sel), nodeVersion)
		res := runProbes(ctx, repo, bin, node, sel, *jobs, *probeTO, progressPrinter("tier 2"))
		if n := sweepStragglers(); n > 0 {
			fmt.Fprintf(os.Stderr, "  killed %d detached processes left behind by probes\n", n)
		}
		all = append(all, res...)
	}
	if ctx.Err() != nil {
		fatal(fmt.Errorf("interrupted"))
	}
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })

	header := fmt.Sprintf("# compatboard v%d node-tests=%s suites=%s node=%s", dumpVersion, nodeTag, *suites, nodeVersion)
	if *dumpFile != "" {
		writeDump(*dumpFile, header, all)
	}
	if *jsonFile != "" {
		writeJSON(*jsonFile, all)
	}

	printSummary(os.Stdout, all, runNode, runProbe, *clusters, *modules, *verbose, nodeTag, time.Since(start))
	if *listFailed {
		for _, r := range all {
			fmt.Println(dumpLine(r))
		}
	}

	exit := 0
	if *diffFile != "" {
		if base, bh, err := loadDump(*diffFile); err != nil {
			fmt.Fprintf(os.Stderr, "\nno baseline to diff against: %v\n", err)
		} else {
			if regress := printDiff(os.Stdout, base, bh, header, all, loadFlaky(*flakyFile)); regress > 0 {
				exit = 1
			}
		}
	}
	if *update {
		if *diffFile == "" {
			fatal(fmt.Errorf("-update-baseline needs -diff to name the baseline"))
		}
		writeDump(*diffFile, header, all)
		fmt.Fprintf(os.Stderr, "baseline updated: %s\n", *diffFile)
		exit = 0
	}
	os.Exit(exit)
}

// loadFlaky reads one id per line ('#' comments allowed).
func loadFlaky(path string) map[string]bool {
	out := map[string]bool{}
	data, err := os.ReadFile(path)
	if err != nil {
		return out
	}
	for _, l := range strings.Split(string(data), "\n") {
		if l = strings.TrimSpace(l); l != "" && !strings.HasPrefix(l, "#") {
			out[l] = true
		}
	}
	return out
}

func checkoutTag(root string) string {
	out, err := exec.Command("git", "-C", root, "describe", "--tags").Output()
	if err != nil {
		return "unknown"
	}
	return strings.TrimSpace(string(out))
}

func progressPrinter(label string) func(int, int) {
	last := time.Now()
	return func(done, total int) {
		if done == total || time.Since(last) > 5*time.Second {
			last = time.Now()
			fmt.Fprintf(os.Stderr, "  %s: %d/%d\n", label, done, total)
		}
	}
}

func dumpLine(r result) string {
	switch r.Status {
	case stPass:
		return "+" + r.ID
	case stSkip, stInconclusive:
		return "~" + r.ID + "\t" + r.Reason
	default:
		return "-" + r.ID
	}
}

func writeDump(path, header string, all []result) {
	var b strings.Builder
	b.WriteString(header + "\n")
	for _, r := range all {
		b.WriteString(dumpLine(r) + "\n")
	}
	mustWrite(path, b.String())
}

func writeRef(path string, all []result, nodeVersion, tag, suites string) {
	sort.Slice(all, func(i, j int) bool { return all[i].ID < all[j].ID })
	var b strings.Builder
	fmt.Fprintf(&b, "# compatboard reference: tier 1 under real node %s, tests %s, suites=%s\n", nodeVersion, tag, suites)
	b.WriteString("# '-' lines fail or time out under real node on the machine that made this file; they are skipped when scoring noderati.\n")
	pass, fail, skip := 0, 0, 0
	for _, r := range all {
		switch r.Status {
		case stPass:
			pass++
			b.WriteString("+" + r.ID + "\n")
		case stSkip:
			skip++
			b.WriteString("~" + r.ID + "\t" + r.Reason + "\n")
		default:
			fail++
			b.WriteString("-" + r.ID + "\n")
		}
	}
	mustWrite(path, b.String())
	fmt.Printf("wrote %s: %d pass, %d fail, %d skipped under real node\n", path, pass, fail, skip)
	for _, r := range all {
		if r.Status == stFail || r.Status == stTimeout {
			fmt.Printf("  node fails %s: %s\n", r.ID, firstNonEmpty(r.Message, r.Reason))
		}
	}
}

func writeJSON(path string, all []result) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	for _, r := range all {
		_ = enc.Encode(r)
	}
	mustWrite(path, b.String())
}

func mustWrite(path, s string) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		fatal(err)
	}
	if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
		fatal(err)
	}
}

func firstNonEmpty(s ...string) string {
	for _, x := range s {
		if x != "" {
			return x
		}
	}
	return ""
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "compatboard:", err)
	os.Exit(2)
}
