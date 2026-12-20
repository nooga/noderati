import assertModule from "assert";
import { inspect } from "util";
import { AsyncLocalStorage } from "async_hooks";
import { codes } from "noderati-internal:errors";
import {
  validateAbortSignal, validateFunction, validateNumber, validateObject,
  validateUint32, validateOneOf, validateString,
} from "noderati-internal:validators";
import { MockTracker, mock } from "noderati-internal:test-mock";
import * as reporters from "node:test/reporters";

const { ERR_INVALID_ARG_TYPE, ERR_OUT_OF_RANGE } = codes;

const now = () => (typeof performance !== "undefined" ? performance.now() : Date.now());
const kTimeoutMax = 2 ** 31 - 1;
const als = new AsyncLocalStorage();

// --- errors --------------------------------------------------------------
class TestFailure extends Error {
  constructor(cause, failureType) {
    const message = cause && typeof cause === "object" && "message" in cause ? String(cause.message)
      : typeof cause === "string" ? cause : inspect(cause);
    super(message);
    this.code = "ERR_TEST_FAILURE";
    this.failureType = failureType;
    this.cause = cause;
    Object.defineProperty(this, "name", { value: "Error", configurable: true, writable: true });
    if (cause && typeof cause === "object" && typeof cause.stack === "string") this.stack = cause.stack;
  }
}
function makeFailure(cause, failureType) {
  if (cause instanceof TestFailure) return cause;
  return new TestFailure(cause, failureType);
}

function callSite() {
  const stack = String(new Error().stack || "").split("\n");
  for (const line of stack) {
    const m = line.match(/\(?((?:file:\/\/)?\/[^():]+):(\d+):(\d+)\)?\s*$/);
    if (m && !m[1].includes("noderati-shim") && !m[1].includes("node:test")) {
      return { file: m[1].replace(/^file:\/\//, ""), line: Number(m[2]), column: Number(m[3]) };
    }
  }
  return undefined;
}

// --- command line --------------------------------------------------------
function flagValues(name) {
  const out = [];
  const argv = process.execArgv || [];
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a === name) { if (i + 1 < argv.length && !argv[i + 1].startsWith("-")) out.push(argv[++i]); else out.push(true); }
    else if (a.startsWith(name + "=")) out.push(a.slice(name.length + 1));
  }
  return out;
}
const flagValue = (name) => { const v = flagValues(name); return v.length ? v[v.length - 1] : undefined; };
const hasFlag = (name) => flagValues(name).length > 0 || (process.env.NODE_OPTIONS || "").split(/\s+/).includes(name);

const isChild = process.env.NODERATI_TEST_CHILD === "1";
const kEventPrefix = "\u0001NODERATI-TEST-EVENT ";

