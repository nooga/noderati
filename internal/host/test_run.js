// run() and the `noderati --test` command line. Every test file runs in a
// child process with NODERATI_TEST_CHILD=1, where node:test writes its events
// to stdout as prefixed JSON lines instead of reporting; this module parses
// them, merges them in file order into one TestsStream, and adds the
// per-file pass/fail for files that exit non-zero (or never use node:test).
import { spawn } from "child_process";
import { Readable } from "stream";
import { availableParallelism } from "os";
import { resolve, isAbsolute, join, relative, sep } from "path";
import { readdirSync, statSync, globSync, existsSync } from "fs";
import { pathToFileURL } from "url";
import { codes } from "noderati-internal:errors";
import { validateObject, validateArray, validateNumber, validateFunction, validateOneOf, validateString, validateBoolean, validateInteger } from "noderati-internal:validators";

const now = () => (typeof performance !== "undefined" ? performance.now() : Date.now());

class TestsStream extends Readable {
  constructor() { super({ objectMode: true }); }
  _read() {}
  report(type, data) {
    this.emit(type, data);
    this.push({ type, data });
  }
}

const kDefaultPatterns = [
  "**/*.test.?(c|m)js", "**/*-test.?(c|m)js", "**/*_test.?(c|m)js",
  "**/test-*.?(c|m)js", "**/test.?(c|m)js", "**/test/**/*.?(c|m)js",
];

const kDefaultRegexes = [
  /\.test\.c?m?js$/, /-test\.c?m?js$/, /_test\.c?m?js$/, /(^|\/)test-[^/]*\.c?m?js$/, /(^|\/)test\.c?m?js$/, /(^|\/)test\/.*\.c?m?js$/,
];

function walk(dir, base, out) {
  let entries;
  try { entries = readdirSync(dir, { withFileTypes: true }); } catch { return; }
  for (const e of entries) {
    if (e.name === "node_modules" || e.name.startsWith(".")) continue;
    const full = join(dir, e.name);
    if (e.isDirectory()) walk(full, base, out);
    else if (e.isFile()) {
      const rel = relative(base, full).split(sep).join("/");
      if (kDefaultRegexes.some((r) => r.test(rel))) out.push(full);
    }
  }
}

function discoverDefault(cwd) {
  const out = [];
  walk(cwd, cwd, out);
  return out.sort();
}

function resolveGlobs(patterns, cwd) {
  const out = [];
  for (const p of patterns) {
    const abs = isAbsolute(p) ? p : resolve(cwd, p);
    let st;
    try { st = statSync(abs); } catch { st = null; }
    if (st && st.isFile()) { out.push(abs); continue; }
    if (st && st.isDirectory()) { walk(abs, abs, out); continue; }
    for (const m of globSync(p, { cwd })) {
      const f = isAbsolute(m) ? m : resolve(cwd, m);
      try { if (statSync(f).isFile()) out.push(f); } catch {}
    }
  }
  return [...new Set(out)].sort();
}

// Flags that configure the runner itself and are not passed to children.
const kDropFlags = [
  "--test", "--test-reporter", "--test-reporter-destination", "--test-concurrency", "--test-isolation",
  "--experimental-test-isolation", "--test-shard", "--test-force-exit", "--test-rerun-failures",
  "--test-randomize", "--test-random-seed", "--watch", "--watch-path", "--test-update-snapshots",
  "--test-global-setup", "--experimental-test-coverage", "--test-coverage-include", "--test-coverage-exclude",
];
const kValueFlags = new Set(["--test-reporter", "--test-reporter-destination", "--test-concurrency", "--test-isolation",
  "--test-shard", "--test-rerun-failures", "--test-random-seed", "--watch-path", "--test-global-setup",
  "--test-coverage-include", "--test-coverage-exclude", "--experimental-test-isolation"]);

