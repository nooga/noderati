// Regenerates node_golden.txt: SHA-1s of what real Node's zlib emits for
// a matrix of inputs and options. Run with the Node you want to match:
//
//   node internal/zlibdeflate/testdata/gen_node_golden.js > internal/zlibdeflate/testdata/node_golden.txt
//
// The input generators are mirrored in golden_test.go; keep them in sync.
//
// Line formats (one case per line, "sha1 length" at the end):
//   oneshot <input> <wrap> <level> <strategy> <windowBits> <memLevel> <chunkSize> <dict> <sha1> <len>
//   proc <wrap> <plan> <level> <strategy> <sha1> <len>
//   stream <wrap> <plan> <level> <chunkSize> <sha1> <len>
"use strict";
const zlib = require("zlib");
const crypto = require("crypto");
const C = zlib.constants;

function rng(seed) {
  let x = seed >>> 0 || 1;
  return () => { x ^= x << 13; x >>>= 0; x ^= x >>> 17; x ^= x << 5; x >>>= 0; return x; };
}
function randomBytes(n, seed) { const r = rng(seed); const b = Buffer.alloc(n); for (let i = 0; i < n; i++) b[i] = r() & 255; return b; }
const words = ["the", "quick", "brown", "fox", "jumps", "over", "lazy", "dog", "lorem", "ipsum", "dolor", "sit", "amet",
  "function", "return", "const", "let", "{", "}", "(", ")", ";", "\n", "  ", "zlib", "deflate", "inflate", "window", "hash"];
function text(n, seed) {
  const r = rng(seed);
  const parts = [];
  let len = 0;
  while (len < n) {
    const w = words[r() % words.length];
    const sep = r() % 7 === 0 ? "\n" : " ";
    parts.push(w, sep);
    len += w.length + 1;
  }
  return Buffer.from(parts.join("")).subarray(0, n);
}
function lowEntropy(n, seed) { const r = rng(seed); const b = Buffer.alloc(n); for (let i = 0; i < n; i++) b[i] = 97 + (r() % 4); return b; }
function runs(n, seed) {
  const r = rng(seed); const b = Buffer.alloc(n); let i = 0;
  while (i < n) { const c = r() & 255, l = 1 + (r() % 600); for (let k = 0; k < l && i < n; k++) b[i++] = c; }
  return b;
}

const inputs = {
  empty: Buffer.alloc(0),
  tiny: Buffer.from("hello"),
  text: text(65536 + 123, 1),
  rand: randomBytes(40000, 2),
  low: lowEntropy(70000, 3),
  runs: runs(90000, 4),
  zeros: Buffer.alloc(100000),
  mixed: Buffer.concat([text(20000, 5), randomBytes(30000, 6), text(20000, 5), Buffer.alloc(5000)]),
  big: Buffer.concat([text(1500000, 7), randomBytes(300000, 8), lowEntropy(700000, 9)]),
};
const dicts = { none: null, small: text(3000, 11), large: text(40000, 12) };
const fns = { deflate: zlib.deflateSync, gzip: zlib.gzipSync, raw: zlib.deflateRawSync };
const ctors = { deflate: zlib.Deflate, gzip: zlib.Gzip, raw: zlib.DeflateRaw };

const sha = (b) => crypto.createHash("sha1").update(b).digest("hex");
const lines = [];
function oneshot(iname, wrap, level, strategy, wb, ml, chunk, dname) {
  const opts = { level, strategy, windowBits: wb, memLevel: ml, chunkSize: chunk };
  if (dicts[dname]) opts.dictionary = dicts[dname];
  const out = fns[wrap](inputs[iname], opts);
  lines.push(`oneshot ${iname} ${wrap} ${level} ${strategy} ${wb} ${ml} ${chunk} ${dname} ${sha(out)} ${out.length}`);
}

// Every level and strategy, every wrapper.
for (const iname of ["empty", "tiny", "text", "rand", "low", "runs", "zeros", "mixed"]) {
  for (const wrap of ["raw", "deflate", "gzip"]) {
    for (let level = -1; level <= 9; level++) {
      for (let strategy = 0; strategy <= 4; strategy++) {
        if (wrap !== "raw" && strategy !== 0 && strategy !== 2 && strategy !== 4) continue;
        oneshot(iname, wrap, level, strategy, 15, 8, 16384, "none");
      }
    }
  }
}
// windowBits x memLevel.
for (const iname of ["text", "mixed"]) {
  for (const wrap of ["raw", "deflate", "gzip"]) {
    for (const wb of [9, 10, 11, 12, 13, 14, 15]) {
      for (const ml of [1, 2, 3, 4, 5, 6, 7, 8, 9]) {
        for (const level of [0, 1, 4, 6, 9]) {
          if (wrap !== "raw" && (ml % 4 !== 1 || level === 4)) continue;
          oneshot(iname, wrap, level, 0, wb, ml, 16384, "none");
        }
      }
    }
  }
}
// Output chunk sizes (zlib's stored blocks are cut to fit avail_out).
for (const chunk of [64, 100, 1000, 4096, 65536]) {
  for (const level of [0, 1, 6, 9]) {
    for (const wrap of ["raw", "gzip"]) oneshot("mixed", wrap, level, 0, 15, 8, chunk, "none");
  }
}
// Dictionaries.
for (const dname of ["small", "large"]) {
  for (const level of [0, 1, 6, 9]) {
    for (const wrap of ["raw", "deflate"]) {
      for (const wb of [9, 15]) oneshot("text", wrap, level, 0, wb, 8, 16384, dname);
    }
  }
}
// Several MB.
for (const level of [-1, 0, 1, 9]) oneshot("big", "gzip", level, 0, 15, 8, 16384, "none");

