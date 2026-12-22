// node:worker_threads: the Worker class, the worker's own side of the
// connection, environment data, postMessageToThread and Web Locks.
//
// Two channels connect a Worker with its thread. The public one carries the
// program's messages; its far end is the worker's parentPort. The control
// channel is ours: the thread's errors, its standard streams and requests.
import EventEmitter from "node:events";
import path from "node:path";
import v8 from "node:v8";
import { fileURLToPath } from "node:url";
import { channel as dcChannel } from "node:diagnostics_channel";
import { codes, makeCodedError } from "noderati-internal:errors";
import { validateArray, validateBoolean, validateInteger, validateNumber, validateObject, validateString } from "noderati-internal:validators";

const native = globalThis.__noderatiWorkerNative;
const ports = globalThis.__noderatiMessaging;
const { SHARE_ENV } = native;
const { ERR_INVALID_ARG_TYPE, ERR_INVALID_ARG_VALUE, ERR_OUT_OF_RANGE } = codes;
const workerThreadsChannel = dcChannel("worker_threads");
const inspect = (value) => process.getBuiltinModule("util").inspect(value);

// --- errors between threads ---

// An error keeps its class and all of its properties that can be cloned,
// also those a structured clone would drop.
const errorClasses = { Error, EvalError, RangeError, ReferenceError, SyntaxError, TypeError, URIError };

function cloneable(value) {
  try {
    structuredClone(value);
    return true;
  } catch {
    return false;
  }
}

function packError(error) {
  try {
    if ((error instanceof Error || Object.prototype.toString.call(error) === "[object Error]") && !(error instanceof DOMException)) {
      let name = "Error";
      for (let proto = Object.getPrototypeOf(error); proto; proto = Object.getPrototypeOf(proto)) {
        const found = Object.getOwnPropertyDescriptor(proto, "constructor")?.value?.name;
        if (Object.hasOwn(errorClasses, found)) {
          name = found;
          break;
        }
      }
      const properties = [];
      const seen = new Set(["constructor", "toString"]);
      for (let from = error; from && from !== errorClasses[name].prototype; from = Object.getPrototypeOf(from)) {
        for (const key of Object.getOwnPropertyNames(from)) {
          if (seen.has(key)) continue;
          seen.add(key);
          let value;
          try {
            value = error[key];
          } catch {
            continue;
          }
          if (value instanceof Error && key === "cause") {
            properties.push([key, packError(value), false, true]);
          } else if (typeof value !== "function" && cloneable(value)) {
            properties.push([key, value, Object.getOwnPropertyDescriptor(from, key).enumerable, false]);
          }
        }
      }
      return { name, properties };
    }
  } catch {
    // Anything can go wrong when user code has changed the classes.
  }
  if (cloneable(error)) return { value: error };
  try {
    return { value: inspect(error) };
  } catch {
    return { value: "[object]" };
  }
}

function unpackError(packed) {
  if (packed.name === undefined) return packed.value;
  const error = new errorClasses[packed.name]();
  delete error.stack;
  for (const [key, value, enumerable, nested] of packed.properties) {
    Object.defineProperty(error, key, { value: nested ? unpackError(value) : value, enumerable, writable: true, configurable: true });
  }
  if (!Object.hasOwn(error, "stack")) hidden(error, "stack", undefined);
  return error;
}

function hidden(object, key, value) {
  Object.defineProperty(object, key, { value, writable: true, configurable: true, enumerable: false });
}

// --- standard streams ---

// Streams are made when they are first wanted: node:stream is large.
function makeReadable(onRead) {
  const { Readable } = process.getBuiltinModule("stream");
  return new Readable({ read: onRead });
}

