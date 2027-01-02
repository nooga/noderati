package host

const eventsShim = `import { AsyncResource } from "node:async_hooks";
import { validateFunction, validateNumber } from "noderati-internal:validators";
import { codes as __codes } from "noderati-internal:errors";

const kCapture = Symbol("kCapture");
const kRejection = Symbol.for("nodejs.rejection");
const errorMonitor = Symbol("events.errorMonitor");

// receivedOf is the " Received ..." tail of Node's ERR_INVALID_ARG_TYPE.
function receivedOf(value) {
  if (value == null) return " Received " + value;
  if (typeof value === "function") return " Received function " + value.name;
  if (typeof value === "object") {
    const ctor = value.constructor;
    if (ctor && ctor.name) return " Received an instance of " + ctor.name;
    return " Received " + String(value);
  }
  let shown = typeof value === "string" ? value : typeof value === "bigint" ? value + "n" : String(value);
  if (shown.length > 28) shown = shown.slice(0, 25) + "...";
  if (typeof value === "string") shown = "'" + shown + "'";
  return " Received type " + typeof value + " (" + shown + ")";
}

// The names with a listener. A stream creates its usual keys up front, as
// Node's does, so that eventNames() lists them in a fixed order.
function eventKeys(events) {
  return Reflect.ownKeys(events).filter((key) => events[key] !== undefined);
}

// Set on a stream whose keys were created up front: a removed event's key
// stays, so that it is listed in the same place when listened for again.
const kShapeMode = Symbol.for("noderati.events.shapeMode");

// _eventsCount is kept, not recounted: every change to the listeners passes
// here. An emitter whose _events came without one counts NaN, as in Node,
// and so never throws the object away.
function dropEvent(target, event) {
  if (--target._eventsCount === 0) {
    target._events = Object.create(null);
    target[kShapeMode] = false;
  } else if (target[kShapeMode]) {
    target._events[event] = undefined;
  } else {
    delete target._events[event];
  }
}

function _addListener(target, event, listener, prepend) {
  validateFunction(listener, "listener");
  if (!target._events) {
    target._events = Object.create(null);
    target._eventsCount = 0;
  }
  if (target._events.newListener) target.emit("newListener", event, listener.listener ? listener.listener : listener);
  if (!target._events[event]) {
    target._events[event] = [];
    target._eventsCount++;
  }
  const existing = target._events[event];
  if (prepend) existing.unshift(listener);
  else existing.push(listener);
  // As Node's _addListener: warn once per event when the listener count
  // passes the emitter's limit.
  const m = typeof target._maxListeners === "number" ? target._maxListeners : defaultMaxListeners;
  if (m > 0 && existing.length > m && !existing.warned) {
    existing.warned = true;
    const ctor = target && target.constructor;
    const shown = Object.getPrototypeOf(target) === null ? "[Object: null prototype]" : "[" + ((ctor && ctor.name) || "Object") + "]";
    const w = new Error("Possible EventEmitter memory leak detected. " + existing.length + " " + String(event) +
      " listeners added to " + shown + ". MaxListeners is " + m + ". Use emitter.setMaxListeners() to increase limit");
    w.name = "MaxListenersExceededWarning";
    w.emitter = target;
    w.type = event;
    w.count = existing.length;
    globalThis.process?.emitWarning?.(w);
  }
  return target;
}
// The wrapper keeps the original as .listener so removeListener(event,
// original) and listeners() can still find it, and unregisters itself
// before running, exactly like real Node's own _onceWrap.
function _onceWrap(target, event, listener) {
  let fired = false;
  function wrapper(...args) {
    if (fired) return;
    fired = true;
    target.removeListener(event, wrapper);
    return listener.apply(target, args);
  }
  wrapper.listener = listener;
  return wrapper;
}

// Node's EventEmitter is a plain function, so pre-class code can call
// EventEmitter.call(this) (ioredis, and much of npm, does). The methods
// are written as a class body for brevity and moved onto its prototype.
function EventEmitter(opts) {
  EventEmitter.init.call(this, opts);
}
class EventEmitterMethods {
  on(event, listener) {
    // Every method below re-checks 'this._events' itself rather than
    // trusting the constructor already ran - found via real, unmodified
    // express: createApplication() builds 'app' as a plain function and
    // does 'mixin(app, EventEmitter.prototype, false)' (merge-descriptors,
    // copying just the *methods* onto it) instead of ever constructing a
    // real EventEmitter instance, a real and common pattern for "give this
    // arbitrary object emitter behavior" that real Node's own EventEmitter
    // methods are themselves written to tolerate (each one lazily
    // initializes '_events' internally rather than assuming a constructor
    // already ran) - this shim's own methods didn't, so 'app.on(\"mount\",
    // ...)' inside express's defaultConfiguration() threw immediately
    // trying to read a property off 'this._events' while it was still
    // undefined.
    return _addListener(this, event, listener, false);
  }
  prependListener(event, listener) {
    return _addListener(this, event, listener, true);
  }
  // Routed through this.on/this.prependListener (not _addListener) as in
  // real Node, so subclass overrides such as Readable's 'data' handling
  // see once-listeners too.
  once(event, listener) {
    validateFunction(listener, "listener");
    return this.on(event, _onceWrap(this, event, listener));
  }
  prependOnceListener(event, listener) {
    validateFunction(listener, "listener");
    return this.prependListener(event, _onceWrap(this, event, listener));
  }
  removeListener(event, listener) {
    validateFunction(listener, "listener");
    if (!this._events) return this;
    const list = this._events[event];
    if (!list) return this;
    for (let i = list.length - 1; i >= 0; i--) {
      if (list[i] === listener || list[i].listener === listener) {
        const removed = list[i];
        list.splice(i, 1);
        if (list.length === 0) dropEvent(this, event);
        if (this._events.removeListener) this.emit("removeListener", event, removed.listener || removed);
        break;
      }
    }
    return this;
  }
  removeAllListeners(event) {
    if (!this._events) return this;
    if (!this._events.removeListener) {
      // Unlike removeListener, this forgets the name's place.
      this[kShapeMode] = false;
      if (event === undefined) {
        this._events = Object.create(null);
        this._eventsCount = 0;
      } else if (this._events[event] !== undefined) {
        dropEvent(this, event);
      }
      return this;
    }
    if (event === undefined) {
      for (const key of Reflect.ownKeys(this._events)) {
        if (key !== "removeListener") this.removeAllListeners(key);
      }
      this.removeAllListeners("removeListener");
      this._events = Object.create(null);
      this._eventsCount = 0;
      this[kShapeMode] = false;
      return this;
    }
    const list = this._events[event];
    if (list) {
      for (let i = list.length - 1; i >= 0; i--) this.removeListener(event, list[i]);
    }
    return this;
  }
  listeners(event) {
    const list = this._events && this._events[event];
    return list ? list.map((l) => l.listener || l) : [];
  }
  rawListeners(event) {
    const list = this._events && this._events[event];
    return list ? list.slice() : [];
  }
  eventNames() {
    return this._events ? eventKeys(this._events) : [];
  }
  // Missing entirely - found adding stream.go's own legacy Stream.pipe()
  // (needed to check for an attached 'error' listener before deciding
  // whether an unhandled pipe error should throw, exactly like real
  // Node's own lib/internal/streams/legacy.js does).
  listenerCount(event) {
    if (!this._events) return 0;
    const list = this._events[event];
    return list ? list.length : 0;
  }
  // "error" is special-cased per real Node's own EventEmitter contract:
  // emitting it with no listener registered throws (the error itself,
  // if that's what was passed) instead of silently doing nothing like
  // every other event name - found missing chasing real tinypool's own
  // worker-pool setup under noderati: worker/fork creation failures
  // (both worker_threads.Worker and child_process.fork are still
  // unimplemented here) get reported via this.emit('error', err)
  // internally, and with no listener yet attached at that exact
  // moment, this used to just return false and vanish - not a thrown,
  // visible crash the way real Node's own "Unhandled 'error' event"
  // behavior would surface it, but a promise nothing will ever settle,
  // silently hanging forever instead. The same root shape as the
  // emitOnObject fix (round 135) for a different EventEmitter
  // implementation (the Go-native one backing streams/child_process/
  // http, not this JS-shim one instantiated by real user code that
  // extends EventEmitter directly) - worth having in both.
  emit(event, ...args) {
    if (event === "error" && this._events && this._events[errorMonitor]) this.emit(errorMonitor, ...args);
    const list = this._events && this._events[event];
    if (!list || list.length === 0) {
      if (event === "error") {
        const er = args[0];
        if (er instanceof Error) throw er;
        const err = new Error("Unhandled error." + (er !== undefined ? " (" + er + ")" : ""));
        err.context = er;
        throw err;
      }
      return false;
    }
    for (const fn of list.slice()) {
      const result = fn.call(this, ...args);
      // captureRejections: a rejected promise returned by a listener is
      // routed to this[Symbol.for("nodejs.rejection")] or 'error'.
      if (result !== undefined && result !== null && this[kCapture] && typeof result.then === "function") {
        result.then(undefined, (err) => process.nextTick(emitUnhandledRejectionOrErr, this, err, event, args));
      }
    }
    return true;
  }
  // setMaxListeners/getMaxListeners INSTANCE methods were missing
  // entirely - a different API from the *static* events.setMaxListeners/
  // getMaxListeners this file already implements below (this file's own
  // pre-existing doc comment on those covers only the newer, Node 15+
  // static module-level form: 'events.setMaxListeners(n, ...emitters)').
  // Real Node's EventEmitter has always had these as plain instance
  // methods too (emitter.setMaxListeners(n)/emitter.getMaxListeners()),
  // predating the static form by years and far more commonly used in
  // practice. Found this round (docs/real-node-plan.md): real,
  // unmodified 'merge-stream' (a real, direct dependency of
  // 'jest-worker', itself used by 'terser-webpack-plugin' for its
  // worker-pool minification) does 'output.setMaxListeners(0)'
  // unconditionally on a real 'stream.PassThrough' instance -
  // PassThrough extends Transform extends this same EventEmitter
  // (stream.go), so the missing instance method broke real webpack's
  // own default production-mode minification step. Mirrors the static
  // form's own semantics (an explicit, non-negative limit; 0 means
  // unlimited) but scoped to 'this' alone, and returns 'this' to match
  // real Node's chainable API ('output.setMaxListeners(0)' is used
  // standalone here, but real code elsewhere chains off the return
  // value too).
  setMaxListeners(n) {
    validateNumber(n, "setMaxListeners", 0);
    this._maxListeners = n;
    return this;
  }
  getMaxListeners() {
    return typeof this._maxListeners === "number" ? this._maxListeners : defaultMaxListeners;
  }
}
// Real Node's require("node:events")/require("events") returns the
// EventEmitter class itself, not a namespace object wrapping it (also
// true of the default import - EventEmitter.EventEmitter === EventEmitter
// in real Node, a self-reference kept here for the same reason). Found
// the hard way while probing real undici (round 69, docs/real-node-plan.md):
// undici's dispatcher.js does 'const EventEmitter = require("node:events")'
// then 'class Dispatcher extends EventEmitter' - with the previous
// { EventEmitter } wrapper object as the default export, cjs.go's
// requireNative handed that whole plain object back as EventEmitter, and
// 'extends' a non-constructor object throws "Class extends value object
// is not a constructor or null" - a real, encountered failure, not a
// hypothetical one.
// Aliases are the same function objects, as in Node: a subclass that
// overrides off() and calls super.off() must reach removeListener's body
// directly, not re-dispatch through this.removeListener (minipass does
// exactly that, and a forwarding off() recursed forever).
EventEmitter.prototype = EventEmitterMethods.prototype;
Object.defineProperty(EventEmitter.prototype, "constructor", {
  value: EventEmitter, writable: true, enumerable: false, configurable: true,
});
EventEmitter.prototype.addListener = EventEmitter.prototype.on;
EventEmitter.prototype.off = EventEmitter.prototype.removeListener;
EventEmitter.EventEmitter = EventEmitter;
// Node assigns these to the prototype, so they are enumerable own
// properties in this order (for-in over an emitter lists them, and
// mixins that copy enumerable keys rely on it).
{
  const proto = EventEmitter.prototype;
  const methods = {};
  for (const k of ["setMaxListeners", "getMaxListeners", "emit", "addListener", "on", "prependListener", "once",
    "prependOnceListener", "removeListener", "off", "removeAllListeners", "listeners", "rawListeners", "listenerCount",
    "eventNames"]) {
    methods[k] = proto[k];
    delete proto[k];
  }
  proto._events = undefined;
  proto._eventsCount = 0;
  proto._maxListeners = undefined;
  Object.assign(proto, methods);
}

// getMaxListeners/setMaxListeners/defaultMaxListeners were missing
// entirely - found while probing real undici (round 74,
// docs/real-node-plan.md): its own lib/web/fetch/request.js calls
// getMaxListeners(new AbortController().signal) at module load time
// (guarded by its own try/catch, so this wasn't the thing blocking
// fetch(), but a real, separate gap encountered along the way). Real
// Node's getMaxListeners/setMaxListeners work on *any* object with an
// EventEmitter-like _maxListeners slot, not just instances of this
// class - an AbortSignal is a real example, confirmed directly by
// this exact real call site - so these check for the slot generically
// rather than requiring instanceof EventEmitter.
let defaultMaxListeners = 10;
function getMaxListeners(emitter) {
  return (emitter && typeof emitter._maxListeners === "number") ? emitter._maxListeners : defaultMaxListeners;
}
function setMaxListeners(n = defaultMaxListeners, ...emitters) {
  validateNumber(n, "setMaxListeners", 0);
  if (emitters.length === 0) {
    defaultMaxListeners = n;
    return;
  }
  for (const e of emitters) {
    // EventTarget-like: noderati's AbortSignal has addEventListener but
    // no dispatchEvent, and is not an instanceof EventTarget.
    if (e && typeof e.addEventListener === "function" && typeof e.setMaxListeners !== "function") {
      e._maxListeners = n;
    } else if (e && typeof e.setMaxListeners === "function") {
      e.setMaxListeners(n);
    } else {
      throw new __codes.ERR_INVALID_ARG_TYPE("eventTargets", ["EventEmitter", "EventTarget"], e);
    }
  }
}
// Attached directly onto the class/function itself (not a separate
// wrapper default export) - real Node's own events module default
// export genuinely is the EventEmitter function with these as its own
// static properties, and cjs.go's requireNative hands the "default"
// export straight back as require()'s result, so a bare
// 'const EventEmitter = require("node:events")' (real undici's own
// dispatcher.js, round 69) must keep working unchanged alongside
// 'const { getMaxListeners } = require("node:events")' (real undici's
// request.js, round 74) - both real call shapes, confirmed directly.
EventEmitter.getMaxListeners = getMaxListeners;
EventEmitter.setMaxListeners = setMaxListeners;
Object.defineProperty(EventEmitter, "defaultMaxListeners", {
  enumerable: true,
  get() { return defaultMaxListeners; },
  set(arg) {
    if (typeof arg !== "number") {
      const err = new TypeError('The "defaultMaxListeners" argument must be of type number.' + receivedOf(arg));
      err.code = "ERR_INVALID_ARG_TYPE";
      throw err;
    }
    if (arg < 0 || Number.isNaN(arg)) {
      const err = new RangeError('The value of "defaultMaxListeners" is out of range. It must be >= 0. Received ' + String(arg));
      err.code = "ERR_OUT_OF_RANGE";
      throw err;
    }
    defaultMaxListeners = arg;
  },
});

// addAbortListener was missing entirely - found while re-probing real
// undici after paserati#302 was fixed (round 75, docs/real-node-plan.md):
// with the accessor-destroying bug gone, a real fetch() call now gets
// all the way into undici's own lib/core/util.js, which does
// 'const { addAbortListener: addAbortListenerNative } =
// require("node:events")' at module load time and calls it
// unconditionally (no try/catch) the moment any request carries a
// signal - a real, unavoidable call site, not a hypothetical one. Real
// Node's own implementation (lib/events.js): if the signal is already
// aborted, queues the listener as a microtask instead of calling it
// synchronously (spec requires abort listeners never run
// synchronously with the call that set .aborted); otherwise it's a
// real signal.addEventListener('abort', ..., {once:true}) - both
// AbortController/AbortSignal are real paserati builtins (a real
// EventTarget), not anything faked here. The return value matters:
// undici does 'addAbortListenerNative(signal, listener)[Symbol.dispose]'
// (grabbing the disposer function, not calling it yet), so the returned
// object must carry a real, callable Symbol.dispose property - Symbol.dispose
// is itself a real well-known symbol in paserati (confirmed directly),
// so this needs no faking either.
function addAbortListener(signal, listener) {
  let removeEventListener;
  if (signal && signal.aborted) {
    queueMicrotask(() => listener());
  } else {
    signal.addEventListener("abort", listener, { once: true });
    removeEventListener = () => { signal.removeEventListener("abort", listener); };
  }
  return { [Symbol.dispose]() { if (removeEventListener) removeEventListener(); } };
}
EventEmitter.addAbortListener = addAbortListener;

// The rest of lib/events.js's module surface, following Node's own
// implementation: init (what the constructor runs), captureRejections,
// errorMonitor, the static listenerCount/getEventListeners, and the
// promise/async-iterator helpers once() and on().
EventEmitter.init = function init(opts) {
  if (this._events === undefined || this._events === Object.getPrototypeOf(this)._events) {
    this._events = Object.create(null);
    this._eventsCount = 0;
  }
  this._maxListeners = this._maxListeners || undefined;
  if (opts && opts.captureRejections !== undefined) {
    if (typeof opts.captureRejections !== "boolean") {
      throw invalidArgType("options.captureRejections", "boolean", opts.captureRejections);
    }
    this[kCapture] = opts.captureRejections;
  } else if (EventEmitter.prototype[kCapture]) {
    this[kCapture] = true;
  }
};
EventEmitter.prototype[kCapture] = false;
Object.defineProperty(EventEmitter, "captureRejections", {
  get() { return EventEmitter.prototype[kCapture]; },
  set(value) {
    if (typeof value !== "boolean") throw invalidArgType("EventEmitter.captureRejections", "boolean", value);
    EventEmitter.prototype[kCapture] = value;
  },
  enumerable: true,
});
EventEmitter.captureRejectionSymbol = kRejection;
EventEmitter.errorMonitor = errorMonitor;
EventEmitter.usingDomains = false;

function emitUnhandledRejectionOrErr(ee, err, type, args) {
  if (typeof ee[kRejection] === "function") {
    ee[kRejection](err, type, ...args);
    return;
  }
  const prev = ee[kCapture];
  try {
    ee[kCapture] = false;
    ee.emit("error", err);
  } finally {
    ee[kCapture] = prev;
  }
}

function invalidArgType(name, expected, actual) {
  let received;
  if (actual == null) received = " Received " + actual;
  else if (typeof actual === "function") received = " Received function " + (actual.name || "<anonymous>");
  else if (typeof actual === "object") received = " Received an instance of " + ((actual.constructor && actual.constructor.name) || "Object");
  else received = " Received type " + typeof actual + " (" + (typeof actual === "string" ? "'" + actual + "'" : String(actual)) + ")";
  const err = new TypeError('The "' + name + '" property must be of type ' + expected + "." + received);
  err.code = "ERR_INVALID_ARG_TYPE";
  return err;
}

function abortError(signal) {
  const err = new Error("The operation was aborted", signal ? { cause: signal.reason } : undefined);
  err.name = "AbortError";
  err.code = "ABORT_ERR";
  return err;
}

function listenerCount(emitter, type) {
  if (typeof emitter.listenerCount === "function") return emitter.listenerCount(type);
  if (typeof emitter.addEventListener === "function") return getEventListeners(emitter, type).length;
  return EventEmitter.prototype.listenerCount.call(emitter, type);
}
EventEmitter.listenerCount = listenerCount;

function getEventListeners(emitterOrTarget, type) {
  if (emitterOrTarget && typeof emitterOrTarget.listeners === "function") return emitterOrTarget.listeners(type);
  if (emitterOrTarget && typeof emitterOrTarget.addEventListener === "function") {
    // An AbortSignal (abort_global.go).
    if (typeof emitterOrTarget.__noderatiAbortListeners !== "function" || type !== "abort") return [];
    return emitterOrTarget.__noderatiAbortListeners();
  }
  throw invalidArgType("emitter", "EventEmitter or EventTarget", emitterOrTarget);
}

function agnosticAdd(emitter, name, listener, once) {
  if (typeof emitter.on === "function") {
    if (once) emitter.once(name, listener);
    else emitter.on(name, listener);
  } else if (typeof emitter.addEventListener === "function") {
    emitter.addEventListener(name, listener, { once });
  } else {
    throw invalidArgType("emitter", "EventEmitter", emitter);
  }
}
function agnosticRemove(emitter, name, listener) {
  if (typeof emitter.removeListener === "function") emitter.removeListener(name, listener);
  else if (typeof emitter.removeEventListener === "function") emitter.removeEventListener(name, listener);
}

async function once(emitter, name, options = {}) {
  const signal = options ? options.signal : undefined;
  if (signal && signal.aborted) throw abortError(signal);
  return new Promise((resolve, reject) => {
    const errorListener = (err) => {
      emitter.removeListener(name, resolver);
      if (signal) agnosticRemove(signal, "abort", abortListener);
      reject(err);
    };
    const resolver = (...args) => {
      if (typeof emitter.removeListener === "function") emitter.removeListener("error", errorListener);
      if (signal) agnosticRemove(signal, "abort", abortListener);
      resolve(args);
    };
    agnosticAdd(emitter, name, resolver, true);
    if (name !== "error" && typeof emitter.once === "function") emitter.once("error", errorListener);
    function abortListener() {
      agnosticRemove(emitter, name, resolver);
      agnosticRemove(emitter, "error", errorListener);
      reject(abortError(signal));
    }
    if (signal) agnosticAdd(signal, "abort", abortListener, true);
  });
}

const AsyncIteratorPrototype = Object.getPrototypeOf(Object.getPrototypeOf(async function* () {}).prototype);

function on(emitter, event, options = {}) {
  const signal = options ? options.signal : undefined;
  if (signal && signal.aborted) throw abortError(signal);
  const closeEvents = (options && options.close) || [];
  const unconsumedEvents = [];
  const unconsumedPromises = [];
  let error = null;
  let finished = false;

  const iterator = Object.setPrototypeOf({
    next() {
      if (unconsumedEvents.length > 0) return Promise.resolve({ value: unconsumedEvents.shift(), done: false });
      if (error) {
        const p = Promise.reject(error);
        error = null;
        return p;
      }
      if (finished) return closeHandler();
      return new Promise((resolve, reject) => unconsumedPromises.push({ resolve, reject }));
    },
    return() {
      return closeHandler();
    },
    throw(err) {
      if (!(err instanceof Error)) throw invalidArgType("EventEmitter.AsyncIterator", "Error", err);
      errorHandler(err);
    },
    [Symbol.asyncIterator]() {
      return this;
    },
  }, AsyncIteratorPrototype);

  agnosticAdd(emitter, event, eventHandler, false);
  if (event !== "error" && typeof emitter.on === "function") emitter.on("error", errorHandler);
  for (const name of closeEvents) agnosticAdd(emitter, name, closeHandler, false);
  const abortListener = () => errorHandler(abortError(signal));
  if (signal) agnosticAdd(signal, "abort", abortListener, true);
  return iterator;

  function removeAll() {
    agnosticRemove(emitter, event, eventHandler);
    agnosticRemove(emitter, "error", errorHandler);
    for (const name of closeEvents) agnosticRemove(emitter, name, closeHandler);
    if (signal) agnosticRemove(signal, "abort", abortListener);
  }
  function eventHandler(...args) {
    if (unconsumedPromises.length > 0) unconsumedPromises.shift().resolve({ value: args, done: false });
    else unconsumedEvents.push(args);
  }
  function errorHandler(err) {
    if (unconsumedPromises.length === 0) error = err;
    else unconsumedPromises.shift().reject(err);
    closeHandler();
  }
  function closeHandler() {
    removeAll();
    finished = true;
    const done = { value: undefined, done: true };
    while (unconsumedPromises.length > 0) unconsumedPromises.shift().resolve(done);
    return Promise.resolve(done);
  }
}
EventEmitter.once = once;
EventEmitter.on = on;
EventEmitter.getEventListeners = getEventListeners;

// EventEmitterAsyncResource was entirely missing - found chasing real
// tinypool (vitest's own real worker-pool dependency, its actual
// process/worker orchestration - exactly what made this a worthwhile
// probe target) under noderati: real, unmodified
// tinypool/dist/index.js does 'class ... extends EventEmitterAsyncResource'
// (via 'import { EventEmitterAsyncResource } from "node:events"') at
// module scope. Real Node's own version binds an AsyncResource to an
// EventEmitter so emitted events run within its own async execution
// context (for async_hooks tracing) - implemented here by delegating
// to the real AsyncResource this module already imports, rather than
// reimplementing async-context tracking from scratch.
const kAsyncResource = Symbol("kAsyncResource");
const kEventEmitter = Symbol("kEventEmitter");
class EventEmitterReferencingAsyncResource extends AsyncResource {
  constructor(ee, type, options) {
    super(type, options);
    this[kEventEmitter] = ee;
  }
  get eventEmitter() {
    return this[kEventEmitter];
  }
}
class EventEmitterAsyncResource extends EventEmitter {
  constructor(options) {
    let name = "EventEmitterAsyncResource";
    let asyncResourceOptions;
    let emitterOptions;
    if (typeof options === "string") {
      name = options;
    } else if (options && typeof options === "object") {
      const { name: optName, ...rest } = options;
      if (optName) name = optName;
      asyncResourceOptions = rest;
      emitterOptions = rest;
    }
    super(emitterOptions);
    Object.defineProperty(this, kAsyncResource, { value: new EventEmitterReferencingAsyncResource(this, name, asyncResourceOptions) });
  }
  get asyncResource() {
    return this[kAsyncResource];
  }
  emit(...args) {
    return this.asyncResource.runInAsyncScope(() => super.emit(...args), this);
  }
  emitDestroy() {
    this.asyncResource.emitDestroy();
  }
  get asyncId() {
    return this.asyncResource.asyncId();
  }
  get triggerAsyncId() {
    return this.asyncResource.triggerAsyncId();
  }
}

EventEmitter.EventEmitterAsyncResource = EventEmitterAsyncResource;
const captureRejectionSymbol = kRejection;
const usingDomains = false;
const init = EventEmitter.init;
const kMaxEventTargetListeners = Symbol("events.maxEventTargetListeners");
const kMaxEventTargetListenersWarned = Symbol("events.maxEventTargetListenersWarned");
Object.defineProperties(EventEmitter, {
  kMaxEventTargetListeners: { value: kMaxEventTargetListeners, enumerable: false, configurable: false, writable: false },
  kMaxEventTargetListenersWarned: { value: kMaxEventTargetListenersWarned, enumerable: false, configurable: false, writable: false },
});
export { kMaxEventTargetListeners, kMaxEventTargetListenersWarned, EventEmitter, EventEmitterAsyncResource, getMaxListeners, setMaxListeners, defaultMaxListeners, addAbortListener,
  once, on, errorMonitor, captureRejectionSymbol, getEventListeners, listenerCount, usingDomains, init };
export default EventEmitter;
`

func declareEvents() {
	registerJSShim("events", eventsShim)
}
