package main

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

type tally struct {
	pass, fail, timeout, skip int
}

func (t tally) ran() int { return t.pass + t.fail + t.timeout }

func pct(a, b int) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f%%", 100*float64(a)/float64(b))
}

func printSummary(w io.Writer, all []result, nodeTier, probeTier bool, nClusters, nModules int, verbose bool, tag string, elapsed time.Duration) {
	var nodeRes, probeRes []result
	for _, r := range all {
		if r.Tier == "node" {
			nodeRes = append(nodeRes, r)
		} else {
			probeRes = append(probeRes, r)
		}
	}

	if nodeTier {
		var tot tally
		byMod := map[string]*tally{}
		skipWhy := map[string]int{}
		for _, r := range nodeRes {
			m := byMod[r.Group]
			if m == nil {
				m = &tally{}
				byMod[r.Group] = m
			}
			switch r.Status {
			case stPass:
				tot.pass++
				m.pass++
			case stFail:
				tot.fail++
				m.fail++
			case stTimeout:
				tot.timeout++
				m.timeout++
			default:
				tot.skip++
				m.skip++
				why := r.Reason
				if strings.HasPrefix(why, "self-skipped") {
					why = "self-skipped (common.skip)"
				} else if strings.HasPrefix(why, "node: ") {
					why = "skipped under real node"
				}
				skipWhy[why]++
			}
		}
		fmt.Fprintf(w, "\n== Tier 1: Node test suite (%s) ==\n", tag)
		fmt.Fprintf(w, "PASS %d / %d run = %s   (fail %d, timeout %d; %d skipped, %d total)\n",
			tot.pass, tot.ran(), pct(tot.pass, tot.ran()), tot.fail, tot.timeout, tot.skip, len(nodeRes))
		var whys []string
		for k := range skipWhy {
			whys = append(whys, k)
		}
		sort.Slice(whys, func(i, j int) bool { return skipWhy[whys[i]] > skipWhy[whys[j]] })
		for _, k := range whys {
			fmt.Fprintf(w, "  skipped %5d  %s\n", skipWhy[k], k)
		}

		var mods []string
		for k, t := range byMod {
			if t.ran() > 0 {
				mods = append(mods, k)
			}
		}
		sort.Slice(mods, func(i, j int) bool {
			a, b := byMod[mods[i]], byMod[mods[j]]
			if a.ran() != b.ran() {
				return a.ran() > b.ran()
			}
			return mods[i] < mods[j]
		})
		shown := mods
		if nModules > 0 && len(shown) > nModules {
			shown = shown[:nModules]
		}
		fmt.Fprintf(w, "\nPer module (largest %d of %d by tests run):\n", len(shown), len(mods))
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', tabwriter.AlignRight)
		fmt.Fprintln(tw, "module\tpass\trun\trate\ttimeout\tskipped\t")
		for _, k := range shown {
			t := byMod[k]
			fmt.Fprintf(tw, "%s\t%d\t%d\t%s\t%d\t%d\t\n", k, t.pass, t.ran(), pct(t.pass, t.ran()), t.timeout, t.skip)
		}
		tw.Flush()

		printClusters(w, nodeRes, nClusters)
		if verbose {
			fmt.Fprintln(w, "\nFailing tests:")
			for _, r := range nodeRes {
				if r.Status == stFail || r.Status == stTimeout {
					fmt.Fprintf(w, "  %s: %s\n", r.ID, firstNonEmpty(r.Message, r.Reason))
				}
			}
		}
	}

	if probeTier {
		var match, conclusive int
		fmt.Fprintf(w, "\n== Tier 2: package probes (stdout vs real node) ==\n")
		tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
		for _, r := range probeRes {
			detail := firstNonEmpty(r.Message, r.Reason)
			if r.Status == stPass {
				detail = fmt.Sprintf("identical (%.1fs)", r.Elapsed.Seconds())
			}
			if r.Status != stInconclusive {
				conclusive++
			}
			if r.Status == stPass {
				match++
			}
			fmt.Fprintf(tw, "  %s\t%s\t%s\n", r.Group, r.Status, clip(detail, 150))
		}
		tw.Flush()
		fmt.Fprintf(w, "MATCH %d / %d conclusive probes = %s   (%d inconclusive)\n",
			match, conclusive, pct(match, conclusive), len(probeRes)-conclusive)
	}
	fmt.Fprintf(w, "\n(%s)\n", elapsed.Round(time.Second))
}

// printClusters groups tier-1 failures by normalised message, largest
// first, with one example test per cluster.
func printClusters(w io.Writer, res []result, n int) {
	type cluster struct {
		key     string
		count   int
		example string
		mods    map[string]bool
	}
	by := map[string]*cluster{}
	for _, r := range res {
		if r.Status != stFail && r.Status != stTimeout {
			continue
		}
		c := by[r.Reason]
		if c == nil {
			c = &cluster{key: r.Reason, example: r.ID, mods: map[string]bool{}}
			by[r.Reason] = c
		}
		c.count++
		c.mods[r.Group] = true
	}
	var cs []*cluster
	for _, c := range by {
		cs = append(cs, c)
	}
	sort.Slice(cs, func(i, j int) bool {
		if cs[i].count != cs[j].count {
			return cs[i].count > cs[j].count
		}
		return cs[i].key < cs[j].key
	})
	if n > len(cs) {
		n = len(cs)
	}
	fmt.Fprintf(w, "\nTop %d failure clusters (of %d):\n", n, len(cs))
	for _, c := range cs[:n] {
		fmt.Fprintf(w, "  %5d  %s\n         e.g. %s  (%d modules)\n", c.count, c.key, strings.TrimPrefix(c.example, "node/"), len(c.mods))
	}
}

// printDiff compares this run with a baseline dump like paserati-test262
// -diff: "+id" newly passing, "-id" newly failing. Only ids present in both
// and conclusive in both are compared. Returns the number of regressions.
func printDiff(w io.Writer, base map[string]refEntry, baseHeader, header string, all []result, flaky map[string]bool) int {
	var fixed, broke, flips []string
	onlyCur := 0
	seen := 0
	for _, r := range all {
		b, ok := base[r.ID]
		if !ok {
			onlyCur++
			continue
		}
		seen++
		cur := dumpLine(r)[0]
		if flaky[r.ID] && b.status != cur && b.status != '~' && cur != '~' {
			flips = append(flips, string(cur)+r.ID)
			continue
		}
		switch {
		case b.status == '-' && cur == '+':
			fixed = append(fixed, r.ID)
		case b.status == '+' && cur == '-':
			broke = append(broke, r.ID)
		}
	}
	fmt.Fprintf(w, "\n== Diff vs baseline ==\n")
	if strip(baseHeader) != strip(header) {
		fmt.Fprintf(w, "note: baseline was made with a different setup:\n  baseline: %s\n  this run: %s\n", baseHeader, header)
	}
	for _, id := range fixed {
		fmt.Fprintf(w, "+%s\n", id)
	}
	for _, id := range broke {
		fmt.Fprintf(w, "-%s\n", id)
	}
	for _, f := range flips {
		fmt.Fprintf(w, "%s  (known flaky, not counted)\n", f)
	}
	fmt.Fprintf(w, "new passes: %d   new failures: %d   net %+d   (compared %d; %d not in baseline; %d known-flaky flips)\n",
		len(fixed), len(broke), len(fixed)-len(broke), seen, onlyCur, len(flips))
	return len(broke)
}

func strip(h string) string { return strings.TrimSpace(h) }