// A stream that writes to the other thread. Its callbacks come when the
// other side wants more, but once this thread ends nothing will wait.
function makeWritable(port, name, keepAlive) {
  const { Writable } = process.getBuiltinModule("stream");
  let waiting = [];
  const stream = new Writable({
    decodeStrings: false,
    writev(chunks, callback) {
      port.postMessage({ type: "stdio", name, chunks: chunks.map(({ chunk, encoding }) => ({ chunk, encoding })) });
      if (process._exiting && keepAlive) {
        callback();
        return;
      }
      waiting.push(callback);
      if (keepAlive) hold(port, 1);
    },
    final(callback) {
      port.postMessage({ type: "stdio", name, chunks: [{ chunk: null }] });
      callback();
    },
  });
  hidden(stream, "wantsMore", () => {
    const callbacks = waiting;
    waiting = [];
    if (keepAlive && callbacks.length > 0) hold(port, -callbacks.length);
    for (const callback of callbacks) callback();
  });
  return stream;
}

const holds = new WeakMap();
function hold(port, change) {
  const count = (holds.get(port) ?? 0) + change;
  holds.set(port, count);
  if (count > 0) port.ref();
  else port.unref();
}

function receiveChunks(stream, chunks) {
  for (const { chunk, encoding } of chunks) stream.push(chunk, encoding);
}

// --- environment data ---

let environmentData = new Map();
function getEnvironmentData(key) { return environmentData.get(key); }
function setEnvironmentData(key, value) {
  if (value === undefined) environmentData.delete(key);
  else environmentData.set(key, value);
}

// --- Worker ---

const kThread = Symbol("kThread");

function workerPathError(filename) {
  let message = "The worker script or module filename must be an absolute path or a relative path starting with './' or '../'.";
  if (filename.startsWith("file://")) message += " Wrap file:// URLs with `new URL`.";
  if (filename.startsWith("data:text/javascript")) message += " Wrap data: URLs with `new URL`.";
  return makeCodedError(TypeError, "ERR_WORKER_PATH", `${message} Received "${filename}"`);
}

const isURL = (value) => Boolean(value?.href && value.protocol && value.auth === undefined && value.path === undefined);

function entryOf(filename, options) {
  if (options.eval) {
    if (typeof filename !== "string") {
      throw new ERR_INVALID_ARG_VALUE("options.eval", options.eval, "must be false when 'filename' is not a string");
    }
    return ["eval", filename];
  }
  if (isURL(filename)) {
    if (filename.protocol === "data:") return ["url", filename.href];
    return ["file", fileURLToPath(filename)];
  }
  if (typeof filename !== "string") throw new ERR_INVALID_ARG_TYPE("filename", ["string", "URL"], filename);
  if (!path.isAbsolute(filename) && !/^\.\.?[\\/]/.test(filename)) throw workerPathError(filename);
  return ["file", path.resolve(filename)];
}

function copyEnv(env) {
  const copy = {};
  for (const [name, value] of Object.entries(env)) copy[name] = `${value}`;
  return copy;
}

const defaultLimits = { maxYoungGenerationSizeMb: 48, maxOldGenerationSizeMb: 2048, codeRangeSizeMb: 0, stackSizeMb: 4 };
const notRunning = () => makeCodedError(Error, "ERR_WORKER_NOT_RUNNING", "Worker instance not running");