function inheritedExecArgv() {
  const out = [];
  const argv = process.execArgv || [];
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    const name = a.split("=")[0];
    if (kDropFlags.includes(name)) { if (kValueFlags.has(name) && !a.includes("=") && i + 1 < argv.length && !argv[i + 1].startsWith("-")) i++; continue; }
    out.push(a);
  }
  return out;
}

function reviveError(o) {
  if (!o) return o;
  if (o.__primitive) return o.value;
  const e = new Error(o.message);
  e.name = o.name || "Error";
  if (o.stack) e.stack = o.stack;
  if (o.code !== undefined) e.code = o.code;
  if (o.failureType !== undefined) e.failureType = o.failureType;
  if (o.cause !== undefined) e.cause = reviveError(o.cause);
  for (const k of ["expected", "actual", "operator", "generatedMessage"]) if (k in o) e[k] = o[k];
  return e;
}

// Every child a runner has spawned and not yet seen exit. Children get their
// own process group (so they can be signalled as a tree), which means nothing
// kills them for us when the runner dies: do it explicitly on exit and on
// SIGINT/SIGTERM/SIGHUP. (A SIGKILLed runner is covered by the child side:
// NODERATI_DIE_WITH_PARENT makes each child exit when its parent goes away.)
const liveChildren = new Set();
let cleanupInstalled = false;
function killTree(child) {
  try { process.kill(-child.pid, "SIGKILL"); } catch {}
  try { child.kill("SIGKILL"); } catch {}
}
function killAllChildren() {
  for (const c of liveChildren) killTree(c);
  liveChildren.clear();
}
function installCleanup() {
  if (cleanupInstalled) return;
  cleanupInstalled = true;
  process.on("exit", killAllChildren);
  for (const sig of ["SIGTERM", "SIGHUP"]) {
    process.on(sig, () => { killAllChildren(); process.exit(128 + (sig === "SIGTERM" ? 15 : 1)); });
  }
}

// Hard ceiling on children this process keeps alive at once, across every
// run() call in it, whatever concurrency the callers ask for.
const kMaxLiveChildren = 8;
const slotWaiters = [];
let slotsInUse = 0;
function acquireSlot() {
  if (slotsInUse < kMaxLiveChildren) { slotsInUse++; return Promise.resolve(); }
  return new Promise((r) => slotWaiters.push(r));
}
function releaseSlot() {
  const w = slotWaiters.shift();
  if (w) w(); else slotsInUse--;
}

async function runFile(file, opts, deps, workerId) {
  await acquireSlot();
  try { return await runFileNow(file, opts, deps, workerId); } finally { releaseSlot(); }
}

function runFileNow(file, opts, deps, workerId) {
  const { kEventPrefix } = deps;
  return new Promise((resolveFile) => {
    const events = [];
    const result = { events, counts: null, code: 0, signal: null, sawResult: false, failed: false };
    const execArgv = [...opts.execArgv];
    const args = [...execArgv, file, ...opts.argv];
    const env = Object.assign({}, opts.env, { NODERATI_TEST_CHILD: "1", NODE_TEST_CONTEXT: "child-v8", NODE_TEST_WORKER_ID: String(workerId), NODERATI_DIE_WITH_PARENT: "1" });
    let child;
    installCleanup();
    try {
      child = spawn(process.execPath, args, { cwd: opts.cwd, env, stdio: ["ignore", "pipe", "pipe"], signal: opts.signal });
    } catch (e) {
      result.spawnError = e; resolveFile(result); return;
    }
    liveChildren.add(child);
    if (opts.signal) opts.signal.addEventListener("abort", () => killTree(child), { once: true });
    let outBuf = "";
    const onLine = (line) => {
      if (line.startsWith(kEventPrefix)) {
        let ev;
        try { ev = JSON.parse(line.slice(kEventPrefix.length)); } catch { events.push({ type: "test:stdout", data: { file, message: line + "\n" } }); return; }
        const d = ev.data;
        if (d && d.details && d.details.error !== undefined) d.details.error = reviveError(d.details.error);
        if (ev.type === "test:summary") { result.counts = d.counts; return; }
        if (ev.type === "test:pass" || ev.type === "test:fail") {
          result.sawResult = true;
          if (ev.type === "test:fail" && d.nesting === 0 && !(d.todo !== undefined) && !d.skip) result.failed = true;
          if (ev.type === "test:fail" && !(d.todo !== undefined) && !d.skip) result.anyFail = true;
        }
        events.push(ev);
      } else {
        events.push({ type: "test:stdout", data: { file, message: line + "\n" } });
      }
    };
    child.stdout.setEncoding("utf8");
    child.stdout.on("data", (chunk) => {
      outBuf += chunk;
      let i;
      while ((i = outBuf.indexOf("\n")) !== -1) { onLine(outBuf.slice(0, i)); outBuf = outBuf.slice(i + 1); }
    });
    child.stderr.setEncoding("utf8");
    child.stderr.on("data", (chunk) => { events.push({ type: "test:stderr", data: { file, message: chunk } }); });
    child.on("error", (e) => { result.spawnError = e; });
    child.on("close", (code, signal) => {
      liveChildren.delete(child);
      // Whatever the test left behind in its group goes with it.
      try { process.kill(-child.pid, "SIGKILL"); } catch {}
      if (outBuf.length) { onLine(outBuf); outBuf = ""; }
      result.code = code; result.signal = signal;
      resolveFile(result);
    });
  });
}

