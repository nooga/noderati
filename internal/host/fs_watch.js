// noderati-internal:fs-watch - fs.watch, fs.watchFile, fs.unwatchFile and
// fs/promises watch: Node's FSWatcher and StatWatcher objects and option
// handling over the change notification and stat polling of fs_watch.go.
import { EventEmitter } from "events";
import { Buffer } from "node:buffer";
import { codes, makeCodedError } from "noderati-internal:errors";
import {
  validateAbortSignal,
  validateBoolean,
  validateNumber,
  validateObject,
  validateOneOf,
} from "noderati-internal:validators";
import { getValidatedPath, validateIgnore } from "noderati-internal:fs-validate";
import { watch as watchNative, poll as pollNative, ignoreMatch } from "noderati-internal:fs-watch-native";
import { resolve } from "node:path";

const { ERR_INVALID_ARG_VALUE } = codes;

// nameEncoder turns a reported name into what the encoding option asks for.
function nameEncoder(encoding) {
  if (!encoding || encoding === "utf8" || encoding === "utf-8") return (name) => name;
  if (encoding === "buffer") return (name) => Buffer.from(name);
  return (name) => Buffer.from(name).toString(encoding);
}

// ignoreFilter is the predicate of the ignore option, or null without one.
// A string is a glob, which matches a base name when it has no slash.
function ignoreFilter(ignore) {
  if (ignore === undefined || ignore === null) return null;
  const tests = (Array.isArray(ignore) ? ignore : [ignore]).map((one) => {
    if (typeof one === "string") return (name) => ignoreMatch(one, String(name));
    if (typeof one === "function") return (name) => one(name);
    return (name) => one.test(String(name));
  });
  return (name) => tests.some((test) => test(name));
}

// startWatching starts change notification for path and hands each event
// that the ignore option lets through to onEvent.
function startWatching(path, options, persistent, recursive, onEvent, onError) {
  const encode = nameEncoder(options.encoding);
  const ignored = ignoreFilter(options.ignore);
  return watchNative(path, recursive, persistent, (eventType, name) => {
    if (eventType === null) {
      onError(name);
      return;
    }
    const filename = encode(name);
    if (ignored !== null && ignored(filename)) return;
    onEvent(eventType, filename);
  });
}

class FSWatcher extends EventEmitter {
  #handle = null;
  #signal = null;
  #onAbort = null;

