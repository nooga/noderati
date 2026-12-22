// MessagePort, MessageChannel, BroadcastChannel and the functions of
// node:worker_threads around them. The native half (message_port.go) moves
// the messages; this one has the classes and their events.
import { codes, makeCodedError } from "noderati-internal:errors";

const { ERR_INVALID_ARG_TYPE, ERR_INVALID_THIS, ERR_MISSING_ARGS } = codes;

const native = globalThis.__noderatiMessaging;
const kInspect = Symbol.for("nodejs.util.inspect.custom");

function codedTypeError(code, message) {
  const err = new TypeError(message);
  err.code = code;
  return err;
}

// --- NodeEventTarget ---
// An EventTarget with EventEmitter's methods: listeners added with on() get
// the value itself, those added with addEventListener() an Event.

const kListeners = Symbol("kEvents");
const kMaxListeners = Symbol("events.maxEventTargetListeners");
const kHandlers = Symbol("kHandlers");
const kPorts = Symbol("nodejs.internal.kCurrentlyReceivingPorts");
const kLastListener = Symbol("kLastListener");

function hide(obj, key, value) {
  Object.defineProperty(obj, key, { value, writable: true, configurable: true, enumerable: false });
}

function initNodeEventTarget(target) {
  hide(target, kListeners, new Map());
  hide(target, kHandlers, new Map());
  hide(target, kMaxListeners, 10);
}

function reportError(err) {
  process.nextTick(() => { throw err; });
}

function NodeEventTarget() { initNodeEventTarget(this); }

// Not a class of its own: EventTarget's constructor must not run, it gives
// each object its own methods.
class NodeEventTargetMethods extends EventTarget {
  addEventListener(type, listener, options) {
    if (arguments.length < 2) throw new ERR_MISSING_ARGS("type", "listener");
    if (listener == null) return;
    if (typeof listener !== "function" && typeof listener !== "object") {
      throw new ERR_INVALID_ARG_TYPE("listener", "EventListener", listener);
    }
    const { once = false, capture = false, signal } = typeof options === "object" && options !== null ? options : { capture: !!options };
    if (signal !== undefined) {
      if (signal.aborted) return;
      signal.addEventListener("abort", () => this.removeEventListener(type, listener, options), { once: true });
    }
    add(this, `${type}`, { listener, once: !!once, capture: !!capture, node: false });
  }
  removeEventListener(type, listener, options) {
    const capture = !!(typeof options === "object" && options !== null ? options.capture : options);
    remove(this, `${type}`, (entry) => entry.listener === listener && entry.capture === capture);
  }
  dispatchEvent(event) {
    if (!(event instanceof Event)) throw new ERR_INVALID_ARG_TYPE("event", "Event", event);
    dispatch(this, event.type, event, event);
    return !(event.cancelable && event.defaultPrevented);
  }
  setMaxListeners(n) { this[kMaxListeners] = n; }
  getMaxListeners() { return this[kMaxListeners]; }
  eventNames() { return [...this[kListeners].keys()]; }
  listenerCount(type) { return this[kListeners].get(`${type}`)?.length ?? 0; }
  off(type, listener, options) {
    this.removeEventListener(type, listener, options);
    return this;
  }
  removeListener(type, listener, options) {
    this.removeEventListener(type, listener, options);
    return this;
  }
  on(type, listener) {
    add(this, `${type}`, { listener, once: false, capture: false, node: true });
    return this;
  }
  addListener(type, listener) { return this.on(type, listener); }
  emit(type, arg) {
    if (arguments.length === 0) throw new ERR_MISSING_ARGS("type");
    const had = this.listenerCount(type) > 0;
    dispatch(this, `${type}`, arg);
    return had;
  }
  once(type, listener) {
    add(this, `${type}`, { listener, once: true, capture: false, node: true });
    return this;
  }
  removeAllListeners(type) {
    for (const name of type === undefined ? this.eventNames() : [`${type}`]) remove(this, name, () => true);
    return this;
  }
}

NodeEventTarget.prototype = NodeEventTargetMethods.prototype;
hide(NodeEventTarget.prototype, "constructor", NodeEventTarget);

