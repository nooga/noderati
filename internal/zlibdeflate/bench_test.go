package zlibdeflate

import (
	"bytes"
	"compress/flate"
	"fmt"
	"testing"
)

// BenchmarkDeflate compares this port (driven as deflateRawSync would)
// with compress/flate, which is what noderati compressed with before.
func BenchmarkDeflate(b *testing.B) {
	inputs := []struct {
		name string
		data []byte
	}{
		{"text", genText(4<<20, 21)},
		{"random", genRandom(4<<20, 22)},
		{"mixed", concat(genText(2<<20, 23), genRandom(1<<20, 24), genLow(1<<20, 25))},
	}
	for _, in := range inputs {
		for _, level := range []int{1, 6, 9} {
			b.Run(fmt.Sprintf("%s/l%d/zlibdeflate", in.name, level), func(b *testing.B) {
				b.SetBytes(int64(len(in.data)))
				for b.Loop() {
					h, _ := NewNodeHandle(ModeRaw, level, 15, 8, DefaultStrategy, DefaultChunkSize, nil, 3)
					if _, err := h.Write(in.data, Finish, false); err != nil {
						b.Fatal(err)
					}
				}
			})
			b.Run(fmt.Sprintf("%s/l%d/compress-flate", in.name, level), func(b *testing.B) {
				b.SetBytes(int64(len(in.data)))
				var buf bytes.Buffer
				for b.Loop() {
					buf.Reset()
					w, _ := flate.NewWriter(&buf, level)
					w.Write(in.data)
					w.Close()
				}
			})
		}
	}
}
