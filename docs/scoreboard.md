# Compatibility scoreboard (`cmd/compatboard`)

One command, two numbers, and a diffable baseline, in the style of
paserati's `paserati-test262 -dump/-diff`.

- **Tier 1, Node's own test suite.** `test/parallel`, `test/es-module` and
  `test/sequential` from Node v26.3.0, run under `./noderati` with Node's
  own `test/common` helpers. A test passes when it exits 0 within the
  timeout.
- **Tier 2, package probes.** Self-terminating scripts that exercise real,
  unmodified npm packages. Each runs under real Node and under noderati; a
  probe passes when both exit with the same code and print byte-identical
  stdout.

## Running it

One-time setup, from the repo root:

```bash
./scripts/scoreboard/setup-node-tests.sh
```

```bash
(cd examples && npm ci --ignore-scripts)
```

The first command makes a shallow, sparse checkout of `nodejs/node` at the
tag in `scripts/scoreboard/NODE_TAG`, limited to `test/`, in `.nodetest/node`
(gitignored; `NODETEST_DIR` overrides the location). It also installs the
harness shim described below. Re-running it is cheap and idempotent.

Then:

```bash
go run ./cmd/compatboard
```

This builds `./cmd/noderati` into a temp directory, runs both tiers with 4
workers, prints the summary (headline numbers, per-module table, the largest
failure clusters with one example test each, the probe table), writes
`.nodetest/last.dump` and `.nodetest/last.jsonl`, and diffs against the
committed baseline `scripts/scoreboard/baseline.dump`. It exits 1 when a
test or probe that passes in the baseline fails now.

Useful flags:

| flag | meaning |
| --- | --- |
| `-tier node` / `-tier probes` | run one tier only |
| `-pattern 'test-fs-*'` | glob on tier-1 file names |
| `-suites parallel` | which `test/` subdirectories to run |
| `-probe 'ws'` | glob on probe names |
| `-j 4`, `-timeout 10s` | workers and hard per-test timeout (`SIGKILL` to the whole process group) |
| `-bin ./noderati` | use an existing binary instead of building one |
| `-v` | print every failing test with its error |
| `-list` | print every `+`/`-`/`~` result line |
| `-update-baseline` | accept this run as the new baseline |
| `-make-ref` | re-run tier 1 under real Node and rewrite the reference dump |
| `-diff ''` | do not diff |
| `-flaky file` | ids whose flips are reported but not counted (default `scripts/scoreboard/flaky.txt`) |

Every noderati process has a memory ceiling (a stand-in for V8's heap
limit): 5 GiB by default, `--max-old-space-size=<MiB>` or
`NODERATI_MAX_MEMORY=<MiB|4GiB|off>` to change it (the flag cannot go below 512 MiB or turn it off, since Node's own tests pass values like 16 that size V8's old space, not the process). A script that outgrows it
dies with Node's `FATAL ERROR: Reached heap limit ... JavaScript heap out of
memory` and exit code 134, so a runaway test fails instead of taking the
machine down with the other workers (Go's heap counts a lazily-zeroed 4 GiB
`Buffer.alloc`, which one Node test does on purpose, hence 5 and not less).

A full run takes about 12 minutes on the shared development machine at a
load average near 90 (tier 1 is about 95% of it; 130-odd tests hang until
the 10s kill). It should be well under that on an idle machine.

When you land a change that moves the numbers, run with
`-update-baseline` and commit `scripts/scoreboard/baseline.dump` with it, so
the diff in the PR shows exactly which tests flipped. On a partial run
(`-pattern`, `-probe`) the diff only compares the ids that were run; do not
update the baseline from a partial run.

## Dump format

```
# compatboard v1 node-tests=v26.3.0 suites=parallel,es-module,sequential node=v26.3.0
+node/parallel/test-path-zero-length-strings.js
-node/parallel/test-fs-readfile.js
~node/parallel/test-inspector-async-hook-setup-at-inspect.js	needs the inspector
+probe/express
```

`+` passes, `-` fails or times out, `~` is skipped with its reason after a
tab. Skips are not in the denominator. The JSON file has one record per
test or probe with its status, normalised failure reason, the raw error
line, exit code, elapsed time and the tail of its output.

## What is skipped, and why

Tier 1 skips, with the reason recorded in the dump:

- **Tests that need what noderati cannot have**, by a static scan of the
  test source: `--expose-internals`, `internalBinding()`, `require('internal/…')`,
  `--allow-natives-syntax`, the inspector, native addons, SEA.
- **Tests that fail, time out or skip under real Node on the machine that
  made the reference** (`scripts/scoreboard/node-ref.dump`, made with
  `-make-ref`). Those are environment-dependent (network, permissions,
  build options such as QUIC) and say nothing about noderati.
- **Tests that skip themselves under noderati** (`common.skip()`, printed
  as `1..0 # Skipped: …`), for example when `common.hasCrypto` is false.
  These are counted and listed separately in the summary because a
  self-skip can hide a gap.