function emitFileOutcome(stream, file, r, startedAt, top) {
  // A file that never used node:test is a test of its own; a file that
  // exited badly without a failing test reported is a failure.
  const duration = Number((now() - startedAt).toFixed(6));
  const base = { name: file, nesting: 0, file, line: 1, column: 1, testNumber: ++top.n };
  const bad = r.spawnError || (r.code !== 0 && r.code !== null) || r.signal;
  if (!r.sawResult || (bad && !r.anyFail)) {
    const data = Object.assign({}, base, { details: { duration_ms: duration, type: "test" } });
    if (bad) {
      const err = new Error(r.spawnError ? r.spawnError.message : "test failed");
      err.code = "ERR_TEST_FAILURE"; err.failureType = "testCodeFailure";
      err.exitCode = r.code; err.signal = r.signal;
      err.cause = err;
      data.details.error = err;
      stream.report("test:start", { name: file, nesting: 0, file, line: 1, column: 1, testNumber: base.testNumber });
      stream.report("test:fail", data);
      top.counts.tests++; top.counts.failed++; top.counts.topLevel++; top.success = false;
    } else {
      stream.report("test:start", { name: file, nesting: 0, file, line: 1, column: 1, testNumber: base.testNumber });
      stream.report("test:pass", data);
      top.counts.tests++; top.counts.passed++; top.counts.topLevel++;
    }
  }
}

