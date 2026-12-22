package host

import _ "embed"

// Small builtins: node:sys, node:punycode, node:trace_events,
// node:inspector(/promises), node:sea, node:domain and node:cluster.

const sysShim = `import util from "util";
process.emitWarning("sys is deprecated. Use \x60node:util\x60 instead.", "DeprecationWarning", "DEP0025");
export * from "util";
export default util;
`

// punycodeShim follows punycode.js 2.1.0, which is what Node bundles.
const punycodeShim = `const maxInt = 2147483647;
const base = 36, tMin = 1, tMax = 26, skew = 38, damp = 700, initialBias = 72, initialN = 128, delimiter = "-";
const regexPunycode = /^xn--/;
const regexNonASCII = /[^\0-\x7F]/;
const regexSeparators = /[\x2E。．｡]/g;
const errors = {
  "overflow": "Overflow: input needs wider integers to process",
  "not-basic": "Illegal input >= 0x80 (not a basic code point)",
  "invalid-input": "Invalid input",
};
const baseMinusTMin = base - tMin;
function error(type) { throw new RangeError(errors[type]); }
function map(array, fn) {
  const result = [];
  let length = array.length;
  while (length--) result[length] = fn(array[length]);
  return result;
}
function mapDomain(string, fn) {
  const parts = string.split("@");
  let result = "";
  if (parts.length > 1) {
    result = parts[0] + "@";
    string = parts[1];
  }
  string = string.replace(regexSeparators, "\x2E");
  const labels = string.split(".");
  return result + map(labels, fn).join(".");
}
function ucs2decode(string) {
  const output = [];
  let counter = 0;
  const length = string.length;
  while (counter < length) {
    const value = string.charCodeAt(counter++);
    if (value >= 0xD800 && value <= 0xDBFF && counter < length) {
      const extra = string.charCodeAt(counter++);
      if ((extra & 0xFC00) == 0xDC00) output.push(((value & 0x3FF) << 10) + (extra & 0x3FF) + 0x10000);
      else { output.push(value); counter--; }
    } else output.push(value);
  }
  return output;
}
const ucs2encode = (array) => String.fromCodePoint(...array);
const basicToDigit = function (codePoint) {
  if (codePoint - 0x30 < 0x0A) return codePoint - 0x16;
  if (codePoint - 0x41 < 0x1A) return codePoint - 0x41;
  if (codePoint - 0x61 < 0x1A) return codePoint - 0x61;
  return base;
};
const digitToBasic = function (digit, flag) {
  return digit + 22 + 75 * (digit < 26) - ((flag != 0) << 5);
};
const adapt = function (delta, numPoints, firstTime) {
  let k = 0;
  delta = firstTime ? Math.floor(delta / damp) : delta >> 1;
  delta += Math.floor(delta / numPoints);
  for (; delta > baseMinusTMin * tMax >> 1; k += base) delta = Math.floor(delta / baseMinusTMin);
  return Math.floor(k + (baseMinusTMin + 1) * delta / (delta + skew));
};
const decode = function (input) {
  const output = [];
  const inputLength = input.length;
  let i = 0, n = initialN, bias = initialBias;
  let basic = input.lastIndexOf(delimiter);
  if (basic < 0) basic = 0;
  for (let j = 0; j < basic; ++j) {
    if (input.charCodeAt(j) >= 0x80) error("not-basic");
    output.push(input.charCodeAt(j));
  }
  for (let index = basic > 0 ? basic + 1 : 0; index < inputLength;) {
    const oldi = i;
    for (let w = 1, k = base; ; k += base) {
      if (index >= inputLength) error("invalid-input");
      const digit = basicToDigit(input.charCodeAt(index++));
      if (digit >= base) error("invalid-input");
      if (digit > Math.floor((maxInt - i) / w)) error("overflow");
      i += digit * w;
      const t = k <= bias ? tMin : (k >= bias + tMax ? tMax : k - bias);
      if (digit < t) break;
      const baseMinusT = base - t;
      if (w > Math.floor(maxInt / baseMinusT)) error("overflow");
      w *= baseMinusT;
    }
    const out = output.length + 1;
    bias = adapt(i - oldi, out, oldi == 0);
    if (Math.floor(i / out) > maxInt - n) error("overflow");
    n += Math.floor(i / out);
    i %= out;
    output.splice(i++, 0, n);
  }
  return String.fromCodePoint(...output);
};
const encode = function (input) {
  const output = [];
  input = ucs2decode(input);
  const inputLength = input.length;
  let n = initialN, delta = 0, bias = initialBias;
  for (const currentValue of input) {
    if (currentValue < 0x80) output.push(String.fromCharCode(currentValue));
  }
  const basicLength = output.length;
  let handledCPCount = basicLength;
  if (basicLength) output.push(delimiter);
  while (handledCPCount < inputLength) {
    let m = maxInt;
    for (const currentValue of input) {
      if (currentValue >= n && currentValue < m) m = currentValue;
    }
    const handledCPCountPlusOne = handledCPCount + 1;
    if (m - n > Math.floor((maxInt - delta) / handledCPCountPlusOne)) error("overflow");
    delta += (m - n) * handledCPCountPlusOne;
    n = m;
    for (const currentValue of input) {
      if (currentValue < n && ++delta > maxInt) error("overflow");
      if (currentValue === n) {
        let q = delta;
        for (let k = base; ; k += base) {
          const t = k <= bias ? tMin : (k >= bias + tMax ? tMax : k - bias);
          if (q < t) break;
          const qMinusT = q - t;
          const baseMinusT = base - t;
          output.push(String.fromCharCode(digitToBasic(t + qMinusT % baseMinusT, 0)));
          q = Math.floor(qMinusT / baseMinusT);
        }
        output.push(String.fromCharCode(digitToBasic(q, 0)));
        bias = adapt(delta, handledCPCountPlusOne, handledCPCount === basicLength);
        delta = 0;
        ++handledCPCount;
      }
    }
    ++delta;
    ++n;
  }
  return output.join("");
};
const toUnicode = function (input) {
  return mapDomain(input, function (string) {
    return regexPunycode.test(string) ? decode(string.slice(4).toLowerCase()) : string;
  });
};
const toASCII = function (input) {
  return mapDomain(input, function (string) {
    return regexNonASCII.test(string) ? "xn--" + encode(string) : string;
  });
};
const version = "2.1.0";
const ucs2 = { decode: ucs2decode, encode: ucs2encode };
process.emitWarning("The \x60punycode\x60 module is deprecated. Please use a userland alternative instead.",
  "DeprecationWarning", "DEP0040");
const punycode = { version, ucs2, decode, encode, toASCII, toUnicode };
export { version, ucs2, decode, encode, toASCII, toUnicode };
export default punycode;
`