function toRegExp(p) {
  const m = /^\/(.*)\/([a-z]*)$/s.exec(p);
  try { return m ? new RegExp(m[1], m[2]) : new RegExp(p); } catch { return new RegExp(p.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")); }
}
function patternsFrom(name) { return flagValues(name).filter((v) => typeof v === "string").map(toRegExp); }

// --- harness -------------------------------------------------------------
class Harness {
  constructor() {
    this.listeners = [];
    this.counts = { tests: 0, suites: 0, passed: 0, failed: 0, cancelled: 0, skipped: 0, todo: 0, topLevel: 0 };
    this.startTime = now();
    this.onlyMode = hasFlag("--test-only");
    this.namePatterns = patternsFrom("--test-name-pattern");
    this.skipPatterns = patternsFrom("--test-skip-pattern");
    this.defaultTimeout = flagValue("--test-timeout") !== undefined ? Number(flagValue("--test-timeout")) : Infinity;
    this.nextId = 0;
    this.finalized = false;
    this.flushing = false;
    this.running = new Set();
    this.reporterJobs = [];
    this.sources = [];
    this.started = false;
    this.success = true;
    this.root = undefined;
  }
  emit(type, data) {
    for (const l of this.listeners) l(type, data);
  }
  subscribe(fn) { this.listeners.push(fn); }
}

let harness = new Harness();

function eventBase(test) {
  const loc = test.loc;
  const d = { name: test.name, nesting: test.nesting, testNumber: test.testNumber, testId: test.id };
  if (loc) { d.file = loc.file; d.line = loc.line; d.column = loc.column; }
  return d;
}

// --- test ----------------------------------------------------------------
function normalizeArgs(name, options, fn) {
  if (typeof name === "function") { fn = name; options = {}; name = fn.name || "<anonymous>"; }
  else if (typeof name === "object" && name !== null) { fn = options; options = name; name = (typeof fn === "function" && fn.name) || "<anonymous>"; }
  else if (typeof options === "function") { fn = options; options = {}; }
  else if (typeof fn === "function" && (name === undefined || name === null)) name = fn.name || "<anonymous>";
  if (options == null) options = {};
  if (typeof options !== "object" || Array.isArray(options)) {
    throw new ERR_INVALID_ARG_TYPE("options", "object", options);
  }
  if (typeof fn !== "function") fn = undefined;
  if (name === undefined || name === "") name = fn && fn.name ? fn.name : "<anonymous>";
  return { name: String(name), options: Object.assign({}, options), fn };
}

function validateOptions(o) {
  if (o.timeout != null && o.timeout !== Infinity) validateNumber(o.timeout, "options.timeout", 0, kTimeoutMax);
  if (o.concurrency != null && typeof o.concurrency !== "boolean") validateUint32(o.concurrency, "options.concurrency", true);
  if (o.signal !== undefined) validateAbortSignal(o.signal, "options.signal");
  if (o.plan !== undefined) validateUint32(o.plan, "options.plan");
}

let testIds = 0;

class Test {
  constructor(name, options, fn, parent, isSuite, loc) {
    validateOptions(options);
    this.id = ++testIds;
    this.name = name;
    this.options = options;
    this.fn = fn;
    this.parent = parent;
    this.isSuite = isSuite;
    this.loc = loc;
    this.nesting = parent ? parent.nesting + 1 : -1;
    this.children = [];
    this.hooks = { before: [], after: [], beforeEach: [], afterEach: [] };
    this.diagnostics = [];
    this.state = "pending"; // pending | running | finished
    this.passed = true;
    this.error = undefined;
    this.failureType = undefined;
    this.cancelled = false;
    const flag = (v) => (v === true || typeof v === "string");
    this.skipped = flag(options.skip) ? options.skip : (parent && !parent.isRoot && parent.skipped ? parent.skipped : false);
    this.todoMsg = flag(options.todo) ? options.todo : (parent && !parent.isRoot && parent.todoMsg !== undefined ? parent.todoMsg : undefined);
    this.expectFailure = options.expectFailure;
    this.expectedFailureMessage = undefined;
    this.duration = 0;
    this.ready = false;
    this.queue = [];
    this.active = 0;
    this.planned = options.plan !== undefined ? { count: options.plan, wait: false } : undefined;
    this.assertions = 0;
    this.planWaiter = undefined;
    this.attempt = 0;
    this.testNumber = parent ? parent.children.length + 1 : 0;
    this.abort = new AbortController();
    this.done = new Promise((resolve) => { this.resolveDone = resolve; });
    this.reportState = 0;
    this.reportedChildren = 0;
    this.mockTracker = undefined;
    this.ctx = undefined;
    this.only = !!options.only;
    this.runOnlyChildren = false;
    let c = options.concurrency;
    if (c === true) c = Infinity;
    else if (c === false || c == null) c = parent && parent.concurrencyInherit ? parent.concurrency : 1;
    this.concurrency = c;
    this.concurrencyInherit = options.concurrency != null ? false : (parent ? parent.concurrencyInherit : false);
    this.timeout = options.timeout != null ? options.timeout : (parent && parent.timeout !== undefined && parent.timeout !== Infinity && !parent.isRoot ? Infinity : harness.defaultTimeout);
    this.isRoot = false;
    if (options.signal) {
      const forward = () => this.cancel(new TestFailure("The test was aborted", "abortedByParent"), true);
      if (options.signal.aborted) queueMicrotask(forward); else options.signal.addEventListener("abort", forward, { once: true });
    }
  }
  get fullName() {
    return this.parent && !this.parent.isRoot ? this.parent.fullName + " > " + this.name : this.name;
  }
  get context() {
    if (!this.ctx) this.ctx = this.isSuite ? new SuiteContext(this) : new TestContext(this);
    return this.ctx;
  }
  get mocks() {
    if (!this.mockTracker) this.mockTracker = new MockTracker();
    return this.mockTracker;
  }
  hasOnlyAncestor() {
    for (let t = this; t; t = t.parent) if (t.only) return true;
    return false;
  }
  hasOnlyDescendant() {
    return this.children.some((c) => c.only || c.hasOnlyDescendant());
  }
  matchesPatterns() {
    const h = harness;
    if (!h.namePatterns.length && !h.skipPatterns.length) return true;
    const names = [];
    for (let t = this; t && !t.isRoot; t = t.parent) names.unshift(t.name);
    const full = names.join(" ");
    if (h.skipPatterns.some((r) => r.test(full) || r.test(this.name))) return false;
    if (h.namePatterns.length === 0) return true;
    if (this.isSuite) return true;
    return h.namePatterns.some((r) => r.test(full) || r.test(this.name));
  }
  // The skip/todo state as the user wrote it (options) plus runtime changes.
  addChild(child) {
    this.children.push(child);
    this.queue.push(child);
    if (this.isRoot) scheduleRoot();
    this.pump();
  }
  pump() {
    if (!this.ready) return;
    while (this.queue.length && this.active < this.concurrency) {
      const child = this.queue.shift();
      this.active++;
      child.start();
      child.done.then(() => { this.active--; this.pump(); });
    }
  }
  cancel(error, abortOnly) {
    if (this.state === "finished") return;
    this.cancelled = true;
    this.passed = false;
    if (this.error === undefined) { this.error = error; this.failureType = error.failureType; }
    try { this.abort.abort(error); } catch {}
    if (this.cancelHook) this.cancelHook();
  }
  async runHookList(list, ownerCtxTest, arg) {
    for (const h of list) {
      await als.run(ownerCtxTest, () => callWithDone(h.fn, arg, h.options));
    }
  }
  collectEach(kind) {
    const chain = [];
    for (let s = this.parent; s; s = s.parent) {
      if (kind === "beforeEach") chain.unshift(...s.hooks[kind].map((h) => ({ h, owner: s })));
      else chain.push(...s.hooks[kind].map((h) => ({ h, owner: s })));
    }
    return chain;
  }
  async runEach(kind, ctx) {
    for (const { h, owner } of this.collectEach(kind)) {
      await als.run(owner, () => callWithDone(h.fn, ctx, h.options));
    }
  }
  finish() {
    if (this.state === "finished") return;
    this.state = "finished";
    harness.running.delete(this);
    this.resolveDone();
    scheduleFlush();
  }
  start() {
    if (this.state !== "pending") return;
    this.state = "running";
    harness.running.add(this);
    this.begin = now();
    harness.emit("test:dequeue", eventBase(this));
    this.run().then(undefined, (err) => {
      this.passed = false;
      this.error = makeFailure(err, "testCodeFailure");
    }).then(() => {
      this.duration = Number((now() - this.begin).toFixed(6));
      this.finish();
    });
  }
  async run() {
    if (!this.matchesPatterns()) { this.filtered = true; this.skipped = false; return; }
    if (harness.onlyMode && !this.isRoot && hasAnyOnly(harness.root) && !(this.hasOnlyAncestor() || this.hasOnlyDescendant())) {
      this.skipped = this.skipped || true;
    }
    if (this.skipped) { this.ready = true; this.skipChildren(); return; }
    const ctx = this.context;
    let timer;
    let timedOut;
    const timeoutPromise = this.timeout !== Infinity && this.timeout >= 0
      ? new Promise((resolve) => {
        timer = setTimeout(() => {
          const err = new TestFailure("test timed out after " + this.timeout + "ms", "testTimeoutFailure");
          timedOut = err;
          this.cancel(err);
          resolve();
        }, this.timeout);
        if (timer && typeof timer.unref === "function" && false) timer.unref();
      })
      : null;
    this.cancelHook = null;
    const cancelled = new Promise((resolve) => { this.cancelHook = resolve; });
    const guard = (p) => Promise.race([p, cancelled]);
    try {
      if (this.isSuite) {
        await guard(this.runSuite(ctx));
      } else {
        await guard(this.runTest(ctx));
      }
    } finally {
      if (timer) clearTimeout(timer);
    }
    if (this.mockTracker) { try { this.mockTracker.reset(); } catch {} }
    if (this.cancelled) {
      this.cancelChildren();
      await this.waitChildren();
    }
    this.finalizeResult();
  }
  skipChildren() {
    for (const c of this.children) { if (c.state === "pending") { c.skipped = c.skipped || true; } }
  }
  cancelChildren() {
    for (const c of this.children) {
      if (c.state === "finished") continue;
      const err = new TestFailure("test did not finish before its parent and was cancelled", "cancelledByParent");
      if (c.state === "pending") {
        c.state = "running"; harness.running.add(c);
        c.cancelled = true; c.passed = false; c.error = err; c.failureType = "cancelledByParent";
        c.duration = 0; c.finish();
        this.queue = this.queue.filter((q) => q !== c);
      } else {
        c.cancel(err);
        c.cancelChildren();
      }
    }
  }
  async waitChildren() {
    for (let i = 0; i < this.children.length; i++) await this.children[i].done;
  }
  async runSuite(ctx) {
    try {
      await this.runHookList(this.hooks.before, this, ctx);
    } catch (err) {
      this.passed = false; this.error = makeFailure(err, "hookFailed");
      this.failureType = "hookFailed";
      this.ready = false;
      this.queue = [];
      for (const c of this.children) if (c.state === "pending") {
        c.cancelled = true; c.passed = false; c.state = "running"; harness.running.add(c);
        c.error = new TestFailure("test did not finish before its parent and was cancelled", "cancelledByParent");
        c.failureType = "cancelledByParent"; c.finish();
      }
      try { await this.runHookList(this.hooks.after, this, ctx); } catch {}
      return;
    }
    this.ready = true;
    this.pump();
    await this.waitChildren();
    try {
      await this.runHookList(this.hooks.after, this, ctx);
    } catch (err) {
      if (this.passed) { this.passed = false; this.error = makeFailure(err, "hookFailed"); this.failureType = "hookFailed"; }
    }
  }
  async runTest(ctx) {
    let failed = false;
    try {
      await this.runEach("beforeEach", ctx);
      this.ready = true;
      this.pump();
      if (this.fn) await als.run(this, () => callWithDone(this.fn, ctx, this.options, this));
      await this.waitChildren();
      if (this.planned) await this.checkPlan();
    } catch (err) {
      if (err && err.__noderatiSkip) { this.skipped = err.message || true; }
      else {
        failed = true;
        this.passed = false;
        this.error = makeFailure(err, this.failureTypeFor(err));
        this.failureType = this.error.failureType;
      }
    }
    this.ready = true;
    try { await this.waitChildren(); } catch {}
    try {
      await this.runHookList(this.hooks.after, this, ctx);
    } catch (err) {
      if (this.passed) { this.passed = false; this.error = makeFailure(err, "hookFailed"); this.failureType = "hookFailed"; }
    }
    try {
      await this.runEach("afterEach", ctx);
    } catch (err) {
      if (this.passed) { this.passed = false; this.error = makeFailure(err, "hookFailed"); this.failureType = "hookFailed"; }
    }
  }
  failureTypeFor(err) {
    if (err && err.failureType) return err.failureType;
    return "testCodeFailure";
  }
  checkPlan() {
    const p = this.planned;
    const count = () => this.assertions;
    const bad = () => new Error("plan expected " + p.count + " assertions but received " + count());
    if (count() === p.count) return;
    if (p.wait === false || p.wait === undefined) throw bad();
    return new Promise((resolve, reject) => {
      let timer;
      this.planWaiter = () => { if (count() >= p.count) { clearTimeout(timer); this.planWaiter = undefined; count() === p.count ? resolve() : reject(bad()); } };
      if (typeof p.wait === "number") timer = setTimeout(() => { this.planWaiter = undefined; reject(bad()); }, p.wait);
    });
  }
  finalizeResult() {
    if (this.filtered) return;
    // An expected failure inverts the verdict.
    if (this.expectFailure !== undefined && this.expectFailure !== false && !this.isSuite && !this.skipped) {
      const matched = this.passed ? false : expectFailureMatches(this.expectFailure, this.error);
      if (!this.passed && matched) {
        this.passed = true;
        this.expectedFailure = true;
        this.expectedFailureLabel = expectFailureLabel(this.expectFailure);
        this.error = undefined;
      } else if (this.passed) {
        this.passed = false;
        this.failureType = "expectedFailure";
        this.error = new TestFailure("test was expected to fail but passed", "expectedFailure");
      }
    }
    if (this.passed && !this.cancelled) {
      const bad = this.children.filter((c) => !c.passed && c.todoMsg === undefined && !c.expectedFailure && !c.skipped);
      if (bad.length && !this.isSuite) {
        this.passed = false; this.failedChildren = true;
        this.failureType = "subtestsFailed";
        this.error = new TestFailure(bad.length + " subtest" + (bad.length === 1 ? "" : "s") + " failed", "subtestsFailed");
      } else if (bad.length && this.isSuite) {
        this.passed = false; this.failedChildren = true;
        this.failureType = "subtestsFailed";
        this.error = new TestFailure(bad.length + " subtest" + (bad.length === 1 ? "" : "s") + " failed", "subtestsFailed");
      }
    }
    if (this.runtimeSkip !== undefined) this.skipped = this.runtimeSkip;
    if (this.runtimeTodo !== undefined) this.todoMsg = this.runtimeTodo;
  }
}

function hasAnyOnly(t) {
  return t.children.some((c) => c.only || hasAnyOnly(c));
}

function expectFailureLabel(ef) {
  if (typeof ef === "string") return ef;
  if (ef && typeof ef === "object" && !(ef instanceof RegExp) && typeof ef.label === "string") return ef.label;
  return undefined;
}
function expectFailureMatches(ef, err) {
  const cause = err && err.cause !== undefined ? err.cause : err;
  if (ef === true || typeof ef === "string") return true;
  let matcher = ef;
  if (ef && typeof ef === "object" && !(ef instanceof RegExp) && "match" in ef) matcher = ef.match;
  else if (ef && typeof ef === "object" && !(ef instanceof RegExp) && "label" in ef && Object.keys(ef).length === 1) return true;
  if (matcher === undefined) return true;
  try {
    if (typeof matcher === "function") {
      if (matcher.prototype !== undefined && (matcher === Error || matcher.prototype instanceof Error)) return cause instanceof matcher;
      return !!matcher(cause);
    }
    assertModule.throws(() => { throw cause; }, matcher);
    return true;
  } catch { return false; }
}

function callWithDone(fn, ctx, options, test) {
  if (fn.length >= 2) {
    return new Promise((resolve, reject) => {
      let called = false;
      const done = (err) => { if (called) return; called = true; err ? reject(err) : resolve(); };
      try {
        const r = fn.call(ctx, ctx, done);
        if (r && typeof r.then === "function") {
          const e = new TestFailure("passed a callback but also returned a Promise", "callbackAndPromisePresent");
          reject(e);
        }
      } catch (e) { reject(e); }
    });
  }
  return Promise.resolve().then(() => fn.call(ctx, ctx));
}

// --- contexts ------------------------------------------------------------
// filePath is the file the test run was started from, not the call site.
function entryFile(test) {
  const a = process.argv[1];
  if (typeof a === "string" && a.startsWith("/")) return a;
  return test.loc ? test.loc.file : undefined;
}
class SuiteContext {
  #test;
  constructor(test) { this.#test = test; }
  get name() { return this.#test.name; }
  get fullName() { return this.#test.isRoot ? "<root>" : this.#test.fullName; }
  get filePath() { return entryFile(this.#test); }
  get signal() { return this.#test.abort.signal; }
  get passed() { return this.#test.state === "finished" ? this.#test.passed : true; }
  get error() { return this.#test.error; }
  get attempt() { return this.#test.attempt; }
  get workerId() { const v = process.env.NODE_TEST_WORKER_ID; return v === undefined ? (isChild ? undefined : 1) : Number(v); }
  diagnostic(message) { this.#test.diagnostics.push(String(message)); }
}

const defaultAssertKeys = () => Object.keys(assertModule).filter((k) =>
  typeof assertModule[k] === "function" && !["AssertionError", "Assert", "strict", "CallTracker", "register"].includes(k) &&
  !/^[A-Z]/.test(k));
const customAssertions = new Map();

class TestContext {
  #test;
  constructor(test) { this.#test = test; }
  get name() { return this.#test.name; }
  get fullName() { return this.#test.isRoot ? "<root>" : this.#test.fullName; }
  get filePath() { return entryFile(this.#test); }
  get signal() { return this.#test.abort.signal; }
  get error() { return this.#test.error; }
  get passed() { return this.#test.state === "finished" ? this.#test.passed : true; }
  get attempt() { return this.#test.attempt; }
  get workerId() { const v = process.env.NODE_TEST_WORKER_ID; return v === undefined ? (isChild ? undefined : 1) : Number(v); }
  get tags() { return this.#test.options.tags || []; }
  get mock() { return this.#test.mocks; }
  get assert() {
    const test = this.#test;
    if (!test.assertObj) {
      const out = {};
      const self = this;
      const count = () => { test.assertions++; if (test.planWaiter) test.planWaiter(); };
      for (const key of defaultAssertKeys()) {
        out[key] = function (...args) { count(); return assertModule[key](...args); };
      }
      const snap = function () {
        const err = new Error("t.assert.snapshot is not implemented in noderati");
        err.code = "ERR_NODERATI_NOT_IMPLEMENTED";
        throw err;
      };
      out.snapshot = snap;
      out.fileSnapshot = snap;
      for (const [name, fn] of customAssertions) {
        out[name] = function (...args) { count(); return fn.apply(self, args); };
      }
      test.assertObj = out;
    }
    return test.assertObj;
  }
  diagnostic(message) { this.#test.diagnostics.push(String(message)); }
  plan(count, options = undefined) {
    if (this.#test.planned && this.#test.planned.fixed) throw new Error("cannot set plan more than once");
    validateUint32(count, "count");
    let wait = false;
    if (options !== undefined) {
      validateObject(options, "options");
      if (options.wait !== undefined) {
        if (typeof options.wait !== "boolean") { if (typeof options.wait !== "number") throw new ERR_INVALID_ARG_TYPE("options.wait", ["boolean", "number"], options.wait); validateNumber(options.wait, "options.wait", 0); }
        wait = options.wait;
      }
    }
    this.#test.planned = { count, wait };
  }
  runOnly(value) { this.#test.runOnlyChildren = !!value; }
  skip(message) { this.#test.runtimeSkip = message === undefined ? true : String(message); }
  todo(message) { this.#test.runtimeTodo = message === undefined ? true : String(message); }
  test(name, options, fn) {
    const a = normalizeArgs(name, options, fn);
    const parent = this.#test;
    const child = new Test(a.name, a.options, a.fn, parent, false, callSite());
    applyDefaults(child);
    parent.addChild(child);
    child.done.then(() => { parent.assertions++; if (parent.planWaiter) parent.planWaiter(); });
    return child.done.then(() => undefined);
  }
  before(fn, options) { validateFunction(fn, "fn"); this.#test.hooks.before.push({ fn, options }); }
  after(fn, options) { validateFunction(fn, "fn"); this.#test.hooks.after.push({ fn, options }); }
  beforeEach(fn, options) { validateFunction(fn, "fn"); this.#test.hooks.beforeEach.push({ fn, options }); }
  afterEach(fn, options) { validateFunction(fn, "fn"); this.#test.hooks.afterEach.push({ fn, options }); }
  waitFor(condition, options = kEmptyObject) {
    validateFunction(condition, "condition");
    validateObject(options, "options");
    const { interval = 50, timeout = 1000 } = options;
    validateNumber(interval, "options.interval", 0, kTimeoutMax);
    validateNumber(timeout, "options.timeout", 0, kTimeoutMax);
    return new Promise((resolve, reject) => {
      let lastError;
      let done = false;
      let polling = false;
      let pollTimer;
      const finish = (fn, v) => { if (done) return; done = true; clearTimeout(pollTimer); clearTimeout(deadline); fn(v); };
      const deadline = setTimeout(() => {
        const err = new Error("waitFor() timed out");
        if (lastError !== undefined) err.cause = lastError;
        finish(reject, err);
      }, timeout);
      const poll = async () => {
        if (done || polling) return;
        polling = true;
        try {
          const v = await condition();
          finish(resolve, v);
          return;
        } catch (e) { lastError = e; }
        polling = false;
        if (!done) pollTimer = setTimeout(poll, interval);
      };
      poll();
    });
  }
}
const kEmptyObject = Object.freeze({ __proto__: null });

// --- reporting pipeline --------------------------------------------------
function serializeError(err, depth = 0) {
  if (err === undefined) return undefined;
  if (err === null || typeof err !== "object") return { __primitive: true, value: String(err) };
  const o = { name: err.name, message: err.message, stack: err.stack, code: err.code, failureType: err.failureType };
  if (depth < 3 && err.cause !== undefined) o.cause = serializeError(err.cause, depth + 1);
  for (const k of ["expected", "actual", "operator", "generatedMessage"]) {
    if (k in err) { try { o[k] = typeof err[k] === "object" ? inspect(err[k]) : err[k]; } catch {} }
  }
  return o;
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

function startData(test) {
  const d = eventBase(test);
  if (test.skipped) d.skip = test.skipped;
  if (test.todoMsg !== undefined && !test.skipped) d.todo = test.todoMsg;
  if (test.expectFailure !== undefined && test.expectFailure !== false) d.expectFailure = test.expectedFailureLabel !== undefined ? test.expectedFailureLabel : true;
  return d;
}
function resultData(test) {
  const d = startData(test);
  d.details = { duration_ms: test.duration, type: test.isSuite ? "suite" : "test" };
  if (!test.passed) {
    d.details.error = test.error;
    if (test.cancelled) d.details.cancelled = true;
  }
  if (test.expectedFailure) {
    d.expectFailure = test.expectedFailureLabel !== undefined ? test.expectedFailureLabel : true;
  }
  return d;
}

function countResult(test) {
  const c = harness.counts;
  if (test.isSuite) c.suites++;
  else c.tests++;
  if (test.nesting === 0) c.topLevel++;
  // A suite marked todo is advisory: its own failure (a throwing hook) is
  // neither a failure nor a todo count; its children carry the todo status.
  if (test.isSuite && !test.passed && test.todoMsg !== undefined && !test.skipped) return;
  if (test.isSuite) { if (!test.passed && !test.cancelled && !test.failedChildren) c.failed++; }
  if (test.isSuite && test.passed) return;
  if (test.skipped) c.skipped++;
  else if (test.todoMsg !== undefined) c.todo++;
  else if (test.cancelled) c.cancelled++;
  else if (!test.passed) { if (!test.isSuite) c.failed++; }
  else c.passed++;
  if (!test.passed && !test.skipped && test.todoMsg === undefined) harness.success = false;
}

function reportTest(test) {
  const h = harness;
  if (test.filtered) { test.reportState = 2; return true; }
  if (test.reportState === 0) {
    if (test.state === "pending") return false;
    test.reportState = 1;
    h.emit("test:enqueue", startData(test));
    h.emit("test:start", startData(test));
  }
  if (test.reportState === 1) {
    for (; test.reportedChildren < test.children.length; test.reportedChildren++) {
      if (!reportTest(test.children[test.reportedChildren])) return false;
    }
    if (test.state !== "finished") return false;
    countResult(test);
    if (test.planned && !test.isSuite) h.emit("test:plan", Object.assign(eventBase(test), { count: test.planned.count }));
    const data = resultData(test);
    h.emit(test.passed ? "test:pass" : "test:fail", data);
    h.emit("test:complete", Object.assign({}, data, { passed: test.passed }));
    for (const d of test.diagnostics) h.emit("test:diagnostic", Object.assign(eventBase(test), { message: d }));
    test.reportState = 2;
  }
  return test.reportState === 2;
}

let flushQueued = false;
function scheduleFlush() {
  if (flushQueued) return;
  flushQueued = true;
  queueMicrotask(() => { flushQueued = false; flush(); });
}
function flush() {
  const root = harness.root;
  if (!root) return;
  for (; root.reportedChildren < root.children.length; root.reportedChildren++) {
    if (!reportTest(root.children[root.reportedChildren])) return;
  }
}

// --- harness lifecycle -----------------------------------------------------
function ensureRoot() {
  if (harness.root) return harness.root;
  const root = new Test("<root>", {}, undefined, null, true, undefined);
  root.isRoot = true;
  root.nesting = -1;
  root.timeout = Infinity;
  root.concurrency = flagValue("--test-concurrency") !== undefined ? Math.max(1, Number(flagValue("--test-concurrency")) || 1) : 1;
  root.concurrencyInherit = false;
  root.state = "running";
  harness.root = root;
  harness.running.add(root);
  installReporters();
  installUncaughtHandlers();
  return root;
}

let rootScheduled = false;
function scheduleRoot() {
  if (rootScheduled) return;
  rootScheduled = true;
  setImmediate(async () => {
    const root = harness.root;
    if (harness.finalized) return;
    try {
      await root.runHookList(root.hooks.before, root, root.context);
    } catch (err) {
      root.passed = false; root.error = makeFailure(err, "hookFailed");
      for (const c of root.queue.splice(0)) {
        c.state = "running"; c.cancelled = true; c.passed = false; c.failureType = "cancelledByParent";
        c.error = new TestFailure("test did not finish before its parent and was cancelled", "cancelledByParent");
        c.finish();
      }
    }
    root.ready = true;
    root.pump();
    harness.rootStarted = true;
    // The root ends once everything declared so far has run, even if a
    // referenced handle (a listening server a `before` opened, say) is
    // keeping the event loop alive; its `after` hooks run then.
    for (;;) {
      const n = root.children.length;
      await root.waitChildren();
      await new Promise((r) => setImmediate(r));
      if (root.children.length === n) break;
    }
    finalize();
  });
}

process.on("beforeExit", () => {
  const h = harness;
  if (!h.root || h.finalized) return;
  finalize();
});

async function finalize() {
  const h = harness;
  const root = h.root;
  if (h.finalizing) return;
  h.finalizing = true;
  // Wait for everything declared so far.
  for (;;) {
    const n = root.children.length;
    await root.waitChildren();
    if (root.children.length === n) break;
  }
  try {
    await root.runHookList(root.hooks.after, root, root.context);
  } catch (err) {
    root.passed = false; root.error = makeFailure(err, "hookFailed");
    h.success = false;
  }
  flush();
  h.finalized = true;
  const duration = Number((now() - h.startTime).toFixed(6));
  const c = Object.assign({}, h.counts);
  if (!isChild) {
    for (const [label, key] of [["tests", "tests"], ["suites", "suites"], ["pass", "passed"], ["fail", "failed"], ["cancelled", "cancelled"], ["skipped", "skipped"], ["todo", "todo"]]) {
      h.emit("test:diagnostic", { nesting: 0, message: label + " " + c[key] });
    }
    h.emit("test:diagnostic", { nesting: 0, message: "duration_ms " + duration });
  }
  h.emit("test:summary", { counts: c, duration_ms: duration, success: h.success && c.failed === 0 && c.cancelled === 0, file: undefined });
  h.emit("test:end", undefined);
  if (!(h.success && c.failed === 0 && c.cancelled === 0)) process.exitCode = 1;
  await Promise.all(h.reporterJobs);
  if (h.afterReport) await h.afterReport();
}

// Reporters --------------------------------------------------------------
class EventSource {
  constructor() { this.queue = []; this.waiters = []; this.closed = false; }
  push(ev) {
    if (this.waiters.length) this.waiters.shift()({ value: ev, done: false });
    else this.queue.push(ev);
  }
  close() {
    this.closed = true;
    for (const w of this.waiters.splice(0)) w({ value: undefined, done: true });
  }
  [Symbol.asyncIterator]() { return this; }
  next() {
    if (this.queue.length) return Promise.resolve({ value: this.queue.shift(), done: false });
    if (this.closed) return Promise.resolve({ value: undefined, done: true });
    return new Promise((resolve) => this.waiters.push(resolve));
  }
  return() { this.closed = true; return Promise.resolve({ value: undefined, done: true }); }
  on() { return this; }
}

function resolveDestination(dest) {
  if (dest === undefined || dest === "stdout") return process.stdout;
  if (dest === "stderr") return process.stderr;
  return null;
}

async function loadReporter(name) {
  if (reporters[name] && ["spec", "tap", "dot", "junit", "lcov"].includes(name)) return reporters[name];
  const path = await import("path");
  const url = await import("url");
  let spec = name;
  if (name.startsWith(".") || path.isAbsolute(name)) spec = url.pathToFileURL(path.resolve(process.cwd(), name)).href;
  const mod = await import(spec);
  return mod.default !== undefined ? mod.default : mod;
}

function runReporter(Reporter, source, dest, stdoutTTY) {
  return (async () => {
    let out;
    if (typeof Reporter === "function" && Reporter.prototype && typeof Reporter.prototype.pipe === "function") out = new Reporter({ writableObjectMode: true, readableObjectMode: false });
    else if (typeof Reporter === "function") {
      try { out = Reporter(source); } catch (e) { if (e instanceof TypeError && /constructor/.test(e.message)) out = new Reporter({}); else throw e; }
    } else out = Reporter;
    const write = async (chunk) => {
      if (dest.write) {
        if (dest.write(chunk) === false && dest.once) await new Promise((r) => dest.once("drain", r));
      }
    };
    if (out && typeof out.pipe === "function" && typeof out.write === "function") {
      out.on("data", (d) => { write(d); });
      const fin = new Promise((r) => out.once("end", r));
      for await (const ev of source) out.write(ev);
      out.end();
      await fin;
    } else if (out && typeof out[Symbol.asyncIterator] === "function") {
      for await (const chunk of out) await write(chunk);
    } else if (out && typeof out[Symbol.iterator] === "function") {
      for (const chunk of out) await write(chunk);
    } else if (out && typeof out.then === "function") {
      await out;
    }
  })();
}

function installReporters() {
  const h = harness;
  if (isChild) {
    h.subscribe((type, data) => {
      if (type === "test:enqueue" || type === "test:dequeue" || type === "test:complete" || type === "test:end") return;
      const d = data && data.details && data.details.error !== undefined
        ? Object.assign({}, data, { details: Object.assign({}, data.details, { error: serializeError(data.details.error) }) }) : data;
      process.stdout.write(kEventPrefix + JSON.stringify({ type, data: d }) + "\n");
    });
    return;
  }
  const names = flagValues("--test-reporter").filter((v) => typeof v === "string");
  const dests = flagValues("--test-reporter-destination").filter((v) => typeof v === "string");
  const selected = names.length ? names : ["spec"];
  selected.forEach((name, i) => {
    const source = new EventSource();
    h.sources.push(source);
    h.subscribe((type, data) => source.push({ type, data }));
    h.subscribe((type) => { if (type === "test:end") source.close(); });
    const destName = dests[i];
    h.reporterJobs.push((async () => {
      const R = await loadReporter(name);
      let dest = resolveDestination(destName);
      let closeDest;
      if (!dest) {
        const fs = await import("fs");
        dest = fs.createWriteStream(destName);
        closeDest = () => new Promise((r) => dest.end(r));
      }
      await runReporter(R, source, dest);
      if (closeDest) await closeDest();
    })());
  });
}

let handlersInstalled = false;
function installUncaughtHandlers() {
  if (handlersInstalled) return;
  handlersInstalled = true;
  const attribute = (err, failureType) => {
    let target;
    const store = als.getStore();
    if (store && store.state === "running" && !store.isRoot) target = store;
    if (!target) {
      for (const t of harness.running) if (!t.isRoot && !t.isSuite) target = t;
    }
    if (!target) for (const t of harness.running) if (!t.isRoot) target = t;
    if (!target || harness.finalized) return false;
    if (target.passed) { target.passed = false; target.error = makeFailure(err, failureType); target.failureType = failureType; }
    if (target.planWaiter) { /* leave pending */ }
    scheduleFlush();
    return true;
  };
  process.on("uncaughtException", (err, origin) => {
    if (attribute(err, "uncaughtException")) return;
    if (process.listenerCount("uncaughtException") > 1) return;
    process.removeAllListeners("uncaughtException");
    throw err;
  });
  process.on("unhandledRejection", (err) => {
    if (attribute(err, "unhandledRejection")) return;
    if (process.listenerCount("unhandledRejection") > 1) return;
    throw err;
  });
}

// --- public api --------------------------------------------------------------
function applyDefaults(t) { /* hook for future per-test defaults */ }

function addTest(name, options, fn, overrides) {
  const a = normalizeArgs(name, options, fn);
  Object.assign(a.options, overrides);
  const root = ensureRoot();
  const parent = als.getStore() && !als.getStore().isRoot && als.getStore().isSuite ? currentSuiteFor() : currentSuiteFor();
  const t = new Test(a.name, a.options, a.fn, parent, false, callSite());
  applyDefaults(t);
  parent.addChild(t);
  return t.done.then(() => undefined);
}

let currentSuite = null;
function currentSuiteFor() {
  return currentSuite || ensureRoot();
}

function addSuite(name, options, fn, overrides) {
  const a = normalizeArgs(name, options, fn);
  Object.assign(a.options, overrides);
  ensureRoot();
  const parent = currentSuiteFor();
  const s = new Test(a.name, a.options, a.fn, parent, true, callSite());
  parent.addChild(s);
  if (a.fn && !s.skipped) {
    const prev = currentSuite;
    currentSuite = s;
    try {
      const r = als.run(s, () => a.fn.call(s.context, s.context));
      if (r && typeof r.then === "function") r.then(undefined, (err) => { s.passed = false; s.error = makeFailure(err, "testCodeFailure"); });
    } catch (err) {
      s.passed = false;
      s.error = makeFailure(err, "testCodeFailure");
    } finally {
      currentSuite = prev;
    }
  }
  return s.done.then(() => undefined);
}

function makeVariants(base) {
  const f = function (name, options, fn) { return base(name, options, fn, {}); };
  f.skip = (name, options, fn) => base(name, options, fn, { skip: true });
  f.todo = (name, options, fn) => base(name, options, fn, { todo: true });
  f.only = (name, options, fn) => base(name, options, fn, { only: true });
  f.expectFailure = (name, options, fn) => base(name, options, fn, { expectFailure: true });
  return f;
}

export const test = makeVariants(addTest);
export const it = test;
export const describe = makeVariants(addSuite);
export const suite = describe;
Object.defineProperty(test, "name", { value: "test" });

function hookAdder(kind) {
  const f = function (fn, options) {
    validateFunction(fn, "fn");
    if (options !== undefined) validateObject(options, "options");
    const target = currentSuiteFor();
    target.hooks[kind].push({ fn, options });
  };
  Object.defineProperty(f, "name", { value: kind });
  return f;
}
export const before = hookAdder("before");
export const after = hookAdder("after");
export const beforeEach = hookAdder("beforeEach");
export const afterEach = hookAdder("afterEach");
export const skip = test.skip;
export const todo = test.todo;
export const only = test.only;
export const expectFailure = test.expectFailure;

export function getTestContext() {
  const store = als.getStore();
  if (!store || store.isRoot && false) return undefined;
  return store.context;
}
export const snapshot = {
  setDefaultSnapshotSerializers() {},
  setResolveSnapshotPath() {},
};
export const assert = {
  register(name, fn) {
    validateString(name, "name");
    validateFunction(fn, "fn");
    customAssertions.set(name, fn);
  },
};

export { MockTracker, mock };

// --- run() and --test ----------------------------------------------------
import { __run, __cli } from "noderati-internal:test-run";
export function run(options) { return __run(options, { Test, flagValues, flagValue, kEventPrefix, reviveError }); }

Object.assign(test, {
  test, it, describe, suite, before, after, beforeEach, afterEach, mock, run, getTestContext,
  snapshot, assert, skip, todo, only, expectFailure,
});

export function __cliMain(patterns) { return __cli(patterns, { run, flagValues, flagValue, loadReporter, runReporter, resolveDestination, reporters }); }

export function __isChild() { return isChild; }

export default test;