export function __run(options = {}, deps) {
  const { flagValue } = deps;
  if (options === null || typeof options !== "object") validateObject(options, "options");
  validateObject(options, "options");
  const { files, globPatterns, concurrency, timeout, cwd = process.cwd(), execArgv = [], argv = [], env = process.env,
    only, testNamePatterns, testSkipPatterns, signal, setup, isolation = "process", inspectPort, forceExit, watch } = options;
  if (files != null) { validateArray(files, "options.files"); for (const f of files) validateString(f, "options.files[]"); }
  if (globPatterns != null) { validateArray(globPatterns, "options.globPatterns"); }
  if (concurrency !== undefined && typeof concurrency !== "boolean") validateNumber(concurrency, "options.concurrency", 1);
  if (timeout !== undefined && timeout !== Infinity) validateNumber(timeout, "options.timeout", 0);
  validateOneOf(isolation, "options.isolation", ["process", "none"]);
  if (setup !== undefined) validateFunction(setup, "options.setup");
  if (watch !== undefined) validateBoolean(watch, "options.watch");
  if (only !== undefined) validateBoolean(only, "options.only");
  if (options.coverage !== undefined) validateBoolean(options.coverage, "options.coverage");
  for (const k of ["lineCoverage", "branchCoverage", "functionCoverage"]) {
    if (options[k] !== undefined) validateInteger(options[k], "options." + k, 0, 100);
  }
  for (const k of ["coverageExcludeGlobs", "coverageIncludeGlobs"]) {
    if (options[k] !== undefined) {
      for (const g of [].concat(options[k])) validateString(g, "options." + k);
    }
  }
  if (options.testTagFilters !== undefined) {
    const f = typeof options.testTagFilters === "string" ? [options.testTagFilters] : options.testTagFilters;
    validateArray(f, "options.testTagFilters");
    for (const t of f) validateString(t, "options.testTagFilters[]");
  }

  const stream = new TestsStream();
  // Node refuses to run files from inside a file the runner itself started:
  // a run() whose patterns match the calling file would otherwise recurse
  // without bound.
  if (process.env.NODE_TEST_CONTEXT !== undefined) {
    process.emitWarning("node:test run() is being called recursively within a test file. skipping running files.");
    setImmediate(() => stream.push(null));
    return stream;
  }
  const parallel = Math.min(kMaxLiveChildren, concurrency === true ? Math.max(1, availableParallelism() - 1) :
    typeof concurrency === "number" ? concurrency : Math.max(1, Math.min(4, availableParallelism() - 1)));

  const childArgv = inheritedExecArgv();
  const extra = [];
  if (only) extra.push("--test-only");
  for (const p of [].concat(testNamePatterns || [])) extra.push("--test-name-pattern=" + (p instanceof RegExp ? String(p) : p));
  for (const p of [].concat(testSkipPatterns || [])) extra.push("--test-skip-pattern=" + (p instanceof RegExp ? String(p) : p));
  if (timeout !== undefined && timeout !== Infinity) extra.push("--test-timeout=" + timeout);
  const baseOpts = { execArgv: [...childArgv, ...execArgv, ...extra], argv, cwd, env, signal };

  const top = { n: 0, counts: { tests: 0, suites: 0, passed: 0, failed: 0, cancelled: 0, skipped: 0, todo: 0, topLevel: 0 }, success: true };

  (async () => {
    // Give the caller a tick to attach listeners.
    await new Promise((r) => setImmediate(r));
    if (setup) await setup(stream);
    const started = now();
    let list;
    if (files != null) list = files.map((f) => (isAbsolute(f) ? f : resolve(cwd, f)));
    else if (globPatterns != null) list = resolveGlobs(globPatterns, cwd);
    else list = discoverDefault(cwd);

    // Run files with bounded parallelism; report them in order.
    const results = new Array(list.length);
    const startedAt = new Array(list.length);
    let next = 0;
    let reportIdx = 0;
    const flushReady = () => {
      while (reportIdx < list.length && results[reportIdx]) {
        const r = results[reportIdx];
        const file = list[reportIdx];
        for (const ev of r.events) {
          const d = ev.data;
          if (d && d.nesting === 0 && (ev.type === "test:start" || ev.type === "test:pass" || ev.type === "test:fail" || ev.type === "test:enqueue" || ev.type === "test:dequeue")) {
            d.testNumber = ev.type === "test:start" ? top.n + 1 : (ev.type === "test:pass" || ev.type === "test:fail") ? ++top.n : top.n + 1;
          }
          if (d && d.file === undefined && ev.type !== "test:stdout" && ev.type !== "test:stderr") d.file = file;
          if (ev.type === "test:diagnostic" && d.file === undefined) d.file = file;
          stream.report(ev.type, d);
        }
        if (r.counts) {
          for (const k of Object.keys(top.counts)) top.counts[k] += r.counts[k] || 0;
          if (!r.counts.success && r.counts.failed + r.counts.cancelled > 0) top.success = false;
        }
        emitFileOutcome(stream, file, r, startedAt[reportIdx], top);
        reportIdx++;
      }
    };
    const worker = async (_, w) => {
      for (;;) {
        const i = next++;
        if (i >= list.length || (signal && signal.aborted)) return;
        startedAt[i] = now();
        results[i] = await runFile(list[i], baseOpts, deps, w + 1);
        flushReady();
      }
    };
    await Promise.all(Array.from({ length: Math.min(parallel, list.length) }, worker));
    flushReady();
    const duration = Number((now() - started).toFixed(6));
    const c = top.counts;
    const success = top.success && c.failed === 0 && c.cancelled === 0;
    for (const [label, key] of [["tests", "tests"], ["suites", "suites"], ["pass", "passed"], ["fail", "failed"], ["cancelled", "cancelled"], ["skipped", "skipped"], ["todo", "todo"]]) {
      stream.report("test:diagnostic", { nesting: 0, message: label + " " + c[key] });
    }
    stream.report("test:diagnostic", { nesting: 0, message: "duration_ms " + duration });
    stream.report("test:summary", { counts: Object.assign({}, c), duration_ms: duration, success, file: undefined });
    stream.success = success;
    stream.push(null);
  })().catch((err) => stream.destroy(err));
  return stream;
}

