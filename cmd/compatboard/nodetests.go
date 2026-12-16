package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// A nodeTest is one file from Node's own test suite.
type nodeTest struct {
	ID    string // "node/parallel/test-fs-readfile.js"
	Path  string // absolute
	Suite string // "parallel"
	Flags []string
	Skip  string // static skip reason, "" when the test runs
}

// staticSkips are tests that need something noderati cannot have by design:
// V8/Node internals, the inspector, native addons. They are excluded from
// the denominator and listed with their reason in the dump.
var staticSkips = []struct {
	re     *regexp.Regexp
	reason string
}{
	{regexp.MustCompile(`--expose[-_]internals`), "needs --expose-internals"},
	{regexp.MustCompile(`\binternalBinding\(`), "uses internalBinding"},
	{regexp.MustCompile(`require\(['"]internal/`), "requires internal/ modules"},
	{regexp.MustCompile(`--allow[-_]natives[-_]syntax`), "needs V8 natives syntax"},
	{regexp.MustCompile(`--inspect|skipIfInspectorDisabled|require\(['"](node:)?inspector|common/inspector-helper`), "needs the inspector"},
	{regexp.MustCompile(`common/addons|build/\$\{common\.buildType\}|\.node['"]\)`), "needs a native addon"},
	{regexp.MustCompile(`--expose-externalize-string|--experimental-sea|common/sea`), "needs a V8/SEA-only feature"},
}

var flagsLine = regexp.MustCompile(`(?m)^//\s*Flags:\s*(.*)$`)

// discoverNodeTests lists test-*.{js,mjs,cjs} in the given suites of a
// Node checkout, applying -pattern (a glob on the file name) and the static
// skip rules.
func discoverNodeTests(root string, suites []string, pattern string) ([]nodeTest, error) {
	var tests []nodeTest
	for _, suite := range suites {
		dir := filepath.Join(root, "test", suite)
		entries, err := os.ReadDir(dir)
		if err != nil {
			return nil, fmt.Errorf("%s: %w (run scripts/scoreboard/setup-node-tests.sh)", dir, err)
		}
		for _, e := range entries {
			name := e.Name()
			if e.IsDir() || !strings.HasPrefix(name, "test-") {
				continue
			}
			switch filepath.Ext(name) {
			case ".js", ".mjs", ".cjs":
			default:
				continue
			}
			if pattern != "" {
				if ok, _ := filepath.Match(pattern, name); !ok {
					continue
				}
			}
			p := filepath.Join(dir, name)
			src, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			t := nodeTest{ID: "node/" + suite + "/" + name, Path: p, Suite: suite}
			for _, m := range flagsLine.FindAllSubmatch(src, -1) {
				t.Flags = append(t.Flags, strings.Fields(string(m[1]))...)
			}
			head := string(src)
			for _, s := range staticSkips {
				if s.re.MatchString(head) {
					t.Skip = s.reason
					break
				}
			}
			tests = append(tests, t)
		}
	}
	sort.Slice(tests, func(i, j int) bool { return tests[i].ID < tests[j].ID })
	return tests, nil
}

// result is one scored item of either tier.
type result struct {
	ID      string        `json:"id"`
	Tier    string        `json:"tier"`  // "node" or "probe"
	Group   string        `json:"group"` // module bucket or probe name
	Status  string        `json:"status"`
	Reason  string        `json:"reason,omitempty"` // skip reason or normalised failure
	Message string        `json:"message,omitempty"`
	Exit    int           `json:"exit"`
	Elapsed time.Duration `json:"elapsed_ns"`
	Output  string        `json:"output,omitempty"` // tail of stderr+stdout on failure
}

const (
	stPass    = "pass"
	stFail    = "fail"
	stTimeout = "timeout"
	stSkip    = "skip"
)

var selfSkip = regexp.MustCompile(`(?m)^1\.\.0 # Skipped: ?(.*)$`)

