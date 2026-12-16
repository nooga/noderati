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

A full run takes about 11 minutes on the shared development machine at a
load average near 90 (tier 1 is about 95% of it; 150-odd tests hang until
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

## Results (baseline of 2026-12-16)

noderati at noderati `main` 3b5d851, paserati `main` 07df670b, Node v26.3.0:

- **Tier 1: 1315 / 3799 Node tests pass (34.6%)**, 158 time out; 977
  skipped (371 need `--expose-internals`, 310 skip under real Node here,
  mostly QUIC; 203 need the inspector; 44 fail under real Node here; 36
  self-skip under noderati; 13 other internals/addon cases).
- **Tier 2: 18 / 31 probes print byte-identical output to Node.**

Two runs on an unchanged tree differed in 10 tier-1 tests (0.26%); they
are in `flaky.txt`.

| module | pass / run | | module | pass / run |
| --- | --- | --- | --- | --- |
| http | 99 / 395 (25%) | | child-process | 47 / 100 (47%) |
| fs | 146 / 317 (46%) | | repl | 2 / 84 (2%) |
| http2 | 4 / 248 (2%) | | process | 18 / 82 (22%) |
| stream | 150 / 209 (72%) | | cluster | 0 / 80 |
| tls | 37 / 193 (19%) | | dgram | 50 / 67 (75%) |
| net | 96 / 153 (63%) | | test runner | 0 / 66 |
| esm | 44 / 142 (31%) | | buffer | 18 / 63 (29%) |
| worker | 51 / 137 (37%) | | zlib | 37 / 62 (60%) |
| crypto | 59 / 121 (49%) | | webcrypto | 36 / 44 (82%) |
| vm | 33 / 107 (31%) | | timers | 32 / 48 (67%) |

Ten largest tier-1 failure clusters:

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
| axios | engine: a call to a function named `async` doesn't parse ([nooga/paserati#738](https://github.com/nooga/paserati/issues/738)), in asynckit |
| postcss | engine: `/^[^]*\S$/` never matches ([nooga/paserati#739](https://github.com/nooga/paserati/issues/739)) |
| date-fns | engine: arrow functions have a `prototype` ([nooga/paserati#740](https://github.com/nooga/paserati/issues/740)) |
| lodash | `_.curry` (createRecurry → createHybrid returns a non-function); not reduced yet |
| tsc | `import.meta.dirname` is undefined |
| fastify | `this.setMaxListeners is not a function` on a host-provided emitter |
| execa | top-level await never settles (child-process plumbing) |
| ws, ioredis | hang (timeout); both drive a client and a server over `net` in one process |
| express | `express.json()` body is not parsed (`received` is empty) |
| connect | a 404 without `Content-Type` gets `text/plain; charset=utf-8` |
| tar | gzip output 2 bytes shorter than Node's zlib (198 vs 200) |
| eslint-typescript-eslint | an ESM `import` compiled as a script |

### Host gaps found while building the harness

- `process.config` and `process.features` do not exist (shimmed for
  `test/common`).
- `process.versions` is `{ node: "22.0.0" }`: wrong major, and no
  `openssl`, `v8`, `uv`... (the shim adds `openssl` so crypto tests run).
- `noderati -e` has no `require`.