A test's `// Flags:` line is passed to noderati before the script, as
Node's `tools/test.py` does.

### The `test/common` shim

`test/common/index.js` reads `process.config.variables` and
`process.features.inspector` unconditionally while loading; noderati has
neither, so without help every test dies in the harness before reaching
the API under test. `setup-node-tests.sh` copies
`scripts/scoreboard/common-shim.js` into the checkout and makes
`test/common/index.js` require it first. The shim only defines those two
objects when they are missing (it is a no-op under real Node). Both are real
noderati gaps and are listed as findings below; delete the corresponding
shim lines once noderati provides them.

## Tier 2 probes

The manifest is `probes` in `cmd/compatboard/probes.go`. Probe scripts live
in `examples/*_probe.mjs`, `examples/compat/` and `examples/probes/`; their
packages are in `examples/package.json`. A probe must:

- exit by itself (servers listen on port 0, make their own requests, close);
- print only deterministic output (no timestamps, ports, random keys,
  durations), because stdout is compared byte for byte;
- not need the network or a live service (`ioredis` and `pg` talk to small
  in-process protocol servers instead).

A probe that fails under real Node is reported as `inconclusive` and is
not counted.

## Results (baseline of 2027-01-02)

noderati `main` with a real `process.stdin` and the `fs`, `Buffer` and
`process.env` work, paserati `main` 10666d74, Node v26.3.0. The baseline lines
of ids in `flaky.txt` are kept from the earlier one, and so are those of eight
load-sensitive `http`, `tls`, `net`, `performance` and `worker` tests that
failed in the full run and passed three times out of three alone. Tier 1 went
from 2364 to 2468 with that, and to 2546 with the `vm` contexts below; about 15
of those already passed on the previous `main`. Five more tests failed in the
combined run and passed three times out of three alone. Asynchronous `fs` calls
that no longer block the program brought three more, to 2552 with three leak
tests that had only been recorded as failing under load. Paserati 4d80ea48
brought three and joining small socket reads one (`test-net-bytes-read.js`), to
2556. The engine's interrupts, followed globals and job queues under `node:vm`,
`'ipc'` in `spawn`'s stdio and V8's syntax errors brought 19, and
`test-stdin-child-proc.js` passes since the last `process.stdin` work, to 2576.
The full run itself had 2565: five tests outside `flaky.txt` failed in it that
fail no more often than on `main` when run alone.
Workers, `cluster` and IPC handles, below, brought 148, to 2724. Another 13 were
recorded as passing for a while, because an exception thrown by an `'exit'`
listener, where they make their final checks, left the exit status at 0. TLS,
below, brought 116, to 2840. One of those counted before it,
`test-process-finalization.mjs`, was a false pass (its fixture's `'exit'`
listener throws), which leaves 2839.