const traceEventsShim = `const enabledCounts = new Map();
function invalidArg(message) {
  const err = new TypeError(message);
  err.code = "ERR_INVALID_ARG_TYPE";
  return err;
}
class Tracing {
  #categories;
  #enabled = false;
  constructor(categories) { this.#categories = categories; }
  enable() {
    if (this.#enabled) return;
    this.#enabled = true;
    for (const c of this.#categories) enabledCounts.set(c, (enabledCounts.get(c) || 0) + 1);
  }
  disable() {
    if (!this.#enabled) return;
    this.#enabled = false;
    for (const c of this.#categories) {
      const n = enabledCounts.get(c) - 1;
      if (n > 0) enabledCounts.set(c, n); else enabledCounts.delete(c);
    }
  }
  get enabled() { return this.#enabled; }
  get categories() { return this.#categories.join(","); }
}
export function createTracing(options) {
  if (options === null || typeof options !== "object") {
    throw invalidArg('The "options" argument must be of type object.');
  }
  if (!Array.isArray(options.categories)) {
    throw invalidArg('The "options.categories" property must be an instance of Array. Received ' +
      (options.categories === undefined ? "undefined" : typeof options.categories));
  }
  if (options.categories.length <= 0) {
    const err = new TypeError("At least one category is required");
    err.code = "ERR_TRACE_EVENTS_CATEGORY_REQUIRED";
    throw err;
  }
  return new Tracing(options.categories.map(String));
}
export function getEnabledCategories() {
  if (enabledCounts.size === 0) return undefined;
  return [...enabledCounts.keys()].join(",");
}
export default { createTracing, getEnabledCategories };
`