function add(target, type, entry) {
  const { listener } = entry;
  if (typeof listener !== "function" && typeof listener?.handleEvent !== "function" && entry.node) {
    throw new ERR_INVALID_ARG_TYPE("listener", "EventListener", listener);
  }
  const all = target[kListeners];
  const list = all.get(type) ?? [];
  if (list.some((e) => e.listener === listener && e.capture === entry.capture)) return;
  all.set(type, [...list, entry]);
  if (list.length === 0) target[kLastListener]?.(type, true);
}

function remove(target, type, matches) {
  const all = target[kListeners];
  const list = all.get(type);
  if (list === undefined) return;
  const rest = list.filter((entry) => {
    if (!matches(entry)) return true;
    entry.removed = true;
    return false;
  });
  if (rest.length === list.length) return;
  if (rest.length > 0) {
    all.set(type, rest);
    return;
  }
  all.delete(type);
  target[kLastListener]?.(type, false);
}

function dispatch(target, type, value, event) {
  const list = target[kListeners].get(type);
  if (list === undefined) return;
  let stopped = false;
  const eventFor = () => {
    if (event === undefined) event = createEvent(target, type, value);
    if (!Object.hasOwn(event, "target")) {
      Object.defineProperty(event, "target", { value: target, configurable: true, enumerable: false });
      Object.defineProperty(event, "currentTarget", { value: target, configurable: true, enumerable: false });
      const stop = event.stopImmediatePropagation;
      hide(event, "stopImmediatePropagation", function stopImmediatePropagation() {
        stopped = true;
        return stop.call(this);
      });
    }
    return event;
  };
  if (event !== undefined) eventFor();
  for (const entry of list) {
    if (entry.removed) continue;
    if (entry.once) remove(target, type, (e) => e === entry);
    const { listener } = entry;
    try {
      const arg = entry.node ? value : eventFor();
      const result = typeof listener === "function" ? listener.call(target, arg) : listener.handleEvent(arg);
      if (result !== undefined && result !== null && typeof result.then === "function") {
        result.then(undefined, reportError);
      }
    } catch (err) {
      reportError(err);
    }
    if (stopped) break;
  }
}

function createEvent(target, type, value) {
  if (type === "message" || type === "messageerror") {
    return new MessageEvent(type, { data: value, ports: target[kPorts] });
  }
  return new CustomEvent(type, { detail: value });
}

function defineHandler(prototype, type) {
  Object.defineProperty(prototype, `on${type}`, {
    get: { [`get on${type}`]() { return this[kHandlers]?.get(type)?.handler ?? null; } }[`get on${type}`],
    set: { [`set on${type}`](handler) {
      const old = this[kHandlers].get(type);
      if (old !== undefined) {
        // A handler that is replaced keeps its place among the listeners.
        if (typeof handler === "function") {
          old.handler = handler;
          return;
        }
        this[kHandlers].delete(type);
        remove(this, type, (entry) => entry.listener === old.call);
      }
      if (typeof handler !== "function") return;
      const entry = { handler, call: (event) => entry.handler.call(this, event) };
      this[kHandlers].set(type, entry);
      add(this, type, { listener: entry.call, once: false, capture: false, node: false });
    } }[`set on${type}`],
    configurable: true,
    enumerable: true,
  });
}

// --- MessagePort ---

// The transfer list is any iterable, or in the options.
function iterate(value) {
  if (typeof value !== "object" && typeof value !== "function") return undefined;
  const method = value[Symbol.iterator];
  if (typeof method !== "function") return undefined;
  const iterator = method.call(value);
  if (iterator === null || typeof iterator !== "object") return undefined;
  const { next } = iterator;
  if (typeof next !== "function") return undefined;
  const list = [];
  for (;;) {
    const { done, value: item } = next.call(iterator);
    if (done) return list;
    list.push(item);
  }
}

export function transferList(value) {
  if (value === undefined || value === null) return [];
  if (typeof value !== "object" && typeof value !== "function") {
    throw codedTypeError("ERR_INVALID_ARG_TYPE", "Optional transferList argument must be an iterable");
  }
  const list = iterate(value);
  if (list !== undefined) return list;
  const { transfer } = value;
  if (transfer === undefined) return [];
  const items = transfer === null ? undefined : iterate(transfer);
  if (items === undefined) {
    throw codedTypeError("ERR_INVALID_ARG_TYPE", "Optional options.transfer argument must be an iterable");
  }
  return items;
}