`tls` went from 58 to 160 of 192 and `https` from 50 to 59 of 63. Connections
close whichever side ends them, arguments are checked, certificate authorities,
versions and cipher suites follow the options, and sessions, PFX files, contexts
by server name and what is told of a peer's certificate work as in Node. Most of
what still fails in `tls` is what Go's `crypto/tls` does not have: pre-shared
keys, renegotiation, `getFinished()`, signature algorithms, the choice of a TLS
1.3 suite and a second session ticket. `ALPNCallback`, `setKeyCert()`, OCSP,
`keylog` and reading into a given buffer are missing too.
`test-tls-error-stack.js` now skips itself, as under Node without OpenSSL
engines. The full run had 2848: 14 of its passes, most of them false because of
the exit status above, are not recorded, and six tests that failed in it do so
no more often than on `main` when run alone. `test-tls-generic-stream.js` passes
only now and then and is recorded as failing.

`worker` went from 52 to 124 of 137, `cluster` from 43 to 80 of 80 and
`child-process` from 66 to 82 of 100. Messages are cloned into records that
belong to no VM, ports follow Node's life cycle, a thread that ends gives back
its memory, and the IPC channel speaks Node's own protocol, with sockets and
servers passed as descriptors. What still fails in `worker` is one test per
cause: `resourceLimits` that are enforced, `--prof`, shared WebAssembly memory
and details of messages and stack traces. Of the seven tests that newly failed
in the full run, five passed three times out of three alone, one
(`test-http-server-drop-connections-in-cluster.js`) was fixed after it, and
`test-vm-synthetic-module-leak.js` takes 10 to 20 s on the previous `main` as
well; their baseline lines are kept.

