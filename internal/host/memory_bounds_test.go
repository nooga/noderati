package host

import (
	"bytes"
	"compress/flate"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// These tests pin down code paths that used to hold a multiple of their
// input (or all of an unbounded output) in memory. Each runs the same
// script twice, with a tiny size and with a large one, and compares the
// bytes the Go heap allocated (runtime.MemStats.TotalAlloc, a cumulative
// counter, so it does not depend on when the GC runs). The difference is
// what the size costs, with module loading and startup subtracted. The
// large sizes are at most 256 MiB of *virtual* data and a regression costs
// at least twice the allowance, but the tests themselves stay under ~250 MB.

// allocatedBy runs src as a CommonJS main module (draining the event loop)
// and returns globalThis.__result plus the bytes the heap allocated while it
// ran, startup excluded.
func allocatedBy(t *testing.T, src string) (string, uint64) {
	t.Helper()
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	if _, errs := RunCJS(p, src, "/virtual/membounds.cjs"); len(errs) > 0 {
		t.Fatalf("RunCJS: %v", errs[0])
	}
	Finish(p)
	runtime.ReadMemStats(&after)
	got, _ := p.GetVM().GlobalObject.GetOwn("__result")
	return got.ToString(), after.TotalAlloc - before.TotalAlloc
}

// costOfSize runs script(small) and script(big) and returns the big run's
// result and how many more bytes it allocated than the small one.
func costOfSize(t *testing.T, script func(n int) string, small, big int) (string, int64) {
	t.Helper()
	_, base := allocatedBy(t, script(small))
	got, alloc := allocatedBy(t, script(big))
	return got, int64(alloc) - int64(base)
}

func mib(n int64) int64 { return n << 20 }

// Buffer.alloc(n) used to make the bytes twice: once to fill, once to copy
// into the ArrayBuffer (so Buffer.alloc(2**31) cost over 4 GB resident).
func TestBufferAllocHoldsOneCopy(t *testing.T) {
	const big = 128 << 20
	got, cost := costOfSize(t, func(n int) string {
		return `
const a = Buffer.alloc(` + strconv.Itoa(n) + `);
const b = Buffer.alloc(` + strconv.Itoa(n/4) + `, 7);
const c = Buffer.allocUnsafe(` + strconv.Itoa(n/4) + `);
globalThis.__result = [a.length, a[a.length - 1], b[b.length >> 1], c.length].join(",");
`
	}, 1<<10, big)
	if want := "134217728,0,7,33554432"; got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
	// 128 + 32 + 32 MiB legitimately; double copies would add another 192.
	if limit := mib(192 + 32); cost > limit {
		t.Fatalf("Buffer.alloc cost %d MiB, want at most %d MiB (one copy)", cost>>20, limit>>20)
	}
}

// Buffer.prototype.toString copied the whole buffer to decode a slice of it.
func TestBufferToStringSliceDoesNotCopyBuffer(t *testing.T) {
	const big = 128 << 20
	got, cost := costOfSize(t, func(n int) string {
		return `
const b = Buffer.alloc(` + strconv.Itoa(n) + `, 0x61);
globalThis.__result = b.toString("utf8", b.length - 20, b.length) + "|" + b.toString("latin1", 0, 4);
`
	}, 1<<10, big)
	if want := strings.Repeat("a", 20) + "|aaaa"; got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
	if limit := mib(128 + 24); cost > limit {
		t.Fatalf("toString(start, end) cost %d MiB for a %d MiB buffer, want at most %d MiB", cost>>20, big>>20, limit>>20)
	}
}

// An input too large for OpenSSL's int lengths is refused before it is
// copied (cipher update, SPKAC). cryptoMaxInput is lowered so the test need
// not allocate 2 GiB.
func TestCryptoOversizedInputRejectedBeforeCopy(t *testing.T) {
	old := cryptoMaxInput
	cryptoMaxInput = 1 << 10
	defer func() { cryptoMaxInput = old }()

	const big = 64 << 20
	got, cost := costOfSize(t, func(n int) string {
		return `
const crypto = require('crypto');
const input = Buffer.alloc(` + strconv.Itoa(n) + `);
const codes = [];
try {
  crypto.createCipheriv('aes-128-gcm', Buffer.alloc(16), Buffer.alloc(12)).update(input);
  codes.push('no error');
} catch (e) { codes.push(e.code + ':' + e.message); }
try { crypto.Certificate.verifySpkac(input); codes.push('no error'); } catch (e) { codes.push(e.name + ':' + e.code); }
try { crypto.Certificate.exportChallenge(input); codes.push('no error'); } catch (e) { codes.push(e.name + ':' + e.code); }
// Inputs under the limit still work.
const enc = crypto.createCipheriv('aes-128-gcm', Buffer.alloc(16), Buffer.alloc(12)).update(Buffer.alloc(1000));
codes.push(enc.length);
globalThis.__result = codes.join("|");
`
	}, 2<<10, big)
	want := "ERR_CRYPTO_INVALID_MESSAGELEN:Invalid message length|RangeError:ERR_OUT_OF_RANGE|RangeError:ERR_OUT_OF_RANGE|1000"
	if got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
	// Just the 64 MiB buffer; copying or encrypting it would double that.
	if limit := mib(64 + 24); cost > limit {
		t.Fatalf("cost %d MiB, want at most %d MiB (the input only)", cost>>20, limit>>20)
	}
}

// bombHex is a raw-deflate stream of n MiB of zeros.
func bombHex(t *testing.T, mibs int) string {
	t.Helper()
	var buf bytes.Buffer
	w, err := flate.NewWriter(&buf, 1)
	if err != nil {
		t.Fatal(err)
	}
	zeros := make([]byte, 1<<20)
	for i := 0; i < mibs; i++ {
		if _, err := w.Write(zeros); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(buf.Bytes())
}

// A decompression stream must stop at its highWaterMark: the old handle
// returned the whole output of a write at once, so a small bomb (Node's
// test-zlib-brotli-16GB) was decoded to the end in memory before any of it
// could be read.
func TestZlibStreamStopsAtHighWaterMark(t *testing.T) {
	small, big := bombHex(t, 1), bombHex(t, 256)
	got, cost := costOfSize(t, func(n int) string {
		hexStr := small
		if n > 1 {
			hexStr = big
		}
		return `
const zlib = require('zlib');
const { getDefaultHighWaterMark } = require('stream');
const d = zlib.createInflateRaw();
d.on('error', (e) => { globalThis.__result = 'error ' + e.message; });
d.end(Buffer.from('` + hexStr + `', 'hex'));
setTimeout(() => {
  globalThis.__result = 'buffered ' + d._readableState.buffer.length + ' of ' + getDefaultHighWaterMark() / d._chunkSize;
  d.destroy();
}, 300);
`
	}, 1, 2)
	if want := "buffered 4 of 4"; got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
	// The big bomb decodes to 256 MiB; beyond the (few hundred KB) input,
	// only a few chunks may have been produced.
	if limit := mib(8); cost > limit {
		t.Fatalf("a 256 MiB bomb left unread cost %d MiB, want at most %d MiB", cost>>20, limit>>20)
	}
}

// Output larger than one process() call's cap still arrives whole and in
// order, through the stream and through the one-shot synchronous API, and
// maxOutputLength is enforced against the sync API without buffering past it.
func TestZlibLargeOutputRoundTrip(t *testing.T) {
	got := runCJSResult(t, `
const zlib = require('zlib');
const crypto = require('crypto');
const out = [];
const src = Buffer.alloc(5 * 1024 * 1024 + 123);
for (let i = 0; i < src.length; i++) src[i] = (i * 31 + (i >> 8)) & 0xff;
const sum = (b) => crypto.createHash('sha1').update(b).digest('hex').slice(0, 8);
const gz = zlib.gzipSync(src);
out.push(sum(zlib.gunzipSync(gz)) === sum(src));
out.push(sum(zlib.brotliDecompressSync(zlib.brotliCompressSync(src, { params: { [zlib.constants.BROTLI_PARAM_QUALITY]: 1 } }))) === sum(src));
try { zlib.gunzipSync(gz, { maxOutputLength: 1024 * 1024 }); out.push('no error'); }
catch (e) { out.push(e.code); }
const chunks = [];
const g = zlib.createGunzip();
g.on('data', (c) => chunks.push(c));
g.on('end', () => {
  out.push(sum(Buffer.concat(chunks)) === sum(src));
  out.push(chunks.length > 100);
  globalThis.__result = out.join(',');
});
g.end(gz);
`)
	if want := "true,true,ERR_BUFFER_TOO_LARGE,true,true"; got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
}

// FileHandle.readFile refuses a file over 2 GiB from its size, instead of
// reading it into memory first. (The file is sparse: it uses no disk.)
func TestFileHandleReadFileRefusesHugeFile(t *testing.T) {
	dir := t.TempDir()
	huge := filepath.Join(dir, "huge")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1<<31 + 1); err != nil {
		f.Close()
		t.Skipf("cannot make a sparse 2 GiB file here: %v", err)
	}
	f.Close()
	small := filepath.Join(dir, "small")
	body := strings.Repeat("0123456789abcdef", 20000) // 320 KB: more than one read chunk
	if err := os.WriteFile(small, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}

	got, cost := costOfSize(t, func(n int) string {
		target := small
		if n > 1 {
			target = huge
		}
		return `
const fs = require('fs');
(async () => {
  const out = [];
  {
    await using h = await fs.promises.open(` + jsString(target) + `, 'r');
    try { const b = await h.readFile(); out.push('read ' + b.length); }
    catch (e) { out.push(e.name + ':' + e.code); }
  }
  {
    await using h = await fs.promises.open(` + jsString(small) + `, 'r');
    const b = await h.readFile();
    out.push(b.length, b.toString('latin1', 0, 4));
  }
  {
    await using h = await fs.promises.open(` + jsString(small) + `, 'r');
    const s = await h.readFile('utf8');
    out.push(s.length, s.endsWith('cdef'));
  }
  globalThis.__result = out.join(',');
})();
`
	}, 1, 2)
	if want := "RangeError:ERR_FS_FILE_TOO_LARGE,320000,0123,320000,true"; got != want {
		t.Fatalf("result = %q, want %q", got, want)
	}
	if limit := mib(8); cost > limit {
		t.Fatalf("cost %d MiB, want at most %d MiB (the huge file must not be read)", cost>>20, limit>>20)
	}
}

func jsString(s string) string {
	return "'" + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `'`, `\'`) + "'"
}