// minizlib-style synchronous _processChunk sequences: [bytes, flush] steps,
// then the rest of the input with Z_FINISH.
const plans = {
  noflush: [[1000, C.Z_NO_FLUSH], [5000, C.Z_NO_FLUSH], [20000, C.Z_NO_FLUSH]],
  sync: [[1000, C.Z_SYNC_FLUSH], [5000, C.Z_SYNC_FLUSH], [0, C.Z_SYNC_FLUSH], [20000, C.Z_NO_FLUSH], [10, C.Z_SYNC_FLUSH]],
  full: [[1000, C.Z_FULL_FLUSH], [5000, C.Z_FULL_FLUSH], [20000, C.Z_NO_FLUSH], [10, C.Z_FULL_FLUSH]],
  partial: [[1000, C.Z_PARTIAL_FLUSH], [3, C.Z_PARTIAL_FLUSH], [0, C.Z_PARTIAL_FLUSH], [20000, C.Z_PARTIAL_FLUSH]],
  block: [[1000, C.Z_BLOCK], [3, C.Z_BLOCK], [0, C.Z_BLOCK], [20000, C.Z_BLOCK], [7, C.Z_SYNC_FLUSH]],
  mixed: [[1, C.Z_NO_FLUSH], [2, C.Z_BLOCK], [3, C.Z_PARTIAL_FLUSH], [4, C.Z_SYNC_FLUSH], [5, C.Z_FULL_FLUSH],
    [40000, C.Z_NO_FLUSH], [100, C.Z_PARTIAL_FLUSH]],
};
for (const wrap of ["raw", "deflate", "gzip"]) {
  for (const [pname, plan] of Object.entries(plans)) {
    for (const level of [0, 1, 6, 9]) {
      for (const strategy of [0, 2, 3]) {
        const z = new ctors[wrap]({ level, strategy });
        const h = z._handle;
        h.close = () => {};
        const parts = [];
        const call = (buf, flush) => { parts.push(Buffer.from(z._processChunk(buf, flush))); z._handle = h; };
        let off = 0;
        for (const [n, flush] of plan) { call(inputs.mixed.subarray(off, off + n), flush); off += n; }
        call(inputs.mixed.subarray(off), C.Z_FINISH);
        const out = Buffer.concat(parts);
        lines.push(`proc ${wrap} ${pname} ${level} ${strategy} ${sha(out)} ${out.length}`);
      }
    }
  }
}

// Stream (async) path: writes, flush() and params(), then end(rest).
const streamPlans = {
  writes: [{ write: 100 }, { write: 30000 }, { write: 1 }, { write: 20000 }],
  flushes: [{ write: 100 }, { flush: C.Z_SYNC_FLUSH }, { write: 30000 }, { flush: C.Z_FULL_FLUSH }, { write: 5 },
    { flush: C.Z_PARTIAL_FLUSH }, { write: 7 }, { flush: C.Z_BLOCK }, { flush: C.Z_SYNC_FLUSH }, { write: 20000 }],
  params: [{ write: 10000 }, { params: [9, 0] }, { write: 20000 }, { params: [0, 0] }, { write: 20000 }, { params: [1, 3] },
    { write: 5000 }, { params: [6, 2] }, { write: 100 }, { params: [4, 1] }],
  params0: [{ params: [1, 0] }, { write: 30000 }, { params: [0, 0] }, { write: 40000 }, { params: [6, 0] }, { write: 3000 }],
};
function streamCase(Ctor, opts, input, steps) {
  return new Promise((resolve, reject) => {
    const z = new Ctor(opts);
    const parts = [];
    z.on("data", (d) => parts.push(d));
    z.on("error", reject);
    z.on("end", () => resolve(Buffer.concat(parts)));
    let off = 0, i = 0;
    const next = () => {
      if (i >= steps.length) { z.end(input.subarray(off)); return; }
      const st = steps[i++];
      if (st.write != null) { z.write(input.subarray(off, off + st.write)); off += st.write; next(); }
      else if (st.flush != null) z.flush(st.flush, next);
      else z.params(st.params[0], st.params[1], next);
    };
    next();
  });
}
(async () => {
  for (const wrap of ["raw", "deflate", "gzip"]) {
    for (const [pname, steps] of Object.entries(streamPlans)) {
      for (const level of [0, 1, 6, 9]) {
        for (const chunk of [16384, 1024, 64]) {
          const out = await streamCase(ctors[wrap], { level, chunkSize: chunk }, inputs.mixed, steps);
          lines.push(`stream ${wrap} ${pname} ${level} ${chunk} ${sha(out)} ${out.length}`);
        }
      }
    }
  }
  process.stdout.write(`# generated by gen_node_golden.js with node ${process.version}, zlib ${process.versions.zlib}\n` + lines.join("\n") + "\n");
})();