class Worker extends EventEmitter {
  constructor(filename, options = {}, internal) {
    super();
    if (options.execArgv && !Array.isArray(options.execArgv)) throw new ERR_INVALID_ARG_TYPE("options.execArgv", "Array", options.execArgv);
    let argv;
    if (options.argv) {
      if (!Array.isArray(options.argv)) throw new ERR_INVALID_ARG_TYPE("options.argv", "Array", options.argv);
      argv = options.argv.map(String);
    }
    const [kind, main] = entryOf(filename, options);
    let { env } = options;
    if (typeof env === "object" && env !== null) env = copyEnv(env);
    else if (env == null) env = copyEnv(process.env);
    else if (env !== SHARE_ENV) {
      throw new ERR_INVALID_ARG_TYPE("options.env", ["object", "undefined", "null", "worker_threads.SHARE_ENV"], env);
    }
    let name = "WorkerThread";
    if (options.name) {
      validateString(options.name, "options.name");
      name = options.name.trim();
    }
    const execArgv = options.execArgv?.map(String);
    const wrong = native.optionErrors(execArgv ?? []);
    if (wrong.length > 0) {
      throw makeCodedError(Error, "ERR_WORKER_INVALID_EXEC_ARGV", `Initiated Worker with invalid execArgv flags: ${wrong.join(", ")}`);
    }
    let nodeOptions;
    if (options.env && env !== SHARE_ENV && env.NODE_OPTIONS !== process.env.NODE_OPTIONS) {
      nodeOptions = native.splitNodeOptions(env.NODE_OPTIONS ?? "");
      const wrong = native.optionErrors(nodeOptions);
      if (wrong.length > 0) {
        throw makeCodedError(Error, "ERR_WORKER_INVALID_EXEC_ARGV",
          `Initiated Worker with invalid NODE_OPTIONS env variable: ${wrong.map((o) => `${o} is not allowed in NODE_OPTIONS`).join(", ")}`);
      }
    }
    const resourceLimits = { ...defaultLimits };
    for (const key of Object.keys(defaultLimits)) {
      if (typeof options.resourceLimits?.[key] === "number") resourceLimits[key] = options.resourceLimits[key];
    }

    const thread = {
      port: undefined, control: undefined, handle: undefined, resourceLimits, name,
      threadId: -1, exitCode: undefined, waiting: new Map(), nextRequest: 0,
      stdin: null, stdout: undefined, stderr: undefined,
    };
    hidden(this, kThread, thread);
    const { port1: port, port2: farPort } = new MessageChannel();
    const { port1: control, port2: farControl } = new MessageChannel();
    thread.port = port;
    thread.control = control;
    const transfer = [farPort];
    if (options.transferList) transfer.push(...options.transferList);
    try {
      // The thread finds this when it starts.
      control.postMessage({
        publicPort: farPort, workerData: options.workerData, environmentData, resourceLimits, name,
        hasStdin: !!options.stdin,
      }, transfer);
    } catch (err) {
      port.close();
      control.close();
      throw err;
    }
    if (options.stdin) thread.stdin = makeWritable(control, "stdin", false);
    if (options.stdout) this.stdout;
    if (options.stderr) this.stderr;
    thread.piped = { stdout: !options.stdout, stderr: !options.stderr };

    for (const type of ["message", "messageerror"]) port.on(type, (value) => this.emit(type, value));
    control.on("message", (message) => onControlMessage(this, thread, message));
    // The thread itself keeps the program running, not its ports.
    port.unref();
    control.unref();
    const { trackUnmanagedFds = true } = options;
    thread.handle = native.spawn({
      kind, main, argv, execArgv, nodeOptions, env, internal, control: farControl, trackUnmanagedFds: !!trackUnmanagedFds,
      onExit: (code) => onExit(this, thread, code),
    });
    thread.threadId = thread.handle.threadId;
    this.performance = { eventLoopUtilization: (...args) => loopUtilization(thread, ...args) };
    if (internal) return;
    process.nextTick(() => process.emit("worker", this));
    if (workerThreadsChannel.hasSubscribers) workerThreadsChannel.publish({ worker: this });
  }
  postMessage(...args) {
    const { port } = this[kThread];
    if (port !== undefined) Reflect.apply(port.postMessage, port, args);
  }
  terminate(callback) {
    const thread = this[kThread];
    this.ref();
    if (typeof callback === "function") {
      process.emitWarning("Passing a callback to worker.terminate() is deprecated. It returns a Promise instead.", "DeprecationWarning", "DEP0132");
      if (thread.handle === undefined) return Promise.resolve();
      this.once("exit", (exitCode) => callback(null, exitCode));
    }
    if (thread.handle === undefined) return Promise.resolve();
    thread.handle.terminate();
    // Not events.once(): an 'error' event does not matter here.
    return new Promise((resolve) => { this.once("exit", resolve); });
  }
  async [Symbol.asyncDispose]() { await this.terminate(); }
  ref() {
    const { handle, port } = this[kThread];
    handle?.ref();
    if (handle) port.ref();
  }
  unref() {
    const { handle, port } = this[kThread];
    handle?.unref();
    if (handle) port.unref();
  }
  get threadId() { return this[kThread].handle === undefined ? -1 : this[kThread].threadId; }
  get threadName() { return this[kThread].handle === undefined ? null : this[kThread].name; }
  get stdin() { return this[kThread].stdin; }
  get stdout() { return outputOf(this[kThread], "stdout"); }
  get stderr() { return outputOf(this[kThread], "stderr"); }
  get resourceLimits() { return this[kThread].handle === undefined ? {} : { ...this[kThread].resourceLimits }; }
  getHeapSnapshot(options) {
    if (options !== undefined) validateObject(options, "options");
    return request(this[kThread], "heapSnapshot").then((text) => {
      const stream = makeReadable(() => {});
      stream.push(text);
      stream.push(null);
      return stream;
    });
  }
  getHeapStatistics() { return request(this[kThread], "heapStatistics"); }
  cpuUsage(prev) {
    if (prev) {
      validateObject(prev, "prev");
      for (const key of ["user", "system"]) {
        validateNumber(prev[key], `prev.${key}`);
        if (!(prev[key] >= 0 && prev[key] <= Number.MAX_SAFE_INTEGER)) {
          throw new ERR_OUT_OF_RANGE(`prev.${key}`, `>= 0 && <= ${Number.MAX_SAFE_INTEGER}`, prev[key]);
        }
      }
    }
    return request(this[kThread], "cpuUsage").then((now) =>
      prev ? { user: now.user - prev.user, system: now.system - prev.system } : now);
  }
  startCpuProfile(options = {}) {
    validateObject(options, "options");
    if (options.sampleInterval !== undefined) {
      validateNumber(options.sampleInterval, "options.sampleInterval");
      if (!(options.sampleInterval > 0)) throw new ERR_OUT_OF_RANGE("options.sampleInterval", "> 0", options.sampleInterval);
    }
    if (options.maxBufferSize !== undefined) validateInteger(options.maxBufferSize, "options.maxBufferSize", 1);
    return startProfile(this[kThread], "startCpuProfile", "stopCpuProfile");
  }
  startHeapProfile(options = {}) {
    validateObject(options, "options");
    if (options.sampleInterval !== undefined) validateInteger(options.sampleInterval, "options.sampleInterval", 1);
    if (options.stackDepth !== undefined) validateInteger(options.stackDepth, "options.stackDepth", 0);
    for (const key of ["forceGC", "includeObjectsCollectedByMajorGC", "includeObjectsCollectedByMinorGC"]) {
      if (options[key] !== undefined) validateBoolean(options[key], `options.${key}`);
    }
    return startProfile(this[kThread], "startHeapProfile", "stopHeapProfile");
  }
}