export async function __cli(patterns, deps) {
  const { run, flagValue, loadReporter, runReporter, resolveDestination } = deps;
  const cwd = process.cwd();
  const isolation = flagValue("--test-isolation") || flagValue("--experimental-test-isolation");
  const names = deps.flagValues("--test-reporter").filter((v) => typeof v === "string");
  const dests = deps.flagValues("--test-reporter-destination").filter((v) => typeof v === "string");
  const list = patterns.length ? resolveGlobs(patterns, cwd) : discoverDefault(cwd);
  if (patterns.length && list.length === 0) {
    process.stderr.write("Could not find '" + patterns.join("', '") + "'\n");
    process.exitCode = 1;
    return;
  }
  if (isolation === "none") {
    for (const f of list) await import(pathToFileURL(f).href);
    return;
  }
  const concurrency = flagValue("--test-concurrency");
  const ac = new AbortController();
  const onSigint = () => ac.abort();
  process.once("SIGINT", onSigint);
  const stream = run({ files: list, cwd, signal: ac.signal, concurrency: concurrency !== undefined ? Number(concurrency) : undefined });
  const selected = names.length ? names : ["spec"];
  const jobs = [];
  const sources = selected.map(() => []);
  // Fan the single stream out to each reporter.
  const fans = selected.map(() => {
    const q = []; const waiters = []; let closed = false;
    return {
      push(ev) { if (waiters.length) waiters.shift()({ value: ev, done: false }); else q.push(ev); },
      close() { closed = true; for (const w of waiters.splice(0)) w({ value: undefined, done: true }); },
      [Symbol.asyncIterator]() { return this; },
      next() { if (q.length) return Promise.resolve({ value: q.shift(), done: false }); if (closed) return Promise.resolve({ value: undefined, done: true }); return new Promise((r) => waiters.push(r)); },
      return() { closed = true; return Promise.resolve({ value: undefined, done: true }); },
      on() { return this; },
    };
  });
  for (let i = 0; i < selected.length; i++) {
    jobs.push((async () => {
      const R = await loadReporter(selected[i]);
      let dest = resolveDestination(dests[i]);
      let closeDest;
      if (!dest) {
        const fs = await import("fs");
        dest = fs.createWriteStream(dests[i]);
        closeDest = () => new Promise((r) => dest.end(r));
      }
      await runReporter(R, fans[i], dest);
      if (closeDest) await closeDest();
    })());
  }
  let success = true;
  for await (const ev of stream) {
    if (ev.type === "test:summary") success = ev.data.success;
    for (const f of fans) f.push(ev);
  }
  for (const f of fans) f.close();
  await Promise.all(jobs);
  process.removeListener("SIGINT", onSigint);
  if (!success) process.exitCode = 1;
}