`process.stdin` is now a `Readable` over fd 0, so piped input arrives and ends
([#22](https://github.com/nooga/noderati/issues/22)). `fs` went from 205 to 257
of 317 (Buffer and `file:` URL paths everywhere, `cp`, one `readFile` and
`writeFile` for every style), `Buffer` from 28 to 50 of 62 (argument checks,
`slice` as a view) and `process` from 43 to 48 of 82 (`process.env`). What
still fails in `fs` is mostly the `ignore` option of `fs.watch`, `ReadStream`
and `WriteStream` option handling, and `stream/iter`.

`vm` went from 21 to 99 of 107 and the `es-module` directory from 144 to 158 of
208. A context's global object is the sandbox itself, `timeout` and
`breakOnSigint` stop loops outside functions, native loops and jobs, and
`microtaskMode: 'afterEvaluate'` has its own job queue. What still fails in
`vm`: promises that do not belong to the realm that made them (paserati #812),
`import()` in evaluated code (paserati #813), one stack position, V8's wording
in a setter error, property descriptors along the sandbox's prototype chain,
and `queryObjects()`. `test-vm-synthetic-module-leak.js` takes 10 to 13 s here,
so whether it makes the 10 s limit depends on the machine.

The loader took the `es-module` directory from 64 to 133 of 208. Two tests that
passed only by accident now fail: `test-aborted-util.js` (the run used to stop
after four of its five subtests, with exit code 0; `util.aborted` does not notice
that its resource was collected) and `test-permission-fs-read-entrypoint.js`
(`-r` used to be ignored; its preload expects the permission model). What still
fails in `es-module`, by cause: WebAssembly modules (about 26 tests), engine limits (paserati #790 to #793), and single
tests.

`fs` and `stream` then went from 258 to 307 of 317 and from 158 to 162 of 209
(`main` and the change run on the same machine, paserati d9f38b30). File watching,
`fs.Dir`, file streams, `FileHandle`, `realpath` and many argument checks behave
as in Node. A `Readable` no longer takes quadratic time to drain a long buffer,
`Readable.toWeb` applies backpressure, and a socket over a pipe writes at once.
What still fails in `fs` is `stream/iter`, Node internals, V8 flags and async
stack frames, `followSymlinks` in `glob`, and paserati #843. What still fails in
`stream` is `stream/iter` (42 tests) and five tests waiting on paserati #833,
#841, #844 and #845. The full run had 87 more failures, all timeouts at a load
average of 60; each passed when run alone. The baseline keeps the earlier lines
of flaky ids, so its counts differ from that run's by a few (`fs` is 306 in it).

- **Tier 1: 2897 / 3791 Node tests pass (76.4%)**, 58 time out; 985
  skipped (371 need `--expose-internals`, 310 skip under real Node here,
  mostly QUIC; 203 need the inspector; 44 fail under real Node here; the
  rest self-skip or need internals/addons).
- **Tier 2: 41 / 41 probes print byte-identical output to Node.** paserati
  fixes for nested-function `.prototype`, `for...in` over a Proxy, tail calls
  inside subexpressions and `try { await } finally {}` (paserati #767 to #770)
  brought in ajv, fastify, postcss and rollup; `tsc` now passes too, since
  noderati sets `import.meta.dirname` and `import.meta.filename`.

The paserati 43a13deb engine change lowered tier 1 by a net 4. Five tests had passed only
because a rejection awaited inside `try`/`finally` was swallowed (paserati
#770), hiding real noderati gaps: `test-fs-promises-file-handle-write.js`,
`test-fs-promises-file-handle-writeFile.js`,
`test-fs-promises-write-optional-params.js` (`FileHandle.write` does not
validate its buffer argument), `test-webcrypto-export-import-ec.js` (wrong
error message for a mismatched JWK curve) and
`test-runner-todo-suite-hook-failure.js` (a failing hook in a todo suite sets
a failing exit code). `es-module/test-esm-json.mjs` also fails now, with either
engine. `test-assert-fail.js` and `test-stream-reduce.js` newly pass.

Since then, the five gaps above are fixed except `test-esm-json.mjs`:
`FileHandle.write` validates its buffer, `FileHandle.writeFile` honours
`signal` and validates its data, `fs.promises.writeFile` accepts a
`FileHandle` or a file URL (the Go version turned both into the path
`[object Object]`, which is what broke `test-esm-json.mjs`'s `mkdir`), JWK
import without `crv` reports `Invalid keyData`, and a failing hook in a todo
suite no longer fails the run. The ES module cache is now keyed by full URL, but
`test-esm-json.mjs` passes since every `fs` and `fs/promises` function takes a
file URL.

Tests seen to flip between runs on an unchanged tree (36 so far, under 1%)
are in `flaky.txt`.

| module | pass / run | | module | pass / run |
| --- | --- | --- | --- | --- |
| http | 383 / 395 (97%) | | child-process | 82 / 100 (82%) |
| fs | 306 / 317 (97%) | | repl | 65 / 84 (77%) |
| http2 | 233 / 248 (94%) | | process | 51 / 82 (62%) |
| stream | 162 / 209 (78%) | | cluster | 80 / 80 (100%) |
| tls | 162 / 192 (84%) | | dgram | 61 / 67 (91%) |
| net | 123 / 153 (80%) | | buffer | 52 / 62 (84%) |
| esm | 105 / 142 (74%) | | zlib | 43 / 62 (69%) |
| worker | 124 / 137 (91%) | | https | 59 / 63 (94%) |
| crypto | 64 / 121 (53%) | | webcrypto | 9 / 44 (20%) |
| vm | 99 / 107 (93%) | | timers | 41 / 48 (85%) |

Ten largest tier-1 failure clusters, as of the previous baseline (since then
argument validation and callable constructors brought "Missing expected
exception (TypeError)" down to 44, other "Missing expected exception" to 100,
and "cannot be invoked without 'new'" to 1; the HTTP/2 server also landed,
so the first row below is down to 28 failing tests):

| tests | cause | example |
| ---: | --- | --- |
| 248 | `http2.createServer()` / `createSecureServer()` not implemented | `parallel/test-diagnostics-channel-http2-client-stream-body-multiple-buffers-and-strings.js` |
| 158 | timeout (10s) | `parallel/test-async-hooks-execution-async-resource-await.js` |
| 169 | `node:test` missing (`Cannot find module`, and ESM `describe` export) | `es-module/test-cjs-esm-warn.js` |
| 94 | `cluster` missing | `parallel/test-child-process-fork-closed-channel-segfault.js` |
| 94 | `Missing expected exception (TypeError)`: argument validation not throwing | `parallel/test-async-hooks-asyncresource-constructor.js` |
| 83 | `Missing expected exception` (other errors not thrown) | `es-module/test-esm-require-race-condition.js` |
| 82 | `strictEqual` on numbers (often exit codes / counts) | `es-module/test-esm-preserve-symlinks.js` |
| 52 | `domain` missing | `parallel/test-crypto-domain.js` |
| 49 | `Class constructor Server cannot be invoked without 'new'` (`http`/`net`/`tls` `Server` called as a function) | `parallel/test-crypto-verify-failure.js` |
| 44 | `node:repl` missing | `parallel/test-repl-autolibs.js` |

Next after those: `stream/iter` missing (43), `function should not have
been called` (27), `require is not defined` in ESM fixtures (19).

Tier-2 failures and their first cause:

| probe | cause |
| --- | --- |
| fastify | the host side is done (a standalone `http.ServerResponse` for light-my-request); engine: nested function declarations share one `.prototype` across closures ([nooga/paserati#767](https://github.com/nooga/paserati/issues/767), `fastify.register`) and a conditional with a call in both branches drops the left operand of `+` ([nooga/paserati#769](https://github.com/nooga/paserati/issues/769), ajv's `instancePath`) |
| lodash | engine: a tail call's callee sees the caller's `arguments` ([nooga/paserati#758](https://github.com/nooga/paserati/issues/758)), which breaks `_.curry` |
| postcss | engine: `for...in` over a Proxy enumerates nothing ([nooga/paserati#768](https://github.com/nooga/paserati/issues/768)), so `Node#clone()` inside a visitor loses `value` and `source` |
| tsc | `import.meta.dirname` is undefined; the host cannot set it ([nooga/paserati#759](https://github.com/nooga/paserati/issues/759)) |
| ajv | engine: [nooga/paserati#769](https://github.com/nooga/paserati/issues/769) (error `instancePath` loses its leading `/`) |
| rollup | engine: `try { await rejected } finally {}` resolves instead of rejecting ([nooga/paserati#770](https://github.com/nooga/paserati/issues/770)); a failed build returns a bundle |

The wave-3 probes (acorn, ajv, chai, iconv-lite, js-yaml, minimatch, pino, qs,
rollup, source-map) use packages that were already in `examples/node_modules`,
several only as a dependency of another package.

### Host gaps found while building the harness

- `process.config` and `process.features` do not exist (shimmed for
  `test/common`).
- `process.versions` is `{ node: "22.0.0" }`: wrong major, and no
  `openssl`, `v8`, `uv`... (the shim adds `openssl` so crypto tests run).
- `noderati -e` has no `require`.

## node:test

`node:test` (`internal/host/test_runner.js` and friends) implements `test`/`it`,
`describe`/`suite`, hooks, `skip`/`todo`/`only`/`expectFailure`, subtests,
`t.plan`/`waitFor`/`assert`/`mock`, timeouts, `getTestContext`, the spec/tap/
dot/junit reporters, `mock.fn/method/getter/setter/property/timers`,
`run()` and `noderati --test`. Not implemented: `mock.module`, snapshots,
coverage, watch mode, `--test-shard`/`--test-randomize`/`--test-rerun-failures`,
test tags, `isolation: 'none'` inside `run()`. A failing test inside a
`describe` body now fails the run, as in Node, so a few files that used to
pass by accident (`test-assert-partial-deep-equal.js`) show their real
failures.

`run()` does nothing inside a file the runner itself spawned, keeps at most 8
children alive per process, and kills them when the runner exits or dies.