function outputOf(thread, name) {
  if (thread[name] === undefined) {
    const { control } = thread;
    thread[name] = makeReadable(() => control.postMessage({ type: "wantsMore", name }));
    if (thread.handle === undefined && thread.exitCode !== undefined) thread[name].push(null);
  }
  return thread[name];
}

function onControlMessage(worker, thread, message) {
  switch (message.type) {
    case "online":
      worker.emit("online");
      break;
    case "error":
      worker.emit("error", unpackError(message.error));
      break;
    case "stdio": {
      const { name, chunks } = message;
      if (thread.piped[name]) {
        for (const { chunk, encoding } of chunks) if (chunk !== null) process[name].write(chunk, encoding);
        thread.control.postMessage({ type: "wantsMore", name });
        // Someone may be reading too.
        if (thread[name] === undefined) break;
      }
      receiveChunks(worker[name], chunks);
      break;
    }
    case "wantsMore":
      thread.stdin?.wantsMore();
      break;
    case "response": {
      const { resolve, reject } = thread.waiting.get(message.id);
      thread.waiting.delete(message.id);
      if (message.error === undefined) resolve(message.result);
      else reject(unpackError(message.error));
      break;
    }
  }
}

function onExit(worker, thread, code) {
  const { port, control } = thread;
  // What the thread sent before it ended comes first.
  ports.drain(port);
  ports.drain(control);
  thread.handle = undefined;
  thread.port = undefined;
  thread.exitCode = code;
  port.close();
  control.close();
  for (const name of ["stdout", "stderr"]) if (thread[name] && !thread[name].readableEnded) thread[name].push(null);
  for (const { reject } of thread.waiting.values()) reject(notRunning());
  thread.waiting.clear();
  worker.emit("exit", code);
}

