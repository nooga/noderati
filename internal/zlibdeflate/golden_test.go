package zlibdeflate

import (
	"bufio"
	"bytes"
	"compress/flate"
	"crypto/sha1"
	"encoding/hex"
	"io"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// The golden file holds SHA-1s of real Node's zlib output (Node linked
// against zlib 1.2.12) for the inputs below; testdata/gen_node_golden.js
// regenerates it. These generators must stay byte-identical to that
// script's.

func xorshift(seed uint32) func() uint32 {
	x := seed
	if x == 0 {
		x = 1
	}
	return func() uint32 {
		x ^= x << 13
		x ^= x >> 17
		x ^= x << 5
		return x
	}
}

func genRandom(n int, seed uint32) []byte {
	r := xorshift(seed)
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(r())
	}
	return b
}

var goldenWords = []string{"the", "quick", "brown", "fox", "jumps", "over", "lazy", "dog", "lorem", "ipsum", "dolor", "sit", "amet",
	"function", "return", "const", "let", "{", "}", "(", ")", ";", "\n", "  ", "zlib", "deflate", "inflate", "window", "hash"}

func genText(n int, seed uint32) []byte {
	r := xorshift(seed)
	var b bytes.Buffer
	for b.Len() < n {
		w := goldenWords[r()%uint32(len(goldenWords))]
		sep := " "
		if r()%7 == 0 {
			sep = "\n"
		}
		b.WriteString(w)
		b.WriteString(sep)
	}
	return b.Bytes()[:n]
}

func genLow(n int, seed uint32) []byte {
	r := xorshift(seed)
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(97 + r()%4)
	}
	return b
}

func genRuns(n int, seed uint32) []byte {
	r := xorshift(seed)
	b := make([]byte, n)
	for i := 0; i < n; {
		c, l := byte(r()), int(1+r()%600)
		for k := 0; k < l && i < n; k++ {
			b[i] = c
			i++
		}
	}
	return b
}

