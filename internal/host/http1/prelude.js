// noderati-internal:http1-prelude
//
// What Node's lib/_http_*.js, http.js, https.js and internal/http.js (the
// generated modules beside this file; see scripts/httpgen/build.py)
// require from Node's internals, plus internalBinding('http_parser'):
// HTTPParser, a JS face over our Go HTTP/1 parser (http1_parser.go), and
// ConnectionsList, the bookkeeping Node keeps in C++ for headersTimeout and
// requestTimeout. This file is our own code.
import * as __errors from "noderati-internal:errors";
import * as __validators from "noderati-internal:validators";
import { AsyncResource as __AsyncResource } from "async_hooks";
import __util from "util";
import __net from "net";
import { URL as __URL, urlToHttpOptions as __urlToHttpOptions } from "url";
import { Buffer } from "buffer";

const __go = globalThis.__noderatiHttp1Binding;

// ---- primordials -----------------------------------------------------
// Built per module from the names it destructures (the generator passes
// them): FooPrototypeBar is uncurried Foo.prototype.bar, FooBar is Foo.bar,
// SafeMap/SafeSet are Map/Set, a bare global name is the global.
const __uncurry = (fn) => (self, ...args) => Reflect.apply(fn, self, args);
const __globals = {
  Array, ArrayBuffer, BigInt, Boolean, Date, Error, Function, JSON, Map,
  Math, Number, Object, Promise, Proxy, RangeError, Reflect, RegExp, Set,
  String, Symbol, TypeError, Uint8Array, Uint32Array, WeakMap, WeakSet,
  WeakRef, FinalizationRegistry,
};
const __lcfirst = (s) => s.charAt(0).toLowerCase() + s.slice(1);
function __prim(name) {
  switch (name) {
    case "SafeMap": return Map;
    case "SafeSet": return Set;
    case "SafeWeakMap": return WeakMap;
    case "SafeWeakSet": return WeakSet;
    case "SafeWeakRef": return WeakRef;
    case "SafeFinalizationRegistry": return FinalizationRegistry;
    case "globalThis": return globalThis;
    case "decodeURIComponent": return decodeURIComponent;
    case "encodeURIComponent": return encodeURIComponent;
    case "SymbolAsyncDispose": return Symbol.asyncDispose;
    case "SymbolDispose": return Symbol.dispose;
    case "SymbolIterator": return Symbol.iterator;
    case "SymbolAsyncIterator": return Symbol.asyncIterator;
    case "SymbolFor": return Symbol.for;
    case "ArrayPrototypeSymbolIterator": return __uncurry(Array.prototype[Symbol.iterator]);
    case "PromisePrototypeThen": return __uncurry(Promise.prototype.then);
    case "SafePromiseAllReturnVoid": return (ps) => Promise.all(ps).then(() => {});
  }
  if (name in __globals) return __globals[name];
  for (const g of Object.keys(__globals).sort((a, b) => b.length - a.length)) {
    if (name.startsWith(g + "Prototype")) {
      const rest = name.slice(g.length + 9);
      const proto = __globals[g].prototype;
      if (rest.startsWith("Get") && !(__lcfirst(rest) in proto)) {
        const desc = Object.getOwnPropertyDescriptor(proto, __lcfirst(rest.slice(3)));
        if (desc && desc.get) return __uncurry(desc.get);
      }
      const fn = proto[__lcfirst(rest)];
      if (typeof fn === "function") return __uncurry(fn);
    } else if (name.startsWith(g) && name.length > g.length) {
      const v = __globals[g][__lcfirst(name.slice(g.length))];
      if (v !== undefined) return typeof v === "function" ? v.bind(__globals[g]) : v;
      const upper = name.slice(g.length).replace(/([a-z])([A-Z])/g, "$1_$2").toUpperCase();
      if (__globals[g][upper] !== undefined) return __globals[g][upper];
    }
  }
  throw new Error(`noderati http prelude: no primordial ${name}`);
}
export function makePrimordials(names) {
  const out = {};
  for (const n of names) out[n] = __prim(n);
  return out;
}