function request(thread, op, ...args) {
  if (thread.handle === undefined) return Promise.reject(notRunning());
  const id = thread.nextRequest++;
  return new Promise((resolve, reject) => {
    thread.waiting.set(id, { resolve, reject });
    thread.control.postMessage({ type: "request", id, op, args });
  });
}

async function startProfile(thread, start, stop) {
  const id = await request(thread, start);
  let result;
  const handle = { stop() { return (result ??= request(thread, stop, id)); } };
  handle[Symbol.asyncDispose] = async () => { await handle.stop(); };
  return handle;
}

function loopUtilization(thread, util1, util2) {
  if (thread.handle === undefined) return { idle: 0, active: 0, utilization: 0 };
  const difference = (a, b) => {
    const idle = a.idle - b.idle;
    const active = a.active - b.active;
    return { idle, active, utilization: active / (idle + active) || 0 };
  };
  if (util2) return difference(util1, util2);
  const [idle, active] = thread.handle.loopTimes();
  if (active <= 0) return { idle: 0, active: 0, utilization: 0 };
  return difference({ idle, active }, util1 ?? { idle: 0, active: 0 });
}

// The thread module customization hooks run on (module_hooks.go), and how
// the thread that needs their answer waits for it: the next thing the
// worker sends, as [kind, value].
function startHooksThread() {
  const worker = new Worker("import { serve } from 'noderati-internal:hooks'; serve();", { eval: true }, true);
  worker.unref();
  return worker;
}
function receiveSync(worker) {
  const { port, control, handle, exitCode } = worker[kThread];
  if (handle === undefined) return ["exit", exitCode];
  const received = ports.wait(port);
  if (received !== undefined) return ["message", received[0]];
  const code = handle.join();
  for (let sent; (sent = ports.receive(control)) !== undefined;) {
    if (sent[0].type === "error") return ["error", unpackError(sent[0].error)];
  }
  return ["exit", code];
}

// --- the worker's own side ---

let controlPort;

function initChild(control, internal) {
  controlPort = control;
  const [first] = ports.receive(control);
  environmentData = first.environmentData;
  native.setExport("parentPort", first.publicPort);
  native.setExport("workerData", first.workerData);
  native.setExport("resourceLimits", first.resourceLimits);
  native.setExport("threadName", first.name);
  const streams = {};
  if (!internal) {
    for (const name of ["stdout", "stderr"]) {
      lazyProperty(process, name, () => (streams[name] = makeWritable(control, name, true)));
    }
    lazyProperty(process, "stdin", () => {
      let reading = false;
      const stream = makeReadable(() => {
        if (!first.hasStdin) return;
        if (!reading) {
          reading = true;
          hold(control, 1);
        }
        control.postMessage({ type: "wantsMore", name: "stdin" });
      });
      stream.once("end", () => { if (reading) hold(control, -1); });
      if (!first.hasStdin) stream.push(null);
      return (streams.stdin = stream);
    });
    restrictProcess();
  }
  control.on("message", (message) => {
    switch (message.type) {
      case "stdio":
        receiveChunks(process.stdin, message.chunks);
        break;
      case "wantsMore":
        streams[message.name]?.wantsMore();
        break;
      case "request":
        answer(message);
        break;
    }
  });
  control.unref();
}

function lazyProperty(object, name, make) {
  let value;
  let made = false;
  Object.defineProperty(object, name, {
    get() {
      if (!made) {
        made = true;
        value = make();
      }
      return value;
    },
    set(replacement) {
      made = true;
      value = replacement;
    },
    configurable: true,
    enumerable: true,
  });
}

