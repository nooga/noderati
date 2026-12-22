package host

const childProcessShim = `import { Buffer } from "node:buffer";
import { callableClass } from "noderati-internal:legacy";
import { getSystemErrorName, inspect, promisify } from "node:util";
import EventEmitter from "node:events";
import { Readable, Writable } from "node:stream";
import { constants as osConstants } from "node:os";
import { codes } from "noderati-internal:errors";
import { validateAbortSignal, validateArray, validateBoolean, validateFunction, validateInt32, validateInteger,
  validateNumber, validateObject, validateOneOf, validateString } from "noderati-internal:validators";
import { channel as dcChannel, tracingChannel as dcTracingChannel } from "diagnostics_channel";
const childProcessChannel = dcChannel("child_process");
const childProcessSpawn = dcTracingChannel("child_process.spawn");

// Argument handling, shell expansion, and the exec/execFile family follow
// Node's own lib/child_process.js; the process work is Go
// (__noderatiSpawn / __noderatiSpawnSync).
const MAX_BUFFER = 1024 * 1024;

const { ERR_CHILD_PROCESS_IPC_REQUIRED, ERR_CHILD_PROCESS_STDIO_MAXBUFFER, ERR_INVALID_ARG_TYPE, ERR_INVALID_ARG_VALUE,
  ERR_IPC_ONE_PIPE, ERR_IPC_SYNC_FORK, ERR_UNKNOWN_SIGNAL } = codes;

class AbortError extends Error {
  constructor(message = "The operation was aborted", options = undefined) {
    super(message, options);
    this.code = "ABORT_ERR";
    this.name = "AbortError";
  }
}

// The checks below are Node's (lib/child_process.js and
// lib/internal/child_process.js), in Node's order.
function validateArgumentNullCheck(arg, propName) {
  if (typeof arg === "string" && arg.includes("\u0000")) {
    throw new ERR_INVALID_ARG_VALUE(propName, arg, "must be a string without null bytes");
  }
}
function validateArgumentsNullCheck(args, propName) {
  for (let i = 0; i < args.length; ++i) validateArgumentNullCheck(args[i], propName + "[" + i + "]");
}
function validateTimeout(timeout) {
  if (timeout != null) validateInteger(timeout, "timeout", 0);
}
function validateMaxBuffer(maxBuffer) {
  if (maxBuffer != null) validateNumber(maxBuffer, "options.maxBuffer", 0);
}
function convertToValidSignal(signal) {
  const signals = osConstants.signals;
  if (typeof signal === "number" && Object.values(signals).includes(signal)) return signal;
  if (typeof signal === "string") {
    const n = signals[signal.toUpperCase()];
    if (n) return n;
  }
  throw new ERR_UNKNOWN_SIGNAL(signal);
}
function sanitizeKillSignal(killSignal) {
  if (typeof killSignal === "string" || typeof killSignal === "number") return convertToValidSignal(killSignal);
  if (killSignal != null) throw new ERR_INVALID_ARG_TYPE("options.killSignal", ["string", "number"], killSignal);
}
// fs's getValidatedPath: a string, Buffer or file: URL without null bytes.
function getValidatedPath(path, name) {
  if (path !== null && typeof path === "object" && typeof path.href === "string" && path.protocol !== undefined) {
    if (path.protocol !== "file:") {
      const err = new TypeError("The URL must be of scheme file");
      err.code = "ERR_INVALID_URL_SCHEME";
      throw err;
    }
    path = decodeURIComponent(path.pathname);
  } else if (Buffer.isBuffer(path) || path instanceof Uint8Array) {
    path = Buffer.from(path).toString();
  } else if (typeof path !== "string") {
    throw new ERR_INVALID_ARG_TYPE(name, ["string", "Buffer", "URL"], path);
  }
  if (path.includes("\u0000")) {
    throw new ERR_INVALID_ARG_VALUE(name, path, "must be a string, Uint8Array, or URL without null bytes");
  }
  return path;
}
function stdioStringToArray(stdio, channel) {
  let options;
  switch (stdio) {
    case "ignore":
    case "overlapped":
    case "pipe": options = [stdio, stdio, stdio]; break;
    case "inherit": options = [0, 1, 2]; break;
    default: throw new ERR_INVALID_ARG_VALUE("stdio", stdio);
  }
  if (channel) options.push(channel);
  return options;
}
// getValidStdio's argument checks; the pipes themselves are Go's.
function validateStdio(stdio, sync) {
  if (typeof stdio === "string") stdio = stdioStringToArray(stdio);
  else if (!Array.isArray(stdio)) throw new ERR_INVALID_ARG_VALUE("stdio", stdio);
  let ipc = false;
  for (let i = 0; i < Math.max(stdio.length, 3); i++) {
    const io = stdio[i] ?? (i < 3 ? "pipe" : "ignore");
    if (io === "ignore" || io === "pipe" || io === "overlapped" || io === "inherit" ||
        (typeof io === "number")) continue;
    if (io === "ipc") {
      if (sync || ipc) throw sync ? new ERR_IPC_SYNC_FORK() : new ERR_IPC_ONE_PIPE();
      ipc = true;
    } else if (typeof io.fd === "number" || typeof io === "object") {
      continue;
    } else if (ArrayBuffer.isView(io) || typeof io === "string") {
      if (!sync) {
        const err = new TypeError("Asynchronous forks do not support Buffer, TypedArray, DataView or string input: " + inspect(io));
        err.code = "ERR_INVALID_SYNC_FORK_INPUT";
        throw err;
      }
    } else {
      throw new ERR_INVALID_ARG_VALUE("stdio", stdio);
    }
  }
}

let emittedDEP0190Already = false;

// normalizeSpawnArguments: (file, args?, options?) with options.shell
// turning the command line into [shell, "-c", line].
function normalizeSpawnArguments(file, args, options) {
  validateString(file, "file");
  validateArgumentNullCheck(file, "file");
  if (file.length === 0) throw new ERR_INVALID_ARG_VALUE("file", file, "cannot be empty");
  if (Array.isArray(args)) {
    args = args.slice();
  } else if (args == null) {
    args = [];
  } else if (typeof args !== "object") {
    throw new ERR_INVALID_ARG_TYPE("args", "object", args);
  } else {
    options = args;
    args = [];
  }
  validateArgumentsNullCheck(args, "args");
  if (options === undefined) options = {};
  else validateObject(options, "options");
  options = { ...options };
  if (options.cwd != null) options.cwd = getValidatedPath(options.cwd, "options.cwd");
  if (options.detached != null) validateBoolean(options.detached, "options.detached");
  if (options.uid != null) validateInt32(options.uid, "options.uid");
  if (options.gid != null) validateInt32(options.gid, "options.gid");
  if (options.shell != null && typeof options.shell !== "boolean" && typeof options.shell !== "string") {
    throw new ERR_INVALID_ARG_TYPE("options.shell", ["boolean", "string"], options.shell);
  }
  if (options.argv0 != null) {
    validateString(options.argv0, "options.argv0");
    validateArgumentNullCheck(options.argv0, "options.argv0");
  }
  if (options.windowsHide != null) validateBoolean(options.windowsHide, "options.windowsHide");
  if (options.windowsVerbatimArguments != null) {
    validateBoolean(options.windowsVerbatimArguments, "options.windowsVerbatimArguments");
  }
  if (options.shell) {
    validateArgumentNullCheck(options.shell, "options.shell");
    if (args.length > 0 && !emittedDEP0190Already) {
      process.emitWarning("Passing args to a child process with shell option true can lead to security " +
        "vulnerabilities, as the arguments are not escaped, only concatenated.", "DeprecationWarning", "DEP0190");
      emittedDEP0190Already = true;
    }
  }
  const env = options.env || process.env;
  for (const key in env) {
    const value = env[key];
    if (value !== undefined) {
      validateArgumentNullCheck(key, "options.env['" + key + "']");
      validateArgumentNullCheck(value, "options.env['" + key + "']");
    }
  }
  if (options.shell) {
    const command = args.length ? [file, ...args].join(" ") : file;
    file = typeof options.shell === "string" ? options.shell : "/bin/sh";
    args = ["-c", command];
  }
  // Without an env option the child gets process.env as it is now, not the
  // environment this process started with.
  return { file, args: args.map(String), options: { ...options, env } };
}

// ChildProcess is Node's class: new ChildProcess() is an unspawned child
// whose spawn(options) takes the internal option shape (file, args with
// argv0 first, envPairs, stdio). Children from spawn/fork/exec are
// instances too; the process plumbing is Go's (__noderatiSpawn fills in
// the object it is given).
export class ChildProcess extends EventEmitter {
  constructor() {
    super();
    this._closesNeeded = 1;
    this._closesGot = 0;
    this.connected = false;
    this.signalCode = null;
    this.exitCode = null;
    this.killed = false;
    this.spawnfile = null;
    this._handle = null;
  }
  spawn(options) {
    validateObject(options, "options");
    validateStdio(options.stdio || "pipe", false);
    validateOneOf(options.serialization, "options.serialization", [undefined, "json", "advanced"]);
    if (options.envPairs !== undefined) validateArray(options.envPairs, "options.envPairs");
    validateString(options.file, "options.file");
    const args = options.args === undefined ? [] : options.args;
    validateArray(args, "options.args");
    const opts = { cwd: options.cwd, detached: options.detached, stdio: options.stdio, windowsHide: options.windowsHide, serialization: options.serialization };
    if (options.envPairs !== undefined) {
      opts.env = {};
      for (const pair of options.envPairs) {
        const s = String(pair), eq = s.indexOf("=");
        if (eq > 0) opts.env[s.slice(0, eq)] = s.slice(eq + 1);
      }
    }
    this.spawnfile = options.file;
    if (childProcessSpawn.hasSubscribers) childProcessSpawn.start.publish({ process: this, options });
    const error = globalThis.__noderatiSpawn(options.file, args.slice(1).map(String), opts, this);
    adoptStdio(this);
    this.spawnargs = args.map(String);
    this._handle = this.pid === undefined ? null : { pid: this.pid };
    if (childProcessSpawn.hasSubscribers) {
      if (error !== undefined) childProcessSpawn.error.publish({ process: this, error });
      else childProcessSpawn.end.publish({ process: this });
    }
    if (error === undefined && childProcessChannel.hasSubscribers) childProcessChannel.publish({ process: this });
    return 0;
  }
  // Only reached on a child that was never spawned (a spawned one has
  // its own kill/ref/unref).
  kill() { return false; }
  ref() {}
  unref() {}
  [Symbol.dispose]() { if (!this.killed) this.kill(); }
}

// paserati#742: a subclass of a class that had defineProperty used on it
// reports the parent's name and length.
Object.defineProperty(ChildProcess, "name", { value: "ChildProcess", configurable: true });
Object.defineProperty(ChildProcess, "length", { value: 0, configurable: true });

function asChildProcess(child) {
  if (child && typeof child === "object" && Object.getPrototypeOf(child) !== ChildProcess.prototype) {
    Object.setPrototypeOf(child, ChildProcess.prototype);
  }
  adoptStdio(child);
  return child;
}

// adoptStdio puts real stream.Readable/Writable objects in front of the
// Go pipe emitters on child.stdin/stdout/stderr (and child.stdio), so
// the child's stdio has Node's stream semantics: readableEnded,
// 'close' after 'end', finished(), async iteration, pipe() backpressure.
// Packages such as execa wait on exactly those.
function adoptReadable(fake) {
  if (fake === null || typeof fake !== "object" || fake instanceof Readable) return fake;
  const r = new Readable({ read() {} });
  fake.on("data", (chunk) => r.push(chunk));
  fake.on("end", () => r.push(null));
  fake.on("error", (e) => r.destroy(typeof e === "string" ? new Error(e) : e));
  return r;
}
function adoptWritable(fake) {
  if (fake === null || typeof fake !== "object" || fake instanceof Writable) return fake;
  const w = new Writable({
    write(chunk, encoding, cb) {
      fake.write(chunk);
      cb();
    },
    final(cb) {
      fake.end();
      cb();
    },
  });
  if (typeof fake.on === "function") fake.on("error", (e) => w.destroy(typeof e === "string" ? new Error(e) : e));
  return w;
}
function adoptStdio(child) {
  if (child === null || typeof child !== "object" || child.__noderatiStdioAdopted) return;
  Object.defineProperty(child, "__noderatiStdioAdopted", { value: true });
  const stdio = Array.isArray(child.stdio) ? child.stdio : null;
  const stdin = adoptWritable(child.stdin);
  const stdout = adoptReadable(child.stdout);
  const stderr = adoptReadable(child.stderr);
  child.stdin = stdin ?? null;
  child.stdout = stdout ?? null;
  child.stderr = stderr ?? null;
  // Node's onexit: the child's stdin goes away with the child.
  if (stdin && typeof child.once === "function") {
    child.once("exit", () => {
      if (!stdin.destroyed) stdin.destroy();
    });
  }
  if (stdio) {
    stdio[0] = child.stdin;
    stdio[1] = child.stdout;
    stdio[2] = child.stderr;
    for (let i = 3; i < stdio.length; i++) {
      if (stdio[i] !== null) {
        stdio[i] = new (process.getBuiltinModule("net").Socket)({ handle: stdio[i], readable: true, writable: true });
      }
    }
  }
}

export function spawn(file, args, spawnOptions) {
  const n = normalizeSpawnArguments(file, args, spawnOptions);
  const options = n.options;
  validateTimeout(options.timeout);
  validateAbortSignal(options.signal, "options.signal");
  const killSignal = sanitizeKillSignal(options.killSignal);
  validateStdio(options.stdio || "pipe", false);
  validateOneOf(options.serialization, "options.serialization", [undefined, "json", "advanced"]);
  const child = startChild(n);
  watchChild(child, options, killSignal);
  return child;
}

// watchChild applies spawn's timeout and signal options as Node's spawn
// does: kill with killSignal; an abort also emits an AbortError.
function watchChild(child, options, killSignal) {
  if (options.timeout > 0) {
    let timeoutId = setTimeout(() => {
      if (timeoutId) {
        try {
          child.kill(killSignal);
        } catch (err) {
          child.emit("error", err);
        }
        timeoutId = null;
      }
    }, options.timeout);
    child.once("exit", () => {
      if (timeoutId) {
        clearTimeout(timeoutId);
        timeoutId = null;
      }
    });
  }
  if (options.signal) {
    const signal = options.signal;
    const onAbort = () => {
      try {
        if (child.kill(killSignal)) child.emit("error", new AbortError(undefined, { cause: signal.reason }));
      } catch (err) {
        child.emit("error", err);
      }
    };
    if (signal.aborted) {
      process.nextTick(onAbort);
    } else {
      signal.addEventListener("abort", onAbort, { once: true });
      child.once("exit", () => signal.removeEventListener("abort", onAbort));
    }
  }
}

function startChild(n) {
  if (!childProcessSpawn.hasSubscribers && !childProcessChannel.hasSubscribers) {
    return asChildProcess(globalThis.__noderatiSpawn(n.file, n.args, n.options));
  }
  // Published as Node's ChildProcess.prototype.spawn does, around the
  // start of the process.
  const child = new ChildProcess();
  const options = { ...n.options, file: n.file, args: [n.file, ...n.args] };
  child.spawnfile = n.file;
  if (childProcessSpawn.hasSubscribers) childProcessSpawn.start.publish({ process: child, options });
  const error = globalThis.__noderatiSpawn(n.file, n.args, n.options, child);
  adoptStdio(child);
  child.spawnargs = options.args.map(String);
  if (childProcessSpawn.hasSubscribers) {
    if (error !== undefined) childProcessSpawn.error.publish({ process: child, error });
    else childProcessSpawn.end.publish({ process: child });
  }
  if (error === undefined && childProcessChannel.hasSubscribers) childProcessChannel.publish({ process: child });
  return child;
}

function errnoException(code, errno, syscall) {
  const err = new Error(syscall + " " + code);
  err.errno = errno;
  err.code = code;
  err.syscall = syscall;
  return err;
}

export function spawnSync(file, args, options) {
  const n = normalizeSpawnArguments(file, args, options);
  const opts = { maxBuffer: MAX_BUFFER, ...n.options };
  validateTimeout(opts.timeout);
  validateMaxBuffer(opts.maxBuffer);
  opts.killSignal = sanitizeKillSignal(opts.killSignal);
  validateStdio(opts.stdio || "pipe", true);
  if (opts.input !== undefined && opts.input !== null && typeof opts.input !== "string" && !ArrayBuffer.isView(opts.input)) {
    throw new ERR_INVALID_ARG_TYPE("options.stdio[0]", ["Buffer", "TypedArray", "DataView", "string"], opts.input);
  }
  const raw = globalThis.__noderatiSpawnSync(n.file, n.args, opts);
  const result = {};
  if (raw.errorCode) {
    const err = errnoException(raw.errorCode, raw.errno, "spawnSync " + n.file);
    err.path = n.file;
    err.spawnargs = n.args;
    result.error = err;
  }
  let output = raw.output;
  if (output && opts.encoding && opts.encoding !== "buffer") {
    output = output.map((b) => (b ? b.toString(opts.encoding) : b));
  }
  result.status = raw.status;
  result.signal = raw.signal;
  result.output = output;
  result.pid = raw.pid;
  result.stdout = output ? output[1] : undefined;
  result.stderr = output ? output[2] : undefined;
  return result;
}

function checkExecSyncError(ret, args, cmd) {
  let err;
  if (ret.error) {
    err = ret.error;
    Object.assign(err, ret);
  } else if (ret.status !== 0) {
    let msg = "Command failed: " + (cmd || args.join(" "));
    if (ret.stderr && ret.stderr.length > 0) msg += "\n" + ret.stderr.toString();
    err = Object.assign(new Error(msg), ret);
  }
  return err;
}

export function execFileSync(file, args, options) {
  const n = normalizeSpawnArguments(file, args, options);
  const inheritStderr = !n.options.stdio;
  const ret = spawnSync(n.file, n.args, n.options);
  if (inheritStderr && ret.stderr) process.stderr.write(ret.stderr);
  const err = checkExecSyncError(ret, [n.options.argv0 || file, ...(Array.isArray(args) ? args : [])]);
  if (err) throw err;
  return ret.stdout;
}

function normalizeExecArgs(command, options, callback) {
  validateString(command, "command");
  validateArgumentNullCheck(command, "command");
  if (typeof options === "function") {
    callback = options;
    options = undefined;
  }
  options = { ...options };
  options.shell = typeof options.shell === "string" ? options.shell : true;
  return { file: command, options, callback };
}

export function execSync(command, options) {
  const opts = normalizeExecArgs(command, options, null);
  const inheritStderr = !opts.options.stdio;
  const ret = spawnSync(opts.file, opts.options);
  if (inheritStderr && ret.stderr) process.stderr.write(ret.stderr);
  const err = checkExecSyncError(ret, undefined, command);
  if (err) throw err;
  return ret.stdout;
}

export function execFile(file, args, options, callback) {
  if (typeof args === "function") {
    callback = args;
    args = [];
    options = undefined;
  } else if (args != null && !Array.isArray(args) && typeof args === "object") {
    callback = options;
    options = args;
    args = [];
  } else if (typeof options === "function") {
    callback = options;
    options = undefined;
  }
  if (args == null) args = [];
  if (typeof options !== "function" && options != null) validateObject(options, "options");
  if (typeof options === "function") options = undefined;
  if (callback != null) validateFunction(callback, "callback");
  if (options != null && options.argv0 != null) {
    validateString(options.argv0, "options.argv0");
    validateArgumentNullCheck(options.argv0, "options.argv0");
  }
  options = { encoding: "utf8", timeout: 0, maxBuffer: MAX_BUFFER, killSignal: "SIGTERM", cwd: null, env: null, shell: false, ...options };
  validateTimeout(options.timeout);
  validateMaxBuffer(options.maxBuffer);
  options.killSignal = sanitizeKillSignal(options.killSignal);

  const child = spawn(file, args, {
    cwd: options.cwd, env: options.env, gid: options.gid, shell: options.shell, signal: options.signal, uid: options.uid,
    detached: options.detached, stdio: options.stdio,
  });

  const encoding = options.encoding !== "buffer" && Buffer.isEncoding(options.encoding) ? options.encoding : null;
  const _stdout = [];
  const _stderr = [];
  let stdoutLen = 0;
  let stderrLen = 0;
  let killed = false;
  let exited = false;
  let timeoutId;
  let ex = null;
  let cmd = file;

  function exithandler(code, signal) {
    if (exited) return;
    exited = true;
    if (timeoutId) {
      clearTimeout(timeoutId);
      timeoutId = null;
    }
    if (!callback) return;
    // A stream the caller set an encoding on yields strings.
    const stdout = encoding || child.stdout?.readableEncoding ? _stdout.join("") : Buffer.concat(_stdout);
    const stderr = encoding || child.stderr?.readableEncoding ? _stderr.join("") : Buffer.concat(_stderr);
    if (!ex && code === 0 && signal === null) {
      callback(null, stdout, stderr);
      return;
    }
    if (args.length) cmd += " " + args.join(" ");
    if (!ex) {
      ex = new Error("Command failed: " + cmd + "\n" + stderr);
      ex.code = code < 0 ? getSystemErrorName(code) : code;
      ex.killed = child.killed || killed;
      ex.signal = signal;
    }
    ex.cmd = cmd;
    callback(ex, stdout, stderr);
  }
  function errorhandler(e) {
    ex = e;
    if (child.stdout) child.stdout.destroy();
    if (child.stderr) child.stderr.destroy();
    exithandler();
  }
  function kill() {
    if (child.stdout) child.stdout.destroy();
    if (child.stderr) child.stderr.destroy();
    killed = true;
    try {
      child.kill(options.killSignal);
    } catch (e) {
      ex = e;
      exithandler();
    }
  }
  if (options.timeout > 0) {
    timeoutId = setTimeout(() => {
      kill();
      timeoutId = null;
    }, options.timeout);
  }
  function collect(stream, chunks, which) {
    if (!stream) return;
    if (encoding) stream.setEncoding(encoding);
    stream.on("data", (chunk) => {
      if (options.maxBuffer === Infinity) {
        chunks.push(chunk);
        return;
      }
      const enc = stream.readableEncoding;
      const length = enc ? Buffer.byteLength(chunk, enc) : chunk.length;
      const total = which === "stdout" ? (stdoutLen += length) : (stderrLen += length);
      if (total > options.maxBuffer) {
        chunks.push(chunk.slice(0, options.maxBuffer - (total - length)));
        ex = new ERR_CHILD_PROCESS_STDIO_MAXBUFFER(which);
        kill();
      } else {
        chunks.push(chunk);
      }
    });
  }
  collect(child.stdout, _stdout, "stdout");
  collect(child.stderr, _stderr, "stderr");
  child.on("close", exithandler);
  child.on("error", errorhandler);
  return child;
}

export function exec(command, options, callback) {
  const opts = normalizeExecArgs(command, options, callback);
  return execFile(opts.file, opts.options, opts.callback);
}

// util.promisify(exec/execFile) resolves { stdout, stderr } and attaches
// both to the rejection error, as Node's customPromiseExecFunction does.
function customPromiseExecFunction(orig) {
  return (...args) => {
    let resolve, reject;
    const promise = new Promise((res, rej) => {
      resolve = res;
      reject = rej;
    });
    promise.child = orig(...args, (err, stdout, stderr) => {
      if (err !== null) {
        err.stdout = stdout;
        err.stderr = stderr;
        reject(err);
      } else {
        resolve({ stdout, stderr });
      }
    });
    return promise;
  };
}
Object.defineProperty(exec, promisify.custom, { enumerable: false, value: customPromiseExecFunction(exec) });
Object.defineProperty(execFile, promisify.custom, { enumerable: false, value: customPromiseExecFunction(execFile) });

// fork(modulePath, [args], [options]) - real Node's own argument
// handling (lib/child_process.js): spawn process.execPath with
// [...execArgv, modulePath, ...args] and an IPC channel; stdio defaults
// to "inherit" ("pipe" with silent: true).
export function fork(modulePath, args, options) {
  modulePath = getValidatedPath(modulePath, "modulePath");
  if (args == null) {
    args = [];
  } else if (typeof args === "object" && !Array.isArray(args)) {
    options = args;
    args = [];
  } else {
    validateArray(args, "args");
  }
  if (options != null) validateObject(options, "options");
  options = { ...options, shell: false };
  options.execPath ||= process.execPath;
  validateArgumentNullCheck(options.execPath, "options.execPath");
  const execArgv = options.execArgv || process.execArgv;
  validateArgumentsNullCheck(execArgv, "options.execArgv");
  if (options.stdio === undefined) options.stdio = options.silent ? "pipe" : "inherit";
  let stdio;
  if (typeof options.stdio === "string") {
    stdio = stdioStringToArray(options.stdio, "ipc");
  } else if (!Array.isArray(options.stdio)) {
    stdio = stdioStringToArray(options.silent ? "pipe" : "inherit", "ipc");
    options.stdio = options.silent ? "pipe" : "inherit";
  } else if (!options.stdio.includes("ipc")) {
    throw new ERR_CHILD_PROCESS_IPC_REQUIRED("options.stdio");
  } else {
    stdio = options.stdio;
  }
  const argv = [...execArgv, modulePath, ...args.map(String)];
  // The rest of spawn's checks, as Node's fork goes through spawn.
  const n = normalizeSpawnArguments(options.execPath, argv, options);
  validateTimeout(options.timeout);
  validateAbortSignal(options.signal, "options.signal");
  const killSignal = sanitizeKillSignal(options.killSignal);
  validateStdio(stdio, false);
  validateOneOf(options.serialization, "options.serialization", [undefined, "json", "advanced"]);
  n.options.stdio = stdio;
  const child = startChild(n);
  watchChild(child, options, killSignal);
  return child;
}

// Node's ChildProcess is a function: callable without new.
ChildProcess = callableClass(ChildProcess);

export default { ChildProcess, spawn, spawnSync, fork, exec, execSync, execFile, execFileSync };
`

func declareChildProcess() {
	registerJSShim("noderati-internal:ipc", ipcShim)
	registerJSShim("child_process", childProcessShim)
}