// inspectorShim is node:inspector as a Node built without the inspector
// behaves: no URL, and anything needing a debugging session throws.
const inspectorShim = `import EventEmitter from "events";
function notAvailable() {
  const err = new Error("Inspector is not available");
  err.code = "ERR_INSPECTOR_NOT_AVAILABLE";
  return err;
}
export class Session extends EventEmitter {
  connect() { throw notAvailable(); }
  connectToMainThread() { throw notAvailable(); }
  post(method, params, callback) {
    const err = new Error("Session is not connected");
    err.code = "ERR_INSPECTOR_NOT_CONNECTED";
    throw err;
  }
  disconnect() {}
}
export function open() { throw notAvailable(); }
export function close() { throw notAvailable(); }
export function url() { return undefined; }
export function waitForDebugger() { throw notAvailable(); }
const noop = () => {};
const consoleMethods = ["debug", "error", "info", "log", "warn", "dir", "dirxml", "table", "trace", "group",
  "groupCollapsed", "groupEnd", "clear", "count", "countReset", "assert", "profile", "profileEnd", "time",
  "timeLog", "timeEnd", "timeStamp", "context", "createTask"];
export const console = Object.fromEntries(consoleMethods.map((m) => [m, noop]));
export const Network = Object.fromEntries(["requestWillBeSent", "responseReceived", "loadingFinished",
  "loadingFailed", "dataSent", "dataReceived", "webSocketCreated", "webSocketClosed",
  "webSocketHandshakeResponseReceived"].map((m) => [m, noop]));
export const NetworkResources = { put: noop };
export const DOMStorage = Object.fromEntries(["domStorageItemAdded", "domStorageItemRemoved",
  "domStorageItemUpdated", "domStorageItemsCleared", "registerStorage"].map((m) => [m, noop]));
export default { Session, open, close, url, waitForDebugger, console, Network, NetworkResources, DOMStorage };
`

const inspectorPromisesShim = `import inspector from "inspector";
export class Session extends inspector.Session {
  async post(method, params) {
    const err = new Error("Session is not connected");
    err.code = "ERR_INSPECTOR_NOT_CONNECTED";
    throw err;
  }
}
export const { open, close, url, waitForDebugger, console, Network, NetworkResources, DOMStorage } = inspector;
export default { Session, open, close, url, waitForDebugger, console, Network, NetworkResources, DOMStorage };
`

const seaShim = `function notInSEA() {
  const err = new Error("Operation cannot be invoked when not in a single-executable application");
  err.code = "ERR_NOT_IN_SINGLE_EXECUTABLE_APPLICATION";
  return err;
}
export function isSea() { return false; }
export function getAsset(key, encoding) { throw notInSEA(); }
export function getAssetAsBlob(key, options) { throw notInSEA(); }
export function getRawAsset(key) { throw notInSEA(); }
export function getAssetKeys() { throw notInSEA(); }
export default { isSea, getAsset, getAssetAsBlob, getRawAsset, getAssetKeys };
`

// domainShim is node:domain (domain.js).
//
//go:embed domain.js
var domainShim string