func concat(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

var goldenInputs = sync.OnceValue(func() map[string][]byte {
	return map[string][]byte{
		"empty": {},
		"tiny":  []byte("hello"),
		"text":  genText(65536+123, 1),
		"rand":  genRandom(40000, 2),
		"low":   genLow(70000, 3),
		"runs":  genRuns(90000, 4),
		"zeros": make([]byte, 100000),
		"mixed": concat(genText(20000, 5), genRandom(30000, 6), genText(20000, 5), make([]byte, 5000)),
		"big":   concat(genText(1500000, 7), genRandom(300000, 8), genLow(700000, 9)),
	}
})

var goldenDicts = map[string][]byte{"none": nil, "small": genText(3000, 11), "large": genText(40000, 12)}

var wrapModes = map[string]Mode{"raw": ModeRaw, "deflate": ModeDeflate, "gzip": ModeGzip}

type step struct {
	n      int // bytes to write (-1: none)
	flush  int
	params []int
}

var procPlans = map[string][]step{
	"noflush": {{1000, NoFlush, nil}, {5000, NoFlush, nil}, {20000, NoFlush, nil}},
	"sync":    {{1000, SyncFlush, nil}, {5000, SyncFlush, nil}, {0, SyncFlush, nil}, {20000, NoFlush, nil}, {10, SyncFlush, nil}},
	"full":    {{1000, FullFlush, nil}, {5000, FullFlush, nil}, {20000, NoFlush, nil}, {10, FullFlush, nil}},
	"partial": {{1000, PartialFlush, nil}, {3, PartialFlush, nil}, {0, PartialFlush, nil}, {20000, PartialFlush, nil}},
	"block":   {{1000, Block, nil}, {3, Block, nil}, {0, Block, nil}, {20000, Block, nil}, {7, SyncFlush, nil}},
	"mixed": {{1, NoFlush, nil}, {2, Block, nil}, {3, PartialFlush, nil}, {4, SyncFlush, nil}, {5, FullFlush, nil},
		{40000, NoFlush, nil}, {100, PartialFlush, nil}},
}

// Stream plans: n >= 0 is write(n bytes); n == -1 is flush(flush); params
// non-nil is params(level, strategy).
var streamPlans = map[string][]step{
	"writes": {{100, 0, nil}, {30000, 0, nil}, {1, 0, nil}, {20000, 0, nil}},
	"flushes": {{100, 0, nil}, {-1, SyncFlush, nil}, {30000, 0, nil}, {-1, FullFlush, nil}, {5, 0, nil},
		{-1, PartialFlush, nil}, {7, 0, nil}, {-1, Block, nil}, {-1, SyncFlush, nil}, {20000, 0, nil}},
	"params": {{10000, 0, nil}, {-1, 0, []int{9, 0}}, {20000, 0, nil}, {-1, 0, []int{0, 0}}, {20000, 0, nil},
		{-1, 0, []int{1, 3}}, {5000, 0, nil}, {-1, 0, []int{6, 2}}, {100, 0, nil}, {-1, 0, []int{4, 1}}},
	"params0": {{-1, 0, []int{1, 0}}, {30000, 0, nil}, {-1, 0, []int{0, 0}}, {40000, 0, nil}, {-1, 0, []int{6, 0}}, {3000, 0, nil}},
}

func mustHandle(t *testing.T, mode Mode, level, wb, ml, strategy, chunk int, dict []byte) *NodeHandle {
	t.Helper()
	h, err := NewNodeHandle(mode, level, wb, ml, strategy, chunk, dict, 19)
	if err != nil {
		t.Fatalf("NewNodeHandle: %v", err)
	}
	return h
}

func mustWrite(t *testing.T, h *NodeHandle, b []byte, flush int, streaming bool) []byte {
	t.Helper()
	out, err := h.Write(b, flush, streaming)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	return out
}

func atoi(t *testing.T, s string) int {
	v, err := strconv.Atoi(s)
	if err != nil {
		t.Fatalf("bad golden number %q", s)
	}
	return v
}

// runGolden computes the output for one golden line (without its
// trailing sha1/length fields).
func runGolden(t *testing.T, f []string) []byte {
	in := goldenInputs()
	switch f[0] {
	case "oneshot":
		// oneshot <input> <wrap> <level> <strategy> <wb> <ml> <chunk> <dict>
		h := mustHandle(t, wrapModes[f[2]], atoi(t, f[3]), atoi(t, f[5]), atoi(t, f[6]), atoi(t, f[4]), atoi(t, f[7]), goldenDicts[f[8]])
		return mustWrite(t, h, in[f[1]], Finish, false)
	case "proc":
		// proc <wrap> <plan> <level> <strategy>: minizlib-style sync writes.
		h := mustHandle(t, wrapModes[f[1]], atoi(t, f[3]), 15, 8, atoi(t, f[4]), DefaultChunkSize, nil)
		src := in["mixed"]
		var out []byte
		off := 0
		for _, st := range procPlans[f[2]] {
			out = append(out, mustWrite(t, h, src[off:off+st.n], st.flush, false)...)
			off += st.n
		}
		return append(out, mustWrite(t, h, src[off:], Finish, false)...)
	case "stream":
		// stream <wrap> <plan> <level> <chunk>: the call sequence a zlib
		// stream issues for write()/flush()/params()/end(rest).
		level, strategy := atoi(t, f[3]), 0
		h := mustHandle(t, wrapModes[f[1]], level, 15, 8, strategy, atoi(t, f[4]), nil)
		src := in["mixed"]
		var out []byte
		off := 0
		for _, st := range streamPlans[f[2]] {
			switch {
			case st.params != nil:
				if st.params[0] != level || st.params[1] != strategy {
					out = append(out, mustWrite(t, h, nil, SyncFlush, true)...)
					if err := h.Params(st.params[0], st.params[1]); err != nil {
						t.Fatalf("Params: %v", err)
					}
					level, strategy = st.params[0], st.params[1]
				}
			case st.n < 0:
				out = append(out, mustWrite(t, h, nil, st.flush, true)...)
			default:
				out = append(out, mustWrite(t, h, src[off:off+st.n], NoFlush, true)...)
				off += st.n
			}
		}
		out = append(out, mustWrite(t, h, src[off:], Finish, true)...)
		return append(out, mustWrite(t, h, nil, Finish, true)...)
	}
	t.Fatalf("unknown golden kind %q", f[0])
	return nil
}

func TestNodeGolden(t *testing.T) {
	fh, err := os.Open("testdata/node_golden.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	cases, failed := 0, 0
	for sc.Scan() {
		line := sc.Text()
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		if testing.Short() && strings.Contains(line, " big ") {
			continue
		}
		cases++
		wantSum, wantLen := f[len(f)-2], atoi(t, f[len(f)-1])
		out := runGolden(t, f[:len(f)-2])
		sum := sha1.Sum(out)
		if got := hex.EncodeToString(sum[:]); got != wantSum || len(out) != wantLen {
			failed++
			if failed <= 20 {
				t.Errorf("%s: got %s %d", line, got, len(out))
			}
		}
		// Whatever the bytes, they must inflate back to the input.
		if f[0] == "oneshot" && f[2] == "raw" && f[8] == "none" {
			back, err := io.ReadAll(flate.NewReader(bytes.NewReader(out)))
			if err != nil || !bytes.Equal(back, goldenInputs()[f[1]]) {
				t.Errorf("%s: does not round-trip (%v)", line, err)
			}
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if failed > 0 {
		t.Errorf("%d of %d golden cases differ from Node", failed, cases)
	}
	t.Logf("%d golden cases", cases)
}