// ---- internal/errors -------------------------------------------------
const { codes, E, hideStackFrames } = __errors;
const __def = (code, msg, base = Error) => { if (!codes[code]) E(code, msg, base); };
__def("ERR_HTTP_BODY_NOT_ALLOWED", "Adding content for this request method or response status is not allowed.");
__def("ERR_HTTP_CONTENT_LENGTH_MISMATCH", "Response body's content-length of %s byte(s) does not match the content-length of %s byte(s) set in header");
__def("ERR_HTTP_REQUEST_TIMEOUT", "Request timeout");
__def("ERR_HTTP_SOCKET_ASSIGNED", "ServerResponse has an already assigned socket");
__def("ERR_HTTP_SOCKET_ENCODING", "Changing the socket encoding is not allowed per RFC7230 Section 3.");
__def("ERR_HTTP_TRAILER_INVALID", "Trailers are invalid with this transfer encoding");
__def("ERR_PROXY_INVALID_CONFIG", "%s");
__def("ERR_PROXY_TUNNEL", "%s");
__def("ERR_INVALID_URL", "Invalid URL", TypeError);
__def("ERR_CRYPTO_INVALID_STATE", "Invalid state for operation %s");

// Node's hideStackFrames() callers throw `new ERR_X.HideStackFramesError()`.
for (const key of Object.keys(codes)) {
  if (typeof codes[key] === "function" && codes[key].HideStackFramesError === undefined) {
    codes[key].HideStackFramesError = codes[key];
  }
}

class ConnResetException extends Error {
  constructor(msg) {
    super(msg);
    this.code = "ECONNRESET";
  }
  get ["constructor"]() {
    return Error;
  }
}

const internalErrors = { ...__errors, codes, ConnResetException };