// clusterShim: the primary side of node:cluster. Workers are real child
// processes (child_process.fork with NODE_UNIQUE_ID set), but servers are
// not shared between them: each worker listens on its own. A worker that
// loaded node:cluster reports each server's 'listening' to the primary,
// which emits it on the Worker and on cluster as Node does.
const clusterShim = `import EventEmitter from "events";
import net from "net";
import { fork as forkChild } from "child_process";

const SCHED_NONE = 1;
const SCHED_RR = 2;
const isWorker = "NODE_UNIQUE_ID" in process.env;
const cluster = new EventEmitter();

class Worker extends EventEmitter {
  constructor(options = {}) {
    super();
    this.exitedAfterDisconnect = undefined;
    this.state = options.state || "none";
    this.id = options.id | 0;
    if (options.process) {
      this.process = options.process;
      this.process.on("error", (code, signal) => this.emit("error", code, signal));
      this.process.on("message", (message, handle) => {
        if (message !== null && typeof message === "object" && message.cmd === "NODE_CLUSTER") return;
        this.emit("message", message, handle);
      });
    }
  }
  send(...args) { return this.process.send(...args); }
  kill(signal = "SIGTERM") { this.process.kill(signal); }
  destroy(signal) { this.kill(signal); }
  disconnect() {
    this.exitedAfterDisconnect = true;
    if (this.process.connected && typeof this.process.disconnect === "function") this.process.disconnect();
    return this;
  }
  isDead() { return this.process.exitCode != null || this.process.signalCode != null; }
  isConnected() { return !!this.process.connected; }
}

cluster.Worker = Worker;
cluster.isWorker = isWorker;
cluster.isMaster = !isWorker;
cluster.isPrimary = !isWorker;
cluster.SCHED_NONE = SCHED_NONE;
cluster.SCHED_RR = SCHED_RR;
cluster.schedulingPolicy = process.env.NODE_CLUSTER_SCHED_POLICY === "none" ? SCHED_NONE : SCHED_RR;

if (isWorker) {
  cluster.worker = new Worker({ id: +process.env.NODE_UNIQUE_ID | 0, process, state: "online" });
  const announce = (server) => server.once("listening", () => {
    if (!process.connected) return;
    const a = server.address();
    const inet = a !== null && typeof a === "object";
    process.send({
      cmd: "NODE_CLUSTER", act: "listening",
      addressType: inet ? (a.family === "IPv6" ? 6 : 4) : -1,
      address: inet ? a.address : a, port: inet ? a.port : undefined,
    });
  });
  // net servers listen through net.Server.prototype.listen; http servers
  // through their native listen, which calls this hook.
  const listen = net.Server.prototype.listen;
  net.Server.prototype.listen = function(...args) {
    announce(this);
    return listen.apply(this, args);
  };
  Object.defineProperty(globalThis, "__noderatiClusterListen", { value: announce, configurable: true });
  // As Node's child.js: a worker whose IPC channel closes (the primary
  // went away) exits, unless it disconnected on purpose.
  process.once("disconnect", () => {
    cluster.worker.emit("disconnect");
    if (!cluster.worker.exitedAfterDisconnect) process.exit(0);
  });
} else {
  cluster.workers = {};
  cluster.settings = {};
  let ids = 0;
  cluster.setupPrimary = function setupPrimary(options) {
    const settings = Object.assign({
      args: process.argv.slice(2),
      exec: process.argv[1],
      execArgv: process.execArgv,
      silent: false,
    }, cluster.settings, options);
    cluster.settings = settings;
    process.nextTick(() => cluster.emit("setup", settings));
  };
  cluster.setupMaster = cluster.setupPrimary;
  cluster.fork = function fork(env) {
    cluster.setupPrimary();
    const id = ++ids;
    const settings = cluster.settings;
    const child = forkChild(settings.exec, settings.args, {
      env: Object.assign({}, process.env, env, { NODE_UNIQUE_ID: String(id) }),
      execArgv: settings.execArgv,
      silent: settings.silent,
      cwd: settings.cwd,
      stdio: settings.stdio,
    });
    const worker = new Worker({ id, process: child, state: "online" });
    cluster.workers[id] = worker;
    child.once("exit", (exitCode, signalCode) => {
      worker.state = "dead";
      delete cluster.workers[id];
      worker.emit("exit", exitCode, signalCode);
      cluster.emit("exit", worker, exitCode, signalCode);
    });
    child.on("message", (message, handle) => {
      if (message !== null && typeof message === "object" && message.cmd === "NODE_CLUSTER") {
        if (message.act === "listening") {
          worker.state = "listening";
          const address = { addressType: message.addressType, address: message.address, port: message.port, fd: undefined };
          worker.emit("listening", address);
          cluster.emit("listening", worker, address);
        }
        return;
      }
      cluster.emit("message", worker, message, handle);
    });
    process.nextTick(() => {
      cluster.emit("fork", worker);
      worker.emit("online");
      cluster.emit("online", worker);
    });
    return worker;
  };
  cluster.disconnect = function disconnect(cb) {
    for (const worker of Object.values(cluster.workers)) worker.disconnect();
    if (typeof cb === "function") process.nextTick(cb);
  };
}

export default cluster;
export { Worker, SCHED_NONE, SCHED_RR };
export const isPrimary = cluster.isPrimary;
export const isMaster = cluster.isMaster;
export { isWorker };
export const workers = cluster.workers;
export const settings = cluster.settings;
export const schedulingPolicy = cluster.schedulingPolicy;
export const fork = cluster.fork;
export const setupPrimary = cluster.setupPrimary;
export const setupMaster = cluster.setupMaster;
export const disconnect = cluster.disconnect;
`

func declareMiscModules() {
	for name, src := range map[string]string{
		"sys":                sysShim,
		"punycode":           punycodeShim,
		"trace_events":       traceEventsShim,
		"inspector":          inspectorShim,
		"inspector/promises": inspectorPromisesShim,
		"domain":             domainShim,
		"cluster":            clusterShim,
	} {
		registerJSShim(name, src)
		registerBuiltinName(name)
	}
	registerJSShim("node:sea", seaShim)
	registerSchemeOnlyBuiltin("sea")
}
