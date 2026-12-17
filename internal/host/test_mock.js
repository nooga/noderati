// node:test's mock tracker: mock.fn/method/getter/setter/property and the
// mock.timers clock. Mocks are restored by the owning test's tracker when the
// test ends.
import timersDefault from "timers";
import timersPromisesDefault from "timers/promises";
import { codes } from "noderati-internal:errors";
import { validateAbortSignal, validateFunction, validateObject, validateNumber, validateUint32, validateOneOf } from "noderati-internal:validators";

const { ERR_INVALID_ARG_TYPE, ERR_INVALID_ARG_VALUE, ERR_INVALID_STATE, ERR_OUT_OF_RANGE } = codes;

const noop = function () {};

function isObjectLike(v) { return (typeof v === "object" && v !== null) || typeof v === "function"; }

function checkOnCall(value, current, name) {
  validateUint32(value, name);
  if (value < current) throw new ERR_OUT_OF_RANGE(name, ">= " + current, value);
}

class MockFunctionContext {
  #calls = [];
  #impl;
  #original;
  #onceImpls = new Map();
  #restoreFn;
  #times;
  constructor(impl, original, restoreFn, times) {
    this.#impl = impl;
    this.#original = original;
    this.#restoreFn = restoreFn;
    this.#times = times;
  }
  get calls() { return this.#calls.slice(); }
  callCount() { return this.#calls.length; }
  mockImplementation(fn) { validateFunction(fn, "implementation"); this.#impl = fn; }
  mockImplementationOnce(fn, onCall) {
    validateFunction(fn, "implementation");
    const n = this.#calls.length;
    const at = onCall === undefined ? n : onCall;
    checkOnCall(at, n, "onCall");
    this.#onceImpls.set(at, fn);
  }
  resetCalls() { this.#calls = []; }
  restore() {
    this.#impl = this.#original;
    if (this.#restoreFn) this.#restoreFn();
  }
  _pick() {
    const n = this.#calls.length;
    if (this.#onceImpls.has(n)) { const fn = this.#onceImpls.get(n); this.#onceImpls.delete(n); return fn; }
    if (this.#times !== undefined && n >= this.#times) { this.restore(); return this.#original; }
    return this.#impl;
  }
  _record(call) { this.#calls.push(call); }
  _original() { return this.#original; }
}

function makeMock(original, implementation, options, restoreFn, thisFor) {
  const times = options && options.times;
  const ctx = new MockFunctionContext(implementation, original, restoreFn, times);
  const handler = {
    apply(target, thisArg, args) {
      const impl = ctx._pick();
      const call = { arguments: args, error: undefined, result: undefined, stack: new Error(), target: undefined, this: thisArg };
      try {
        call.result = Reflect.apply(impl, thisArg, args);
        return call.result;
      } catch (e) {
        call.error = e;
        throw e;
      } finally {
        ctx._record(call);
      }
    },
    construct(target, args, newTarget) {
      const impl = ctx._pick();
      const nt = newTarget === proxy ? original : newTarget;
      const call = { arguments: args, error: undefined, result: undefined, stack: new Error(), target: nt, this: undefined };
      try {
        call.result = Reflect.construct(impl, args, nt);
        call.this = call.result;
        return call.result;
      } catch (e) {
        call.error = e;
        call.this = undefined;
        throw e;
      } finally {
        ctx._record(call);
      }
    },
    get(target, prop, receiver) {
      if (prop === "mock") return ctx;
      return Reflect.get(target, prop, receiver);
    },
  };
  // The proxy target is a plain function (so a no-op default stays
  // constructible); name and length mirror the original.
  const base = typeof original === "function" ? (original === noop ? function () {} : original) : noop;
  const proxy = new Proxy(base, handler);
  return proxy;
}

class MockPropertyContext {
  #object; #key; #descriptor; #value; #accesses = []; #once = new Map(); #restored = false;
  constructor(object, key, descriptor, value) {
    this.#object = object; this.#key = key; this.#descriptor = descriptor; this.#value = value;
  }
  get accesses() { return this.#accesses.slice(); }
  accessCount() { return this.#accesses.length; }
  _get() {
    const n = this.#accesses.length;
    let value = this.#value;
    if (this.#once.has(n)) { value = this.#once.get(n); this.#once.delete(n); }
    this.#accesses.push({ type: "get", value, stack: new Error() });
    return value;
  }
  _set(v) {
    if (this.#descriptor && this.#descriptor.writable === false) {
      throw new ERR_INVALID_ARG_VALUE(String(this.#key), v, "cannot be set: property is not writable");
    }
    this.#accesses.push({ type: "set", value: v, stack: new Error() });
    this.#value = v;
  }
  mockImplementation(value) {
    this.#accesses.push({ type: "set", value, stack: new Error() });
    this.#value = value;
  }
  mockImplementationOnce(value, onAccess) {
    const n = this.#accesses.length;
    const at = onAccess === undefined ? n : onAccess;
    checkOnCall(at, n, "onAccess");
    this.#once.set(at, value);
  }
  resetAccesses() { this.#accesses = []; }
  restore() {
    if (this.#restored) return;
    this.#restored = true;
    if (this.#descriptor) Object.defineProperty(this.#object, this.#key, this.#descriptor);
    else delete this.#object[this.#key];
  }
}

// --- mock.timers ----------------------------------------------------------
const kAllApis = ["setInterval", "setTimeout", "setImmediate", "Date", "scheduler.wait"];
const kDefaultApis = ["setInterval", "setTimeout", "setImmediate", "Date"];

function abortError(signal) {
  const e = typeof DOMException === "function" ? new DOMException("The operation was aborted", "AbortError") : Object.assign(new Error("The operation was aborted"), { name: "AbortError" });
  if (signal && signal.reason !== undefined && !(typeof DOMException === "function" && signal.reason instanceof DOMException)) { try { e.cause = signal.reason; } catch {} }
  if (!e.code) { try { e.code = "ABORT_ERR"; } catch {} }
  return e;
}

class MockTimers {
  #enabled = false;
  #now = 0;
  #base = 0;
  #timers = [];
  #id = 0;
  #saved = [];
  #apis = [];
  #realDate = Date;
  #patch(obj, key, value) {
    if (!obj) return;
    const desc = Object.getOwnPropertyDescriptor(obj, key);
    this.#saved.push({ obj, key, desc });
    // Plain assignment: Object.defineProperty on an existing global does
    // not take effect in this engine (see the note in the PR).
    try { obj[key] = value; } catch {}
    if (obj[key] !== value) {
      try { Object.defineProperty(obj, key, { value, writable: true, configurable: true, enumerable: desc ? desc.enumerable : false }); } catch {}
    }
  }
  #makeTimer(fn, delay, args, repeat, immediate) {
    const id = ++this.#id;
    delay = Number(delay);
    if (!(delay >= 1)) delay = immediate ? 0 : 1;
    delay = Math.floor(delay);
    const timer = { id, fn, at: this.#now + delay, args, interval: repeat ? delay : 0, immediate, active: true };
    this.#timers.push(timer);
    const self = this;
    const handle = {
      ref() { return this; },
      unref() { return this; },
      hasRef() { return true; },
      refresh() { timer.at = self.#now + (timer.interval || delay); return this; },
      close() { timer.active = false; self.#timers = self.#timers.filter((t) => t !== timer); return this; },
      [Symbol.toPrimitive]() { return id; },
      [Symbol.dispose]() { this.close(); },
    };
    timer.handle = handle;
    return handle;
  }
  #clear(h) {
    if (h === undefined || h === null) return;
    const id = typeof h === "object" ? Number(h[Symbol.toPrimitive] ? h[Symbol.toPrimitive]() : NaN) : Number(h);
    this.#timers = this.#timers.filter((t) => t.id !== id);
  }
  enable(options = {}) {
    if (this.#enabled) throw new ERR_INVALID_STATE("MockTimers is already enabled!");
    validateObject(options, "options");
    const { apis = kDefaultApis, now = 0 } = options;
    if (!Array.isArray(apis)) throw new ERR_INVALID_ARG_TYPE("options.apis", "Array", apis);
    for (const a of apis) if (!kAllApis.includes(a)) throw new ERR_INVALID_ARG_VALUE("options.apis", a, "option is invalid");
    let start;
    if (now instanceof Date) start = now.getTime();
    else {
      if (typeof now !== "number") throw new ERR_INVALID_ARG_TYPE("options.now", ["number", "Date"], now);
      start = now;
    }
    if (!Number.isFinite(start) || start < 0) throw new ERR_INVALID_ARG_VALUE("options.now", now, "must be a non-negative finite number or a valid Date");
    if (apis.includes("Date") && globalThis.Date && globalThis.Date.isMock) throw new ERR_INVALID_STATE("Date is already being mocked!");
    this.#enabled = true;
    this.#apis = apis;
    this.#now = start;
    this.#base = start;
    this.#timers = [];
    const self = this;
    const targets = [globalThis, ...this.#moduleTargets("timers")];
    if (apis.includes("setTimeout")) {
      const st = (fn, delay, ...a) => self.#makeTimer(fn, delay, a, false, false);
      const ct = (h) => self.#clear(h);
      for (const o of targets) { this.#patch(o, "setTimeout", st); this.#patch(o, "clearTimeout", ct); }
    }
    if (apis.includes("setInterval")) {
      const si = (fn, delay, ...a) => self.#makeTimer(fn, delay, a, true, false);
      const ci = (h) => self.#clear(h);
      for (const o of targets) { this.#patch(o, "setInterval", si); this.#patch(o, "clearInterval", ci); }
    }
    if (apis.includes("setImmediate")) {
      const sim = (fn, ...a) => self.#makeTimer(fn, 0, a, false, true);
      const cim = (h) => self.#clear(h);
      for (const o of targets) { this.#patch(o, "setImmediate", sim); this.#patch(o, "clearImmediate", cim); }
    }
    if (apis.includes("Date")) {
      const RealDate = Date;
      this.#realDate = RealDate;
      const mockDate = new Proxy(RealDate, {
        construct(t, args, nt) { return Reflect.construct(t, args.length ? args : [self.#now], nt === mockDate ? t : nt); },
        apply() { return new RealDate(self.#now).toString(); },
        get(t, p, r) {
          if (p === "now") return () => self.#now;
          if (p === "isMock") return true;
          if (p === "toString") return () => "function Date() { [native code] }";
          return Reflect.get(t, p, r);
        },
      });
      this.#patch(globalThis, "Date", mockDate);
    }
    if (apis.includes("scheduler.wait")) {
      const wait = (delay, options) => new Promise((resolve, reject) => {
        const signal = options && options.signal;
        if (signal !== undefined) validateAbortSignal(signal, "options.signal");
        if (signal && signal.aborted) { reject(abortError(signal)); return; }
        const h = self.#makeTimer(() => resolve(undefined), delay, [], false, false);
        if (signal) signal.addEventListener("abort", () => { self.#clear(h); reject(abortError(signal)); }, { once: true });
      });
      for (const mod of this.#moduleTargets("timers/promises")) {
        if (mod.scheduler) this.#patch(mod.scheduler, "wait", wait);
      }
    }
  }
  #moduleTargets(name) {
    const m = name === "timers" ? timersDefault : timersPromisesDefault;
    return m && (typeof m === "object" || typeof m === "function") ? [m] : [];
  }
  #requireEnabled() {
    if (!this.#enabled) throw new ERR_INVALID_STATE("You should enable MockTimers first by calling the .enable function");
  }
  tick(ms = 1) {
    this.#requireEnabled();
    validateNumber(ms, "time", 0);
    const target = this.#now + ms;
    for (;;) {
      const live = this.#timers.filter((t) => t.active);
      live.sort((a, b) => a.at - b.at || a.id - b.id);
      const next = live[0];
      if (!next || next.at > target) break;
      this.#now = Math.max(this.#now, next.at);
      if (next.interval) next.at += next.interval;
      else this.#timers = this.#timers.filter((t) => t !== next);
      next.fn(...next.args);
    }
    this.#now = target;
  }
  runAll() {
    this.#requireEnabled();
    let guard = 0;
    for (;;) {
      const live = this.#timers.filter((t) => t.active);
      if (!live.length || guard++ > 100000) break;
      live.sort((a, b) => a.at - b.at || a.id - b.id);
      this.tick(Math.max(0, live[0].at - this.#now));
    }
  }
  setTime(ms) {
    this.#requireEnabled();
    validateNumber(ms, "time", 0);
    this.#now = ms;
  }
  reset() {
    if (!this.#enabled) return;
    for (const { obj, key, desc } of this.#saved.reverse()) {
      try {
        if (desc && "value" in desc) obj[key] = desc.value;
        else if (desc) Object.defineProperty(obj, key, desc);
        else delete obj[key];
      } catch {}
    }
    this.#saved = [];
    this.#enabled = false;
    this.#timers = [];
  }
  [Symbol.dispose]() { this.reset(); }
}

export class MockTracker {
  #mocks = [];
  #timers;
  get timers() {
    if (!this.#timers) this.#timers = new MockTimers();
    return this.#timers;
  }
  fn(original = noop, implementation = original, options = undefined) {
    if (original !== null && typeof original === "object") { options = original; original = noop; implementation = original; }
    else if (implementation !== null && typeof implementation === "object") { options = implementation; implementation = original; }
    validateFunction(original, "original");
    validateFunction(implementation, "implementation");
    if (options !== undefined) {
      validateObject(options, "options");
      if (options.times !== undefined) { validateUint32(options.times, "options.times", true); }
    }
    const m = makeMock(original, implementation, options, undefined);
    this.#mocks.push(m.mock);
    return m;
  }
  method(object, methodName, implementation = undefined, options = undefined) {
    validateObject(object, "object", 4 | 2);
    if (typeof methodName !== "string" && typeof methodName !== "symbol") throw new ERR_INVALID_ARG_TYPE("methodName", ["string", "symbol"], methodName);
    if (implementation !== null && typeof implementation === "object") { options = implementation; implementation = undefined; }
    options = options || {};
    validateObject(options, "options");
    const { getter = false, setter = false } = options;
    if (getter && setter) throw new ERR_INVALID_ARG_VALUE("options.setter", setter, "cannot be used with 'options.getter'");
    let descriptor;
    for (let o = object; o && !descriptor; o = Object.getPrototypeOf(o)) descriptor = Object.getOwnPropertyDescriptor(o, methodName);
    if (!descriptor) throw new ERR_INVALID_ARG_VALUE("methodName", methodName, "must be a method");
    const key = getter ? "get" : setter ? "set" : "value";
    const original = descriptor[key];
    if (typeof original !== "function") throw new ERR_INVALID_ARG_VALUE("methodName", original, "must be a method");
    if (implementation === undefined) implementation = original;
    else validateFunction(implementation, "implementation");
    const own = Object.getOwnPropertyDescriptor(object, methodName);
    const restore = () => {
      // Like Node, restoring leaves the original as an own property even
      // when it was inherited.
      Object.defineProperty(object, methodName, own || Object.assign({}, descriptor, { configurable: true }));
    };
    const m = makeMock(original, implementation, options, restore);
    const nd = Object.assign({}, descriptor);
    nd[key] = m;
    if (!own && !("configurable" in nd)) nd.configurable = true;
    Object.defineProperty(object, methodName, Object.assign(nd, { configurable: true }));
    this.#mocks.push(m.mock);
    return m;
  }
  getter(object, methodName, implementation = undefined, options = undefined) {
    if (implementation !== null && typeof implementation === "object") { options = implementation; implementation = undefined; }
    options = options || {};
    validateObject(options, "options");
    if (options.getter === false) throw new ERR_INVALID_ARG_VALUE("options.getter", false, "cannot be false");
    return this.method(object, methodName, implementation, Object.assign({}, options, { getter: true }));
  }
  setter(object, methodName, implementation = undefined, options = undefined) {
    if (implementation !== null && typeof implementation === "object") { options = implementation; implementation = undefined; }
    options = options || {};
    validateObject(options, "options");
    if (options.setter === false) throw new ERR_INVALID_ARG_VALUE("options.setter", false, "cannot be false");
    return this.method(object, methodName, implementation, Object.assign({}, options, { setter: true }));
  }
  property(object, propertyName, value) {
    validateObject(object, "object", 4 | 2);
    if (typeof propertyName !== "string" && typeof propertyName !== "symbol") throw new ERR_INVALID_ARG_TYPE("propertyName", ["string", "symbol"], propertyName);
    let descriptor = Object.getOwnPropertyDescriptor(object, propertyName);
    let inherited;
    for (let o = object; o && !inherited; o = Object.getPrototypeOf(o)) inherited = Object.getOwnPropertyDescriptor(o, propertyName);
    if (!inherited) throw new ERR_INVALID_ARG_VALUE("propertyName", propertyName, "is not a property");
    const initial = arguments.length > 2 ? value : object[propertyName];
    const ctx = new MockPropertyContext(object, propertyName, descriptor, initial);
    Object.defineProperty(object, propertyName, {
      configurable: true,
      enumerable: inherited.enumerable,
      get() { return ctx._get(); },
      set(v) { ctx._set(v); },
    });
    this.#mocks.push(ctx);
    return new Proxy(object, { get(t, p, r) { return p === "mock" ? ctx : Reflect.get(t, p, r); } });
  }
  module() {
    const err = new Error("mock.module() is not implemented in noderati");
    err.code = "ERR_NODERATI_NOT_IMPLEMENTED";
    throw err;
  }
  reset() {
    this.restoreAll();
    if (this.#timers) this.#timers.reset();
    this.#mocks = [];
  }
  restoreAll() {
    for (const m of this.#mocks) m.restore();
  }
}

export const mock = new MockTracker();