  _start(path, options) {
    const persistent = options.persistent === undefined ? true : !!options.persistent;
    this.#handle = startWatching(path, options, persistent, !!options.recursive,
      (eventType, filename) => {
        if (this.#handle !== null) this.emit("change", eventType, filename);
      },
      (error) => {
        this.close();
        this.emit("error", error);
      });
    const { signal } = options;
    if (signal === undefined) return;
    if (signal.aborted) {
      process.nextTick(() => this.close());
      return;
    }
    this.#signal = signal;
    this.#onAbort = () => this.close();
    signal.addEventListener("abort", this.#onAbort, { once: true });
  }

  // Node's watch() calls start() itself; on the watcher a program gets it
  // does nothing.
  start() {}

  close() {
    if (this.#handle === null) return;
    this.#handle.close();
    this.#handle = null;
    if (this.#signal !== null) this.#signal.removeEventListener("abort", this.#onAbort);
    process.nextTick(() => this.emit("close"));
  }

  ref() {
    if (this.#handle !== null) this.#handle.ref();
    return this;
  }

  unref() {
    if (this.#handle !== null) this.#handle.unref();
    return this;
  }
}

export function watch(filename, options, listener) {
  if (typeof options === "function") listener = options;
  if (typeof options === "string") options = { encoding: options };
  else if (options === null || typeof options !== "object") options = {};
  const watcher = new FSWatcher();
  watcher._start(filename, options);
  if (typeof listener === "function") watcher.on("change", listener);
  return watcher;
}

class StatWatcher extends EventEmitter {
  #handle = null;
  #bigint;

  constructor(bigint) {
    super();
    this.#bigint = bigint;
  }

  start(filename, persistent, interval) {
    if (this.#handle !== null) return;
    this.#handle = pollNative(filename, interval, persistent, this.#bigint, (current, previous) => {
      if (this.#handle !== null) this.emit("change", current, previous);
    });
  }

  stop() {
    if (this.#handle === null) return;
    this.#handle.close();
    this.#handle = null;
    process.nextTick(() => this.emit("stop"));
  }

  ref() {
    if (this.#handle !== null) this.#handle.ref();
    return this;
  }

  unref() {
    if (this.#handle !== null) this.#handle.unref();
    return this;
  }
}

// statWatchers holds the one StatWatcher of each watched path.
const statWatchers = new Map();

export function watchFile(filename, options, listener) {
  if (options === null || typeof options !== "object") {
    listener = options;
    options = {};
  }
  const path = resolve(filename);
  let watcher = statWatchers.get(path);
  if (watcher === undefined) {
    const persistent = options.persistent === undefined ? true : !!options.persistent;
    watcher = new StatWatcher(!!options.bigint);
    watcher.start(path, persistent, options.interval ?? 5007);
    statWatchers.set(path, watcher);
  }
  watcher.on("change", listener);
  return watcher;
}

export function unwatchFile(filename, listener) {
  const path = resolve(filename);
  const watcher = statWatchers.get(path);
  if (watcher === undefined) return;
  if (typeof listener === "function") watcher.removeListener("change", listener);
  else watcher.removeAllListeners("change");
  if (watcher.listenerCount("change") === 0) {
    watcher.stop();
    statWatchers.delete(path);
  }
}

function abortError(signal) {
  const error = new Error("The operation was aborted", { cause: signal.reason });
  error.name = "AbortError";
  error.code = "ABORT_ERR";
  return error;
}

// promisesWatch is fs/promises watch: events queue between two next()
// calls, up to maxQueue of them.
export async function* promiseswatch(filename, options = {}) {
  let path = getValidatedPath(filename);
  if (typeof path !== "string") path = Buffer.from(path).toString();
  validateObject(options, "options");
  const {
    persistent = true,
    recursive = false,
    encoding = "utf8",
    signal,
    maxQueue = 2048,
    overflow = "ignore",
    ignore,
  } = options;
  validateBoolean(persistent, "options.persistent");
  validateBoolean(recursive, "options.recursive");
  if (signal !== undefined) validateAbortSignal(signal, "options.signal");
  if (!Buffer.isEncoding(encoding)) {
    throw new ERR_INVALID_ARG_VALUE("encoding", encoding, "is invalid encoding");
  }
  validateNumber(maxQueue, "options.maxQueue");
  validateOneOf(overflow, "options.overflow", ["ignore", "error"]);
  if (ignore !== undefined && ignore !== null) validateIgnore(ignore);
  if (signal !== undefined && signal.aborted) throw abortError(signal);

  const queue = [];
  let waiting = null;
  // The event that ended a wait: it was never queued.
  let handed = null;
  let failure = null;
  const wake = () => {
    if (waiting === null) return;
    const resolveWait = waiting;
    waiting = null;
    resolveWait();
  };
  const handle = startWatching(path, { encoding, ignore }, persistent, recursive,
    (eventType, filename) => {
      const event = { __proto__: null, eventType, filename };
      if (waiting !== null) {
        handed = event;
        wake();
      } else if (queue.length < maxQueue) {
        queue.push(event);
      } else if (overflow === "error") {
        failure = makeCodedError(Error, "ERR_FS_WATCH_QUEUE_OVERFLOW",
          `fs.watch() queued more than ${maxQueue} events`);
      } else {
        process.emitWarning("fs.watch maxQueue exceeded");
      }
    },
    (error) => {
      failure = error;
      wake();
    });
  const onAbort = () => wake();
  if (signal !== undefined) signal.addEventListener("abort", onAbort, { once: true });
  try {
    for (;;) {
      if (handed !== null) {
        const event = handed;
        handed = null;
        yield event;
        continue;
      }
      if (signal !== undefined && signal.aborted) throw abortError(signal);
      if (failure !== null) throw failure;
      if (queue.length > 0) {
        yield queue.shift();
        continue;
      }
      await new Promise((resolveWait) => {
        waiting = resolveWait;
      });
    }
  } finally {
    handle.close();
    if (signal !== undefined) signal.removeEventListener("abort", onAbort);
  }
}