function MessagePort() {
  throw codedTypeError("ERR_CONSTRUCT_CALL_INVALID", "Constructor cannot be called");
}

class MessagePortMethods extends NodeEventTarget {
  postMessage(value, transfer) {
    if (arguments.length === 0) throw codedTypeError("ERR_MISSING_ARGS", "Not enough arguments to MessagePort.postMessage");
    return native.post(this, value, transferList(transfer));
  }
  start() { native.start(this); }
  close(callback) {
    if (typeof callback === "function") this.once("close", callback);
    native.close(this);
  }
  ref() { native.setRef(this, true); }
  unref() { native.setRef(this, false); }
  hasRef() { return native.hasRef(this); }
}
const portPrototype = MessagePort.prototype = MessagePortMethods.prototype;
hide(portPrototype, "constructor", MessagePort);
defineHandler(MessagePort.prototype, "message");
defineHandler(MessagePort.prototype, "messageerror");
hide(MessagePort.prototype, kInspect, function inspect() {
  if (!native.isPort(this)) return this;
  const ref = this.hasRef();
  return Object.assign({ __proto__: MessagePort.prototype },
    ref === undefined ? { active: false } : { active: true, refed: ref }, this);
});
// Whoever listens for messages wants the program to wait for them.
hide(MessagePort.prototype, kLastListener, function (type, first) {
  if (type !== "message") return;
  native.setRef(this, first);
  if (first) native.start(this);
  else native.stop(this);
});

function initPort(port) {
  initNodeEventTarget(port);
  hide(port, kPorts, undefined);
}

function emitMessage(value, ports, type) {
  this[kPorts] = ports;
  try {
    dispatch(this, type, value);
  } finally {
    this[kPorts] = undefined;
  }
}

function emitClose() { this.dispatchEvent(new Event("close")); }

function warnLostChannel() {
  process.emitWarning("The target port was posted to itself, and the communication channel was lost");
}

// --- MessageChannel ---

function MessageChannel() {
  if (new.target === undefined) throw codedTypeError("ERR_CONSTRUCT_CALL_REQUIRED", "Cannot call constructor without `new`");
  const [port1, port2] = native.channel();
  this.port1 = port1;
  this.port2 = port2;
}

function receiveMessageOnPort(port) {
  const target = port?.[kHandle] ?? port;
  if (!native.isPort(target)) throw codedTypeError("ERR_INVALID_ARG_TYPE", 'The "port" argument must be a MessagePort instance');
  const received = native.receive(target);
  return received === undefined ? undefined : { message: received[0] };
}

function moveMessagePortToContext(port, contextifiedObject) {
  if (!native.isPort(port)) throw codedTypeError("ERR_INVALID_ARG_TYPE", 'The "port" argument must be a MessagePort instance');
  if (!native.isOpen(port)) {
    throw makeCodedError(Error, "ERR_CLOSED_MESSAGE_PORT", "Cannot send data on closed MessagePort");
  };
  const isObject = (typeof contextifiedObject === "object" && contextifiedObject !== null) || typeof contextifiedObject === "function";
  const moved = isObject ? native.moveToContext(port, contextifiedObject) : undefined;
  if (moved === undefined) throw codedTypeError("ERR_INVALID_ARG_TYPE", "Invalid context argument");
  return moved;
}

// --- objects that JavaScript classes rebuild ---

// An object with a cloneSymbol or transferSymbol method travels as what that
// returns: { data, deserializeInfo: "module:Class" }. The class's prototype
// has the method, named by deserializeSymbol, that takes the data.
const restorerHomes = {
  "internal/fs/promises:FileHandle": "noderati-internal:fs-extra",
  "internal/crypto/keys:KeyObject": "crypto",
  "internal/crypto/keys:CryptoKey": "crypto",
};
function deserializeHost(info, data) {
  if (Object.hasOwn(restorerHomes, info)) {
    // The module registers its functions when it is loaded.
    if (native.restorers[info] === undefined) native.loadInternal(restorerHomes[info]);
    return native.restorers[info](data);
  }
  const id = info.slice(0, info.lastIndexOf(":"));
  if (process.getBuiltinModule(id) === undefined) throw new Error(`Missing internal module '${id}'`);
  throw new Error(`Unknown deserialize spec ${info}`);
}