// ---- internal/validators ---------------------------------------------
const __linkValueRegExp = /^(?:<[^>\r\n]*>)(?:\s*;\s*[^;"\s]+(?:=(")?[^;"\s]*\1)?)*$/;
function validateLinkHeaderFormat(value, name) {
  if (typeof value === "undefined" || !__linkValueRegExp.test(value)) {
    throw new codes.ERR_INVALID_ARG_VALUE(name, value,
      'must be an array or string of format "</styles.css>; rel=preload; as=style"');
  }
}
function validateLinkHeaderValue(hints) {
  if (typeof hints === "string") {
    validateLinkHeaderFormat(hints, "hints");
    return hints;
  } else if (Array.isArray(hints)) {
    const hintsLength = hints.length;
    let result = "";
    if (hintsLength === 0) return result;
    for (let i = 0; i < hintsLength; i++) {
      const link = hints[i];
      validateLinkHeaderFormat(link, "hints");
      result += link;
      if (i !== hintsLength - 1) result += ", ";
    }
    return result;
  }
  throw new codes.ERR_INVALID_ARG_VALUE("hints", hints,
    'must be an array or string of format "</styles.css>; rel=preload; as=style"');
}
const internalValidators = { ...__validators, validateLinkHeaderValue };

// ---- internal/util ---------------------------------------------------
const kEmptyObject = Object.freeze({ __proto__: null });
function once(callback, { preserveReturnValue = false } = kEmptyObject) {
  let called = false;
  let returnValue;
  return function(...args) {
    if (called) return returnValue;
    called = true;
    const result = Reflect.apply(callback, this, args);
    returnValue = preserveReturnValue ? result : undefined;
    return result;
  };
}
function getLazy(initializer) {
  let value;
  let initialized = false;
  return function() {
    if (!initialized) {
      value = initializer();
      initialized = true;
    }
    return value;
  };
}
function assignFunctionName(name, fn) {
  if (typeof name === "symbol") name = name.description ? `[${name.description}]` : "";
  Object.defineProperty(fn, "name", { value: name, configurable: true });
  return fn;
}
function assertCrypto() {}
const internalUtil = {
  kEmptyObject, once, getLazy, assignFunctionName, assertCrypto,
  promisify: __util.promisify,
  deprecate: __util.deprecate,
};

// ---- internal/util/debuglog -----------------------------------------
function debuglog(set, cb) {
  let real;
  const init = () => {
    if (real === undefined) {
      real = __util.debuglog(set);
      if (typeof cb === "function") cb(real);
    }
    return real;
  };
  const logger = (...args) => init()(...args);
  Object.defineProperty(logger, "enabled", { get() { return init().enabled; }, configurable: true });
  return logger;
}

// ---- internal/options ------------------------------------------------
function __optArgs() {
  const out = [];
  const env = typeof process.env.NODE_OPTIONS === "string" ? process.env.NODE_OPTIONS.split(/\s+/).filter(Boolean) : [];
  return out.concat(env, process.execArgv || []);
}
function getOptionValue(name) {
  const args = __optArgs();
  switch (name) {
    case "--insecure-http-parser":
    case "--use-env-proxy": {
      let v = false;
      for (const a of args) {
        if (a === name) v = true;
        else if (a === "--no-" + name.slice(2)) v = false;
      }
      return v;
    }
    case "--max-http-header-size": {
      let v = 16 * 1024;
      for (let i = 0; i < args.length; i++) {
        const a = args[i];
        if (a.startsWith(name + "=")) v = Number(a.slice(name.length + 1));
        else if (a === name && i + 1 < args.length) v = Number(args[++i]);
      }
      return v;
    }
    case "--network-family-autoselection":
      return !args.includes("--no-network-family-autoselection");
    case "--network-family-autoselection-attempt-timeout":
      return 250;
  }
  return undefined;
}

// ---- internal/async_hooks -------------------------------------------
const async_id_symbol = Symbol("async_id_symbol");
const owner_symbol = Symbol("owner_symbol");
let __asyncId = 1;
const internalAsyncHooks = {
  symbols: { async_id_symbol, owner_symbol, trigger_async_id_symbol: Symbol("trigger_async_id_symbol") },
  defaultTriggerAsyncIdScope(id, fn, ...args) { return Reflect.apply(fn, undefined, args); },
  getOrSetAsyncId(obj) {
    if (Object.hasOwn(obj, async_id_symbol)) return obj[async_id_symbol];
    return obj[async_id_symbol] = ++__asyncId;
  },
};

// ---- small internals -------------------------------------------------
function assert(value, message) {
  if (!value) {
    const err = new Error(message || "Assertion failed");
    err.code = "ERR_INTERNAL_ASSERTION";
    throw err;
  }
}
assert.fail = (message) => { assert(false, message); };

const TIMEOUT_MAX = 2 ** 31 - 1;
const internalTimers = {
  setUnrefTimeout(cb, after, ...args) {
    const t = setTimeout(cb, after, ...args);
    t?.unref?.();
    return t;
  },
  getTimerDuration(msecs, name) {
    __validators.validateNumber(msecs, name);
    if (msecs < 0 || !Number.isFinite(msecs)) {
      throw new codes.ERR_OUT_OF_RANGE(name, "a non-negative finite number", msecs);
    }
    if (msecs > TIMEOUT_MAX) {
      process.emitWarning(`${msecs} does not fit into a 32-bit signed integer.` +
        `\nTimer duration was truncated to ${TIMEOUT_MAX}.`, "TimeoutOverflowWarning");
      return TIMEOUT_MAX;
    }
    return msecs;
  },
};

function isURL(self) {
  return Boolean(self?.href && self.protocol && self.auth === undefined && self.path === undefined);
}
const internalURL = { URL: __URL, urlToHttpOptions: __urlToHttpOptions, isURL };

const internalNet = { isIP: __net.isIP, isIPv4: __net.isIPv4, isIPv6: __net.isIPv6 };

const internalPerf = {
  hasObserver() { return false; },
  startPerf() {},
  stopPerf() {},
};

class FreeList {
  constructor(name, max, ctor) {
    this.name = name;
    this.ctor = ctor;
    this.max = max;
    this.list = [];
  }
  hasItems() { return this.list.length > 0; }
  alloc() {
    return this.list.length > 0 ? this.list.pop() : Reflect.apply(this.ctor, this, arguments);
  }
  free(obj) {
    if (this.list.length < this.max) {
      this.list.push(obj);
      return true;
    }
    return false;
  }
}

const internalTypes = {
  isUint8Array: (v) => v instanceof Uint8Array,
};

const internalStreamsState = {
  getDefaultHighWaterMark(objectMode) { return objectMode ? 16 : 64 * 1024; },
};

const internalConstants = { CHAR_LOWERCASE_B: 98, CHAR_LOWERCASE_E: 101 };

const traceEvents = {
  getCategoryEnabledBuffer() { return new Uint8Array(1); },
  trace() {},
};

// ---- internalBinding('http_parser') -----------------------------------
const kOnMessageBegin = 0;
const kOnHeaders = 1;
const kOnHeadersComplete = 2;
const kOnBody = 3;
const kOnMessageComplete = 4;
const kOnExecute = 5;
const kOnTimeout = 6;

const kGo = Symbol("kGo");
const kBuf = Symbol("kBuf");
const kList = Symbol("kConnectionsList");
const kStart = Symbol("kLastMessageStart");
const kHeadersDone = Symbol("kHeadersCompleted");
const kUrlFlushed = Symbol("kUrlFlushed");
const kInit = Symbol("kInitTime");
const kPaused = Symbol("kPaused");
const kGen = Symbol("kGeneration");
const kHandle = Symbol("kConsumedHandle");
const kPrevOnread = Symbol("kPrevOnread");
const kConsuming = Symbol("kConsuming");
const kQueue = Symbol("kReadQueue");
const kReplay = Symbol("kReplayScheduled");

function __now() { return performance.now(); }

function __parseError(go, consumed) {
  const [code, reason] = go.error();
  const err = new Error("Parse Error: " + reason);
  err.bytesParsed = consumed;
  err.code = code;
  err.reason = reason;
  return err;
}

class HTTPParser {
  static REQUEST = 1;
  static RESPONSE = 2;
  static kOnMessageBegin = kOnMessageBegin;
  static kOnHeaders = kOnHeaders;
  static kOnHeadersComplete = kOnHeadersComplete;
  static kOnBody = kOnBody;
  static kOnMessageComplete = kOnMessageComplete;
  static kOnExecute = kOnExecute;
  static kOnTimeout = kOnTimeout;
  static kLenientNone = 0;
  static kLenientHeaders = 1 << 0;
  static kLenientChunkedLength = 1 << 1;
  static kLenientKeepAlive = 1 << 2;
  static kLenientTransferEncoding = 1 << 3;
  static kLenientVersion = 1 << 4;
  static kLenientDataAfterClose = 1 << 5;
  static kLenientOptionalLFAfterCR = 1 << 6;
  static kLenientOptionalCRLFAfterChunk = 1 << 7;
  static kLenientOptionalCRBeforeLF = 1 << 8;
  static kLenientSpacesAfterChunkSize = 1 << 9;
  static kLenientHeaderValueRelaxed = 1 << 10;
  static kLenientAll = (1 << 11) - 1;

  constructor() {
    this[kGo] = __go.newParser();
    this[kBuf] = null;
    this[kList] = null;
    this[kStart] = 0;
    this[kHeadersDone] = false;
    this[kUrlFlushed] = false;
    this[kInit] = 0;
    this[kPaused] = false;
    this[kQueue] = [];
    this[kReplay] = false;
  }

  initialize(type, resource, maxHeaderSize, lenient, connectionsList) {
    let max = maxHeaderSize | 0;
    if (max <= 0) max = getOptionValue("--max-http-header-size");
    this[kGo].init(type, max, lenient | 0);
    this[kGen] = (this[kGen] | 0) + 1;
    this[kHeadersDone] = false;
    this[kUrlFlushed] = false;
    this[kPaused] = false;
    this[kInit] = __now();
    if (this[kList]) this[kList].__pop(this);
    this[kList] = null;
    if (connectionsList instanceof ConnectionsList) {
      this[kList] = connectionsList;
      this[kStart] = __now();
      connectionsList.push(this);
      connectionsList.__pushActive(this);
    } else {
      this[kStart] = 0;
    }
  }

  execute(buf) {
    const go = this[kGo];
    const gen = this[kGen];
    const prevBuf = this[kBuf];
    this[kBuf] = buf;
    go.feed(buf);
    // A consumed parser runs from the handle's onread, outside any other
    // JS: like Node's MakeCallback, each parser callback is followed by
    // the nextTick and microtask queues.
    const ticks = this[kConsuming] === true;
    try {
      for (;;) {
        if (this[kPaused]) {
          const err = new Error("Parse Error: Paused");
          err.code = "HPE_PAUSED";
          err.reason = "Paused";
          err.bytesParsed = go.pos();
          return err;
        }
        const ev = go.next();
        switch (ev) {
          case 0: // need more
            return buf.length;
          case 1: // message begin
            this.__messageBegin();
            break;
          case 2: // header batch
            this.__flushHeaders();
            break;
          case 3: { // headers complete
            const ret = this.__headersComplete();
            if (this[kGen] === gen) go.afterHeaders(ret);
            break;
          }
          case 4: { // body
            const fn = this[kOnBody];
            if (typeof fn === "function") {
              fn.call(this, buf.subarray(go.bodyStart(), go.bodyEnd()));
            }
            break;
          }
          case 5: // message complete
            this.__messageComplete();
            break;
          case 6: // error
            return __parseError(go, go.pos());
          case 7: // stopped after an upgrade
            return go.pos();
        }
        // Node runs headers-complete and message-begin with
        // kSkipTaskQueues, the others through MakeCallback.
        if (ticks && ev !== 1 && ev !== 3) __go.processTicks();
        // A callback freed or re-initialized this parser: stop here.
        if (this[kGen] !== gen) return go.pos();
      }
    } finally {
      this[kBuf] = prevBuf;
    }
  }

  finish() {
    const go = this[kGo];
    const r = go.finish();
    if (r === 1) {
      this.__messageComplete();
      return undefined;
    }
    if (r === 2) return __parseError(go, 0);
    return undefined;
  }

  __messageBegin() {
    const list = this[kList];
    if (list) {
      list.__pop(this);
      list.__popActive(this);
    }
    this[kHeadersDone] = false;
    this[kUrlFlushed] = false;
    this[kStart] = __now();
    if (list) {
      list.push(this);
      list.__pushActive(this);
    }
    const fn = this[kOnMessageBegin];
    if (typeof fn === "function") fn.call(this);
  }

  __flushHeaders() {
    const go = this[kGo];
    const pairs = go.takePairs();
    const url = this[kUrlFlushed] ? "" : go.url();
    this[kUrlFlushed] = true;
    const fn = this[kOnHeaders];
    if (typeof fn === "function") fn.call(this, pairs, url);
  }

  __headersComplete() {
    const go = this[kGo];
    const [major, minor, method, status, statusMessage, upgrade, keepAlive, flushed] = go.head();
    this[kHeadersDone] = true;
    let headers, url;
    if (flushed) {
      this.__flushHeaders();
    } else {
      headers = go.takePairs();
      if (method >= 0) url = go.url();
    }
    const fn = this[kOnHeadersComplete];
    if (typeof fn !== "function") return 0;
    const isRequest = method >= 0;
    const ret = fn.call(this, major, minor, headers,
      isRequest ? method : undefined,
      url,
      isRequest ? undefined : status,
      isRequest ? undefined : statusMessage,
      upgrade, keepAlive);
    return typeof ret === "number" ? ret : (ret ? Number(ret) || 0 : 0);
  }

  __messageComplete() {
    const list = this[kList];
    if (list) {
      list.__pop(this);
      list.__popActive(this);
    }
    this[kStart] = 0;
    if (list) list.push(this);
    const go = this[kGo];
    // Trailers were flushed by the header-batch event before this.
    const fn = this[kOnMessageComplete];
    if (typeof fn === "function") fn.call(this);
  }

  close() {
    this.unconsume();
    if (this[kList]) this[kList].__pop(this);
    this[kList] = null;
    this[kGen] = (this[kGen] | 0) + 1;
  }
  free() {
    this.unconsume();
    this[kGen] = (this[kGen] | 0) + 1;
  }
  remove() {
    if (this[kList]) this[kList].__pop(this);
  }
  pause() { this[kPaused] = true; }
  resume() {
    this[kPaused] = false;
    if (this[kQueue].length > 0 && !this[kReplay]) {
      this[kReplay] = true;
      setImmediate(() => {
        this[kReplay] = false;
        while (!this[kPaused] && this[kHandle] && this[kQueue].length > 0) {
          const [buf, errInfo] = this[kQueue].shift();
          this.__onRead(this[kHandle], buf, errInfo);
        }
      });
    }
  }

  // consume(handle): read straight from a socket handle (Node's
  // Parser::OnStreamRead): data goes to execute() and then to
  // this[kOnExecute](ret); EOF and read errors still reach the socket.
  consume(handle) {
    if (!handle || this[kHandle] === handle) return;
    this.unconsume();
    const parser = this;
    this[kHandle] = handle;
    this[kPrevOnread] = handle.onread;
    this[kQueue] = [];
    handle.onread = function onParserRead(buf, errInfo) {
      // Chunks read before a readStop took effect wait for resume(), as
      // libuv would not have read them at all.
      if (parser[kPaused] || parser[kQueue].length > 0) {
        parser[kQueue].push([buf, errInfo]);
        return;
      }
      parser.__onRead(this, buf, errInfo);
    };
  }

  __onRead(handle, buf, errInfo) {
    if (!buf) return this[kPrevOnread].call(handle, buf, errInfo);
    if (buf.length === 0) return;
    this[kConsuming] = true;
    let ret;
    try {
      ret = this.execute(buf);
    } finally {
      this[kConsuming] = false;
    }
    const cb = this[kOnExecute];
    if (typeof cb !== "function") return;
    const saved = this[kBuf];
    this[kBuf] = buf;
    try {
      cb.call(this, ret);
    } finally {
      this[kBuf] = saved;
    }
    __go.processTicks();
  }

  unconsume() {
    const handle = this[kHandle];
    if (!handle) return;
    const prev = this[kPrevOnread];
    if (handle.onread !== undefined) handle.onread = prev;
    this[kHandle] = null;
    this[kPrevOnread] = null;
    // Chunks held back while paused belong to the socket now.
    const queued = this[kQueue];
    this[kQueue] = [];
    for (const [buf, errInfo] of queued) prev.call(handle, buf, errInfo);
  }
  getCurrentBuffer() {
    return this[kBuf] || Buffer.alloc(0);
  }
  duration() {
    return this[kInit] ? __now() - this[kInit] : 0;
  }
  headersCompleted() {
    return this[kHeadersDone];
  }
}

class ConnectionsList {
  constructor() {
    this.__all = new Set();
    this.__active = new Set();
  }
  push(parser) { this.__all.add(parser); }
  pop(parser) { this.__all.delete(parser); }
  __pop(parser) { this.__all.delete(parser); this.__active.delete(parser); }
  __pushActive(parser) { this.__active.add(parser); }
  __popActive(parser) { this.__active.delete(parser); }
  all() { return Array.from(this.__all); }
  idle() {
    const out = [];
    for (const p of this.__all) if (p[kStart] === 0) out.push(p);
    return out;
  }
  active() { return Array.from(this.__active); }
  expired(headersTimeout, requestTimeout) {
    const now = __now();
    const headersDeadline = headersTimeout > 0 ? now - headersTimeout : 0;
    const requestDeadline = requestTimeout > 0 ? now - requestTimeout : 0;
    if (headersDeadline <= 0 && requestDeadline <= 0) return [];
    const out = [];
    for (const p of Array.from(this.__active)) {
      const start = p[kStart];
      if ((!p[kHeadersDone] && headersTimeout > 0 && start < headersDeadline) ||
          (requestTimeout > 0 && start < requestDeadline)) {
        out.push(p);
        this.__active.delete(p);
      }
    }
    return out;
  }
}

const httpParserBinding = {
  methods: Array.from(__go.methods),
  allMethods: Array.from(__go.allMethods),
  HTTPParser,
  ConnectionsList,
};

export function internalBinding(name) {
  switch (name) {
    case "http_parser": return httpParserBinding;
    case "trace_events": return traceEvents;
  }
  throw new Error(`noderati http prelude: no internalBinding('${name}')`);
}

// ---- require() for the generated modules ------------------------------
const internals = {
  "internal/errors": internalErrors,
  "internal/validators": internalValidators,
  "internal/util": internalUtil,
  "internal/util/debuglog": { debuglog },
  "internal/util/types": internalTypes,
  "internal/options": { getOptionValue },
  "internal/async_hooks": internalAsyncHooks,
  "internal/assert": assert,
  "internal/timers": internalTimers,
  "internal/url": internalURL,
  "internal/net": internalNet,
  "internal/perf/observe": internalPerf,
  "internal/freelist": FreeList,
  "internal/streams/state": internalStreamsState,
  "internal/abort_controller": { AbortController: globalThis.AbortController },
  "internal/constants": internalConstants,
  "internal/deps/undici/undici": {
    get WebSocket() { return globalThis.WebSocket; },
    get CloseEvent() { return globalThis.CloseEvent; },
    get MessageEvent() { return globalThis.MessageEvent; },
  },
};

// makeRequire(table): table maps public module names to thunks returning
// the imported module (default export); internal/* come from above.
export function makeRequire(table) {
  return function require(name) {
    if (Object.hasOwn(internals, name)) return internals[name];
    if (Object.hasOwn(table, name)) return table[name]();
    throw new Error(`noderati http prelude: cannot require('${name}')`);
  };
}