function online() { controlPort.postMessage({ type: "online" }); }
function reportError(error) { controlPort.postMessage({ type: "error", error: packError(error) }); }

const profiles = new Map();
const operations = {
  heapSnapshot: () => new Promise((resolve, reject) => {
    let text = "";
    v8.getHeapSnapshot().setEncoding("utf8").on("data", (chunk) => { text += chunk; }).on("end", () => resolve(text)).on("error", reject);
  }),
  heapStatistics: () => ({ ...v8.getHeapStatistics() }),
  cpuUsage: () => process.threadCpuUsage(),
  startCpuProfile: () => startOne(v8.startCpuProfile()),
  stopCpuProfile: stopOne,
  startHeapProfile() {
    if (profiles.get("heap")) throw makeCodedError(Error, "ERR_HEAP_PROFILE_HAVE_BEEN_STARTED", "heap profile have been started");
    profiles.set("heap", v8.startHeapProfile());
    return "heap";
  },
  stopHeapProfile: stopOne,
};
function startOne(profile) {
  const id = profiles.size + 1;
  profiles.set(id, profile);
  return id;
}
function stopOne(id) {
  const text = profiles.get(id).stop();
  profiles.set(id, undefined);
  return text;
}

async function answer({ id, op, args }) {
  let reply;
  try {
    reply = { type: "response", id, result: await operations[op](...args) };
  } catch (err) {
    reply = { type: "response", id, error: packError(err) };
  }
  controlPort.postMessage(reply);
}

// What concerns the whole process is not for workers.
function restrictProcess() {
  const refuse = (what) => makeCodedError(TypeError, "ERR_WORKER_UNSUPPORTED_OPERATION", `${what} is not supported in workers`);
  for (const name of ["abort", "chdir", "send", "disconnect", "setuid", "seteuid", "setgid", "setegid", "setgroups", "initgroups"]) {
    const disabled = { [name]() { throw refuse(`process.${name}()`); } }[name];
    disabled.disabled = true;
    process[name] = disabled;
  }
  const { umask } = process;
  process.umask = function (mask) {
    if (mask !== undefined) throw refuse("Setting process.umask()");
    return umask();
  };
  for (const name of ["channel", "connected"]) {
    Object.defineProperty(process, name, { get() { throw refuse(`process.${name}`); }, configurable: true, enumerable: false });
  }
  for (const name of ["_startProfilerIdleNotifier", "_stopProfilerIdleNotifier", "_debugProcess", "_debugPause", "_debugEnd"]) {
    delete process[name];
  }
}

// --- postMessageToThread ---

async function postMessageToThread(threadId, value, transferList, timeout) {
  if (typeof transferList === "number" && timeout === undefined) {
    timeout = transferList;
    transferList = [];
  }
  if (timeout !== undefined) validateNumber(timeout, "timeout", 0);
  if (threadId === native.threadId) {
    throw makeCodedError(Error, "ERR_WORKER_MESSAGING_SAME_THREAD", "Cannot sent a message to the same thread");
  }
  if (transferList !== undefined && transferList !== null) validateArray(transferList, "transferList");
  // Something must keep the program running until the answer is here.
  let timer;
  try {
    const status = await new Promise((resolve, reject) => {
      timer = timeout === undefined ? setInterval(() => {}, 2 ** 30) : setTimeout(resolve, timeout, "timeout");
      if (!native.postToThread(threadId, value, transferList ?? [], resolve)) resolve("failed");
    });
    switch (status) {
      case "failed":
        throw makeCodedError(Error, "ERR_WORKER_MESSAGING_FAILED", "Cannot find the destination thread or listener");
      case "errored":
        throw makeCodedError(Error, "ERR_WORKER_MESSAGING_ERRORED", "The destination thread threw an error while processing the message");
      case "timeout":
        throw makeCodedError(Error, "ERR_WORKER_MESSAGING_TIMEOUT", "Sending a message to another thread timed out");
    }
  } finally {
    clearTimeout(timer);
  }
}

