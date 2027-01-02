package host

import (
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"
)

// installPathExtras wires the path modules together the way Node's are
// (path.posix === require("path/posix"), path.posix.win32 ===
// path.win32, ...) and adds path.matchesGlob to all three.
// matchesGlob is path.matchesGlob: minimatch semantics as Node configures
// them (no negation, no comments, dotfiles only matched explicitly, `**`
// never entering dot directories; on win32 a backslash separates path
// segments rather than escaping).
func matchesGlob(path, pattern string, win bool) bool {
	split := func(s string) []string {
		if win {
			s = strings.ReplaceAll(s, `\`, "/")
		}
		return strings.Split(s, "/")
	}
	opts := globOptionsFor(win)
	pathSegs := split(path)
	for _, expanded := range expandBraces(pattern) {
		if globMatchSegments(split(expanded), pathSegs, opts) {
			return true
		}
	}
	return false
}

// matchesIgnoreGlob matches a name fs.watch reports against a string of its
// ignore option: like matchesGlob, except that a pattern without a slash
// also matches the base name, and case is ignored throughout.
func matchesIgnoreGlob(name, pattern string) bool {
	opts := globOptionsFor(runtime.GOOS == "windows")
	opts.magicOnly = false
	pathSegs := strings.Split(filepath.ToSlash(name), "/")
	for _, expanded := range expandBraces(pattern) {
		segs := strings.Split(expanded, "/")
		target := pathSegs
		if len(segs) == 1 {
			target = pathSegs[len(pathSegs)-1:]
		}
		if globMatchSegments(segs, target, opts) {
			return true
		}
	}
	return false
}

// pathGlobOptions: win reads a backslash as a separator, fold ignores case,
// as Node does on the systems whose file names do, and with magicOnly only
// in segments that have a wildcard.
type pathGlobOptions struct{ win, fold, magicOnly bool }

func globOptionsFor(win bool) pathGlobOptions {
	return pathGlobOptions{win: win, fold: runtime.GOOS == "darwin" || runtime.GOOS == "windows", magicOnly: true}
}

func globMatchSegments(pattern, path []string, opts pathGlobOptions) bool {
	if len(pattern) == 0 {
		// A trailing slash of the path is nothing more to match.
		return len(path) == 0 || (len(path) == 1 && path[0] == "")
	}
	if pattern[0] == "**" {
		rest := pattern[1:]
		if len(rest) == 0 {
			// A trailing ** needs at least one (possibly empty) segment.
			if len(path) == 0 {
				return false
			}
			for _, seg := range path {
				if strings.HasPrefix(seg, ".") {
					return false
				}
			}
			return true
		}
		for i := 0; i <= len(path); i++ {
			if globMatchSegments(rest, path[i:], opts) {
				return true
			}
			if i < len(path) && strings.HasPrefix(path[i], ".") {
				return false
			}
		}
		return false
	}
	if len(path) == 0 {
		return false
	}
	if !globMatchSegment(pattern[0], path[0], opts) {
		return false
	}
	return globMatchSegments(pattern[1:], path[1:], opts)
}

var globSegmentCache sync.Map // pattern -> *regexp.Regexp

func globMatchSegment(pattern, seg string, opts pathGlobOptions) bool {
	if strings.HasPrefix(seg, ".") && !strings.HasPrefix(pattern, ".") {
		return false
	}
	// Wildcards never stand for "." or "..".
	if (seg == "." || seg == "..") && pattern != seg {
		return false
	}
	return globSegmentMatches(pattern, seg, opts)
}

func globSegmentMatches(pattern, seg string, opts pathGlobOptions) bool {
	if open := strings.Index(pattern, "!("); open >= 0 {
		return globMatchNegated(pattern, open, seg, opts)
	}
	key := pattern
	if opts.win {
		key = "w\x00" + key
	}
	fold := opts.fold && (!opts.magicOnly || globSegmentHasMagic(pattern))
	if fold {
		key = "f\x00" + key
	}
	cached, ok := globSegmentCache.Load(key)
	if !ok {
		expr := "^" + pathGlobSegmentRegexp(pattern, opts.win) + "$"
		if fold {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			re = regexp.MustCompile("^" + regexp.QuoteMeta(pattern) + "$")
		}
		cached, _ = globSegmentCache.LoadOrStore(key, re)
	}
	return cached.(*regexp.Regexp).MatchString(seg)
}

var singleCharClass = regexp.MustCompile(`\[[^]!^\\]\]`)

// globSegmentHasMagic reports whether a segment is more than a literal: a
// class of one character is not.
func globSegmentHasMagic(pattern string) bool {
	pattern = singleCharClass.ReplaceAllString(pattern, "")
	return strings.ContainsAny(pattern, "*?[") || strings.Contains(pattern, "+(") || strings.Contains(pattern, "@(")
}

// globMatchNegated matches pre!(a|b)post, which RE2 cannot express: some
// split of seg has pre before it, post after it and none of the
// alternatives between.
func globMatchNegated(pattern string, open int, seg string, opts pathGlobOptions) bool {
	depth, shut := 0, -1
	for i := open + 1; i < len(pattern) && shut < 0; i++ {
		switch pattern[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				shut = i
			}
		}
	}
	if shut < 0 {
		return seg == pattern
	}
	pre, post := pattern[:open], pattern[shut+1:]
	alternatives := strings.Split(pattern[open+2:shut], "|")
	for i := 0; i <= len(seg); i++ {
		if !globSegmentMatches(pre, seg[:i], opts) {
			continue
		}
	between:
		for j := i; j <= len(seg); j++ {
			if !globSegmentMatches(post, seg[j:], opts) {
				continue
			}
			for _, alternative := range alternatives {
				if globSegmentMatches(alternative, seg[i:j], opts) {
					continue between
				}
			}
			return true
		}
	}
	return false
}

func pathGlobSegmentRegexp(pattern string, win bool) string {
	var b strings.Builder
	var groups []rune // the kinds of the extglobs that are open
	runes := []rune(pattern)
	for i := 0; i < len(runes); i++ {
		c := runes[i]
		if strings.ContainsRune("@?+*", c) && i+1 < len(runes) && runes[i+1] == '(' && globGroupCloses(runes[i+1:]) {
			groups = append(groups, c)
			b.WriteString("(?:")
			i++
			continue
		}
		switch c {
		case '|':
			if len(groups) > 0 {
				b.WriteByte('|')
			} else {
				b.WriteString(`\|`)
			}
		case ')':
			if len(groups) == 0 {
				b.WriteString(`\)`)
				continue
			}
			b.WriteByte(')')
			if kind := groups[len(groups)-1]; kind != '@' {
				b.WriteRune(kind)
			}
			groups = groups[:len(groups)-1]
		case '*':
			for i+1 < len(runes) && runes[i+1] == '*' && !(i+2 < len(runes) && runes[i+2] == '(') {
				i++
			}
			b.WriteString(".*")
		case '?':
			b.WriteString(".")
		case '[':
			if class, end := globClass(runes, i); end >= 0 {
				b.WriteString(class)
				i = end
			} else {
				b.WriteString(regexp.QuoteMeta("["))
			}
		case '\\':
			if !win && i+1 < len(runes) {
				i++
				b.WriteString(regexp.QuoteMeta(string(runes[i])))
			} else {
				b.WriteString(regexp.QuoteMeta(string(c)))
			}
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	return b.String()
}

// globGroupCloses reports whether the ( that starts runes has its ).
func globGroupCloses(runes []rune) bool {
	depth := 0
	for _, r := range runes {
		switch r {
		case '(':
			depth++
		case ')':
			if depth--; depth == 0 {
				return true
			}
		}
	}
	return false
}

// globClass translates the bracket expression that starts at runes[start],
// [:name:] classes included, and says where it ends; -1 if it does not.
func globClass(runes []rune, start int) (string, int) {
	var b strings.Builder
	b.WriteByte('[')
	i := start + 1
	if i < len(runes) && (runes[i] == '!' || runes[i] == '^') {
		b.WriteByte('^')
		i++
	}
	for first := true; i < len(runes); i, first = i+1, false {
		r := runes[i]
		if r == ']' && !first {
			b.WriteByte(']')
			return b.String(), i
		}
		if r == '[' && i+1 < len(runes) && runes[i+1] == ':' {
			rest := string(runes[i:])
			if end := strings.Index(rest, ":]"); end > 0 && posixClasses[rest[2:end]] {
				b.WriteString(rest[:end+2])
				i += utf8.RuneCountInString(rest[:end+2]) - 1
				continue
			}
		}
		if r == '\\' || r == ']' || r == '[' || r == '^' {
			b.WriteByte('\\')
		}
		b.WriteRune(r)
	}
	return "", -1
}

var posixClasses = map[string]bool{"alnum": true, "alpha": true, "ascii": true, "blank": true, "cntrl": true,
	"digit": true, "graph": true, "lower": true, "print": true, "punct": true, "space": true, "upper": true,
	"word": true, "xdigit": true}

// expandBraces expands {a,b} alternatives (nested too) into every
// pattern they stand for.
func expandBraces(pattern string) []string {
	depth, start := 0, -1
	for i := 0; i < len(pattern); i++ {
		switch pattern[i] {
		case '\\':
			i++
		case '{':
			if depth == 0 {
				start = i
			}
			depth++
		case '}':
			if depth == 0 {
				continue
			}
			depth--
			if depth == 0 {
				body := pattern[start+1 : i]
				parts := splitTopLevelCommas(body)
				if len(parts) < 2 {
					if parts = braceRange(body); parts == nil {
						continue
					}
				}
				var out []string
				for _, part := range parts {
					out = append(out, expandBraces(pattern[:start]+part+pattern[i+1:])...)
				}
				return out
			}
		}
	}
	return []string{pattern}
}

// braceRange is what {1..4} or {a..e} stands for, nil for anything else.
func braceRange(body string) []string {
	from, to, ok := strings.Cut(body, "..")
	if !ok {
		return nil
	}
	lo, errLo := strconv.Atoi(from)
	hi, errHi := strconv.Atoi(to)
	letters := false
	if errLo != nil || errHi != nil {
		if len(from) != 1 || len(to) != 1 || !unicode.IsLetter(rune(from[0])) || !unicode.IsLetter(rune(to[0])) {
			return nil
		}
		lo, hi, letters = int(from[0]), int(to[0]), true
	}
	step := 1
	if lo > hi {
		step = -1
	}
	if (hi-lo)*step > 10000 {
		return nil
	}
	var parts []string
	for n := lo; ; n += step {
		if letters {
			parts = append(parts, string(rune(n)))
		} else {
			parts = append(parts, strconv.Itoa(n))
		}
		if n == hi {
			return parts
		}
	}
}

func splitTopLevelCommas(s string) []string {
	var parts []string
	depth, last := 0, 0
	for i := 0; i < len(s); i++ {
		switch s[i] {
		case '\\':
			i++
		case '{':
			depth++
		case '}':
			depth--
		case ',':
			if depth == 0 {
				parts = append(parts, s[last:i])
				last = i + 1
			}
		}
	}
	return append(parts, s[last:])
}