const isObject = (value) => (typeof value === "object" && value !== null) || typeof value === "function";
function markAsUntransferable(obj) { if (isObject(obj)) native.markUntransferable(obj); }
function isMarkedAsUntransferable(obj) { return isObject(obj) && native.isUntransferable(obj); }
function markAsUncloneable(obj) { if (isObject(obj)) native.markUncloneable(obj); }

function structuredClone(value, options) {
  if (arguments.length === 0) {
    throw codedTypeError("ERR_MISSING_ARGS", 'The "The value argument must be specified" argument must be specified');
  }
  if (options !== undefined && options !== null && !isObject(options)) {
    throw codedTypeError("ERR_INVALID_ARG_TYPE", "Failed to execute 'structuredClone': Options cannot be converted to a dictionary");
  }
  const transfer = options?.transfer;
  const list = transfer === undefined ? [] : iterate(transfer);
  if (list === undefined) {
    throw codedTypeError("ERR_INVALID_ARG_TYPE", "Failed to execute 'structuredClone': transfer in Options cannot be converted to sequence.");
  }
  return native.structuredClone(value, list);
}

// --- BroadcastChannel ---

const kHandle = Symbol("kHandle");
const kName = Symbol("kName");

function checkChannel(value) {
  if (value?.[kName] === undefined) throw new ERR_INVALID_THIS("BroadcastChannel");
}

class BroadcastChannel extends NodeEventTarget {
  constructor(name) {
    if (arguments.length === 0) throw new ERR_MISSING_ARGS("name");
    super();
    hide(this, kName, `${name}`);
    const handle = native.broadcast(this[kName]);
    hide(this, kHandle, handle);
    for (const type of ["message", "messageerror"]) {
      handle.on(type, (data) => {
        // Closed by a listener of an earlier message.
        if (this[kHandle] !== undefined) this.dispatchEvent(new MessageEvent(type, { data }));
      });
    }
  }
  get name() {
    checkChannel(this);
    return this[kName];
  }
  close() {
    checkChannel(this);
    this[kHandle]?.close();
    this[kHandle] = undefined;
  }
  postMessage(message) {
    checkChannel(this);
    if (arguments.length === 0) throw new ERR_MISSING_ARGS("message");
    if (this[kHandle] === undefined) throw new DOMException("BroadcastChannel is closed.", "InvalidStateError");
    this[kHandle].postMessage(message);
  }
  ref() {
    checkChannel(this);
    this[kHandle]?.ref();
    return this;
  }
  unref() {
    checkChannel(this);
    this[kHandle]?.unref();
    return this;
  }
  [kInspect](depth, options, inspect) {
    checkChannel(this);
    if (depth < 0) return "BroadcastChannel";
    return `BroadcastChannel ${inspect({ name: this[kName], active: this[kHandle] !== undefined }, {
      ...options, depth: options.depth == null ? null : options.depth - 1,
    })}`;
  }
}
Object.defineProperty(BroadcastChannel.prototype, Symbol.toStringTag, { value: "BroadcastChannel", configurable: true });
for (const name of ["name", "close", "postMessage", "ref", "unref"]) {
  const descriptor = Object.getOwnPropertyDescriptor(BroadcastChannel.prototype, name);
  Object.defineProperty(BroadcastChannel.prototype, name, { ...descriptor, enumerable: true });
}
defineHandler(BroadcastChannel.prototype, "message");
defineHandler(BroadcastChannel.prototype, "messageerror");

export {
  MessagePort, MessageChannel, BroadcastChannel, NodeEventTarget, initNodeEventTarget,
  receiveMessageOnPort, moveMessagePortToContext, structuredClone,
  markAsUntransferable, isMarkedAsUntransferable, markAsUncloneable,
  portPrototype, initPort, emitMessage, emitClose, warnLostChannel, deserializeHost,
};