function receiveThreadMessage(value, source) {
  if (process.listenerCount("workerMessage") === 0) return "failed";
  // Not emit(): that hands a listener's exception to the program.
  for (const listener of process.listeners("workerMessage")) listener.call(process, value, source);
  return "ok";
}

// --- Web Locks (in-process, per thread) ---
class Lock {
  #name; #mode;
  constructor(name, mode) { this.#name = name; this.#mode = mode; }
  get name() { return this.#name; }
  get mode() { return this.#mode; }
}
Object.defineProperty(Lock.prototype, Symbol.toStringTag, { value: "Lock", configurable: true });
const held = [];
const pendingLocks = [];
const clientId = "node-" + process.pid + "-" + native.threadId;
function grantable(req) {
  const same = held.filter((h) => h.name === req.name);
  if (same.length === 0) return true;
  return req.mode === "shared" && same.every((h) => h.mode === "shared");
}
function pump() {
  for (let i = 0; i < pendingLocks.length; i++) {
    const req = pendingLocks[i];
    const earlier = pendingLocks.slice(0, i).some((r) => r.name === req.name);
    if (!earlier && grantable(req)) {
      pendingLocks.splice(i, 1);
      i--;
      grant(req);
    }
  }
}
function grant(req) {
  const entry = { name: req.name, mode: req.mode, clientId };
  held.push(entry);
  let result;
  try {
    result = Promise.resolve(req.callback(new Lock(req.name, req.mode)));
  } catch (err) {
    result = Promise.reject(err);
  }
  result.then(req.resolve, req.reject).finally(() => {
    const i = held.indexOf(entry);
    if (i >= 0) held.splice(i, 1);
    pump();
  });
}
class LockManager {
  request(name, options, callback) {
    if (typeof options === "function") {
      callback = options;
      options = {};
    }
    if (typeof callback !== "function") return Promise.reject(new ERR_INVALID_ARG_TYPE("callback", "function", callback));
    options = options || {};
    name = String(name);
    const mode = options.mode === undefined ? "exclusive" : options.mode;
    if (mode !== "exclusive" && mode !== "shared") {
      return Promise.reject(new ERR_INVALID_ARG_VALUE("options.mode", mode, "must be one of: 'exclusive', 'shared'"));
    }
    if (name.startsWith("-")) return Promise.reject(new DOMException("Lock name may not start with hyphen", "NotSupportedError"));
    return new Promise((resolve, reject) => {
      const req = { name, mode, callback, resolve, reject };
      if (options.signal && options.signal.aborted) {
        reject(options.signal.reason);
        return;
      }
      if (options.steal) {
        for (let i = held.length - 1; i >= 0; i--) if (held[i].name === name) held.splice(i, 1);
        grant(req);
        return;
      }
      if (options.ifAvailable) {
        if (grantable(req) && !pendingLocks.some((r) => r.name === name)) grant(req);
        else {
          try { resolve(callback(null)); } catch (err) { reject(err); }
        }
        return;
      }
      if (options.signal) {
        options.signal.addEventListener("abort", () => {
          const i = pendingLocks.indexOf(req);
          if (i >= 0) {
            pendingLocks.splice(i, 1);
            reject(options.signal.reason);
          }
        }, { once: true });
      }
      pendingLocks.push(req);
      pump();
    });
  }
  query() {
    return Promise.resolve({
      held: held.map((h) => ({ name: h.name, mode: h.mode, clientId: h.clientId })),
      pending: pendingLocks.map((r) => ({ name: r.name, mode: r.mode, clientId })),
    });
  }
}
Object.defineProperty(LockManager.prototype, Symbol.toStringTag, { value: "LockManager", configurable: true });
const locks = new LockManager();

export {
  Worker, getEnvironmentData, setEnvironmentData, postMessageToThread, locks, LockManager, Lock,
  initChild, online, reportError, receiveThreadMessage, startHooksThread, receiveSync,
};