// runNodeTests runs every non-skipped test under bin with -j workers.
// Each worker has its own TEST_THREAD_ID (so test/common/tmpdir gives it a
// private .tmp.N directory under tmpRoot) and its own NODE_COMMON_PORT.
func runNodeTests(ctx context.Context, bin string, tests []nodeTest, ref map[string]refEntry, jobs int, timeout time.Duration, tmpRoot string, progress func(int, int)) []result {
	results := make([]result, len(tests))
	idx := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	done := 0
	for w := 0; w < jobs; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			env := baseEnv(
				"NODE_TEST_DIR="+tmpRoot,
				fmt.Sprintf("TEST_THREAD_ID=%d", w),
				fmt.Sprintf("NODE_COMMON_PORT=%d", 12346+w*16),
				"NODE_SKIP_FLAG_CHECK=1",
				"NODE_NO_WARNINGS=",
			)
			for i := range idx {
				results[i] = runNodeTest(ctx, bin, tests[i], ref, env, timeout)
				mu.Lock()
				done++
				if progress != nil {
					progress(done, len(tests))
				}
				mu.Unlock()
			}
		}(w)
	}
	for i := range tests {
		if ctx.Err() != nil {
			break
		}
		idx <- i
	}
	close(idx)
	wg.Wait()
	return results
}

func runNodeTest(ctx context.Context, bin string, t nodeTest, ref map[string]refEntry, env []string, timeout time.Duration) result {
	r := result{ID: t.ID, Tier: "node", Group: moduleBucket(filepath.Base(t.Path))}
	if t.Skip != "" {
		r.Status, r.Reason = stSkip, t.Skip
		return r
	}
	if ref != nil {
		switch e, ok := ref[t.ID]; {
		case !ok:
		case e.status == '-':
			r.Status, r.Reason = stSkip, "fails under real node"
			return r
		case e.status == '~':
			r.Status, r.Reason = stSkip, "node: "+e.reason
			return r
		}
	}
	args := append(append([]string{}, t.Flags...), t.Path)
	// Tests run from the checkout root, as Node's tools/test.py does.
	root := filepath.Dir(filepath.Dir(filepath.Dir(t.Path)))
	res := run(ctx, bin, args, root, env, timeout)
	r.Exit, r.Elapsed = res.Exit, res.Elapsed
	switch {
	case res.TimedOut:
		r.Status, r.Reason = stTimeout, "timeout"
	case res.StartErr != nil && res.Exit == -1:
		r.Status, r.Reason = stFail, "cannot start: "+res.StartErr.Error()
	case res.Exit == 0:
		if m := selfSkip.FindSubmatch(res.Stdout); m != nil {
			r.Status, r.Reason = stSkip, "self-skipped: "+strings.TrimSpace(string(m[1]))
		} else {
			r.Status = stPass
		}
	default:
		r.Status = stFail
	}
	if r.Status == stFail || r.Status == stTimeout {
		out := string(res.Stderr) + "\n" + string(res.Stdout)
		r.Output = tail(out, 4096)
		if r.Status == stFail {
			r.Message = extractError(out, res.Exit)
			r.Reason = normaliseError(r.Message)
		}
	}
	return r
}

// multiWord are test-name prefixes that name one module across a dash.
var multiWord = []string{
	"child-process", "string-decoder", "async-hooks", "async-local-storage",
	"async-wrap", "diagnostics-channel", "perf-hooks", "trace-events",
	"worker-threads", "web-locks", "event-emitter", "event-target",
	"source-map", "single-executable", "abort-controller", "file-url",
}

// moduleBucket maps "test-fs-readfile.js" to "fs", "test-child-process-exec.js"
// to "child-process": the builtin (or topic) a test exercises.
func moduleBucket(name string) string {
	n := strings.TrimPrefix(name, "test-")
	n = strings.TrimSuffix(n, filepath.Ext(n))
	for _, mw := range multiWord {
		if n == mw || strings.HasPrefix(n, mw+"-") {
			return mw
		}
	}
	if i := strings.IndexByte(n, '-'); i > 0 {
		n = n[:i]
	}
	return n
}

// refEntry is one line of the reference dump made under real Node.
type refEntry struct {
	status byte
	reason string
}

func tail(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

var (
	psErrorRe   = regexp.MustCompile(`PS\d+ \[ERROR\]: \{message: "`)
	nameFieldRe = regexp.MustCompile(`\bname: "([A-Za-z]*Error)"`)
	uncaughtRe  = regexp.MustCompile(`(?m)^Uncaught (?:exception|error)?:? ?(.+)$`)
	errLineRe   = regexp.MustCompile(`(?m)^\s*((?:[A-Z][A-Za-z]*)?Error(?: \[[A-Z_0-9]+\])?: .+)$`)
	psLineRe    = regexp.MustCompile(`(?m)^(PS\d+ \[[A-Z]+\]: .+)$`)
)

// extractError picks the line that best names why a run failed: paserati's
// "PS4001 [ERROR]: {message: ...}" form, an "Uncaught exception: ..." line,
// or the first "XxxError: ..." line, falling back to the exit status.
func extractError(out string, exit int) string {
	if loc := psErrorRe.FindStringIndex(out); loc != nil {
		rest := out[loc[1]:]
		full := rest
		for _, end := range []string{`", stack: "`, `", name: "`, `"}`} {
			if i := strings.Index(full, end); i >= 0 {
				full = full[:i]
			}
		}
		msg := summariseMessage(full)
		block := rest
		if len(block) > 4000 {
			block = block[:4000]
		}
		if m := nameFieldRe.FindStringSubmatch(block); m != nil {
			return m[1] + ": " + msg
		}
		return msg
	}
	if m := uncaughtRe.FindStringSubmatchIndex(out); m != nil {
		return summariseMessage(out[m[2]:])
	}
	if m := errLineRe.FindStringSubmatchIndex(out); m != nil {
		return summariseMessage(out[m[2]:])
	}
	if m := psLineRe.FindStringSubmatch(out); m != nil {
		return strings.TrimSpace(m[1])
	}
	if exit < 0 {
		return "killed by signal"
	}
	return fmt.Sprintf("exit code %d, no error message", exit)
}

// summariseMessage keeps an error message's first line and, for Node's
// multi-line assertion messages ("Expected values to be strictly equal:"
// followed by "1 !== 2" or a +/- diff), the first two lines of detail, so
// that the cluster key says what was compared rather than only that a
// comparison failed.
func summariseMessage(full string) string {
	var head string
	var detail []string
	lines := strings.Split(full, "\n")
	if len(lines) > 40 {
		lines = lines[:40]
	}
	for _, l := range lines {
		t := strings.TrimSpace(l)
		switch {
		case t == "":
			continue
		case head == "":
			head = t
			continue
		case strings.HasPrefix(t, "at ") || strings.HasPrefix(t, "^"):
			// A stack frame or caret line: the message is over.
			if head != "" {
				goto done
			}
			continue
		case t == "+ actual - expected" || t == "Comparison {" || t == "}" || t == "{" || t == "[" || t == "]" || t == "..." || strings.HasPrefix(t, "… Lines skipped"):
			continue
		}
		if !strings.HasSuffix(head, ":") {
			break
		}
		detail = append(detail, strings.Join(strings.Fields(t), " "))
		if len(detail) == 2 {
			break
		}
	}
done:
	if len(detail) > 0 {
		return head + " " + strings.Join(detail, " / ")
	}
	return head
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

var (
	normPath   = regexp.MustCompile(`(^|[\s'"(=\[])(?:file://)?/[^\s'"(),:]+(?::\d+)*`)
	normNumber = regexp.MustCompile(`\b\d+(?:\.\d+)?\b`)
	normHex    = regexp.MustCompile(`\b0x[0-9a-fA-F]+\b`)
	normLongQ  = regexp.MustCompile(`'[^']{40,}'|"[^"]{40,}"`)
	normSpace  = regexp.MustCompile(`\s+`)
)

// normaliseError turns a failure message into a cluster key: paths,
// numbers and long quoted literals are replaced so that the same root
// cause in different tests lands in the same bucket.
func normaliseError(msg string) string {
	s := normPath.ReplaceAllString(msg, "${1}<path>")
	s = normHex.ReplaceAllString(s, "<hex>")
	s = normNumber.ReplaceAllString(s, "N")
	s = normLongQ.ReplaceAllString(s, "<str>")
	s = normSpace.ReplaceAllString(strings.TrimSpace(s), " ")
	if len(s) > 140 {
		s = s[:140] + "…"
	}
	return s
}

// loadDump reads a dump file: "+id", "-id" or "~id<TAB>reason" lines after
// an optional "# ..." header.
func loadDump(path string) (map[string]refEntry, string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer f.Close()
	out := map[string]refEntry{}
	header := ""
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "#") {
			if header == "" {
				header = line
			}
			continue
		}
		if len(line) < 2 {
			continue
		}
		id, reason, _ := strings.Cut(line[1:], "\t")
		switch line[0] {
		case '+', '-', '~':
			out[id] = refEntry{status: line[0], reason: reason}
		}
	}
	return out, header, sc.Err()
}
