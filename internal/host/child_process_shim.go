package host

const childProcessShim = `import { Buffer } from "node:buffer";
import { callableClass } from "noderati-internal:legacy";
import { promisify } from "node:util";
import EventEmitter from "node:events";
import { Readable, Writable } from "node:stream";
import { channel as dcChannel, tracingChannel as dcTracingChannel } from "diagnostics_channel";
const childProcessChannel = dcChannel("child_process");
const childProcessSpawn = dcTracingChannel("child_process.spawn");

// Argument handling, shell expansion, and the exec/execFile family follow
// Node's own lib/child_process.js; the process work is Go
// (__noderatiSpawn / __noderatiSpawnSync).
const MAX_BUFFER = 1024 * 1024;

function invalidArgType(name, expected, actual) {
  const err = new TypeError('The "' + name + '" argument must be ' + expected + "." + receivedOf(actual));
  err.code = "ERR_INVALID_ARG_TYPE";
  return err;
}
function receivedOf(v) {
  if (v == null) return " Received " + v;
  if (typeof v === "function") return " Received function " + (v.name || "<anonymous>");
  if (typeof v === "object") return " Received an instance of " + ((v.constructor && v.constructor.name) || "Object");
  return " Received type " + typeof v + " (" + (typeof v === "string" ? "'" + v + "'" : String(v)) + ")";
}

// normalizeSpawnArguments: (file, args?, options?) with options.shell
// turning the command line into [shell, "-c", line].
function normalizeSpawnArguments(file, args, options) {
  if (typeof file !== "string") throw invalidArgType("file", "of type string", file);
  if (file.length === 0) {
    const err = new TypeError("The argument 'file' cannot be empty. Received ''");
    err.code = "ERR_INVALID_ARG_VALUE";
    throw err;
  }
  if (Array.isArray(args)) {
    args = args.slice();
  } else if (args == null) {
    args = [];
  } else if (typeof args !== "object") {
    throw invalidArgType("args", "of type object", args);
  } else {
    options = args;
    args = [];
  }
  if (options === undefined) options = {};
  else if (options === null || typeof options !== "object") throw invalidArgType("options", "of type object", options);
  options = { ...options };
  if (options.shell) {
    const command = args.length ? [file, ...args].join(" ") : file;
    file = typeof options.shell === "string" ? options.shell : "/bin/sh";
    args = ["-c", command];
  }
  return { file, args: args.map(String), options };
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
    if (options === null || typeof options !== "object") throw invalidArgType("options", "of type object", options);
    if (typeof options.file !== "string") {
      const err = new TypeError('The "options.file" property must be of type string.' + receivedOf(options.file));
      err.code = "ERR_INVALID_ARG_TYPE";
      throw err;
    }
    const args = options.args === undefined ? [] : options.args;
    if (!Array.isArray(args)) {
      const err = new TypeError('The "options.args" property must be an instance of Array.' + receivedOf(args));
      err.code = "ERR_INVALID_ARG_TYPE";
      throw err;
    }
    const opts = { cwd: options.cwd, detached: options.detached, stdio: options.stdio, windowsHide: options.windowsHide };
    if (options.envPairs !== undefined) {
      if (!Array.isArray(options.envPairs)) {
        const err = new TypeError('The "options.envPairs" property must be an instance of Array.' + receivedOf(options.envPairs));
        err.code = "ERR_INVALID_ARG_TYPE";
        throw err;
      }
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
  }
}

export function spawn(file, args, spawnOptions) {
  const n = normalizeSpawnArguments(file, args, spawnOptions);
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
  if (opts.input !== undefined && opts.input !== null && typeof opts.input !== "string" && !ArrayBuffer.isView(opts.input)) {
    throw invalidArgType("options.stdio[0]", "of type string or an instance of Buffer, TypedArray, or DataView", opts.input);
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
  if (typeof command !== "string") throw invalidArgType("command", "of type string", command);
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
  if (callback !== undefined && callback !== null && typeof callback !== "function") {
    throw invalidArgType("callback", "of type function", callback);
  }
  options = { encoding: "utf8", timeout: 0, maxBuffer: MAX_BUFFER, killSignal: "SIGTERM", cwd: null, env: null, shell: false, ...options };

  const child = spawn(file, args, {
    cwd: options.cwd, env: options.env, shell: options.shell, detached: options.detached, stdio: options.stdio,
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
    const stdout = encoding ? _stdout.join("") : Buffer.concat(_stdout);
    const stderr = encoding ? _stderr.join("") : Buffer.concat(_stderr);
    if (!ex && code === 0 && signal === null) {
      callback(null, stdout, stderr);
      return;
    }
    if (args.length) cmd += " " + args.join(" ");
    if (!ex) {
      ex = new Error("Command failed: " + cmd + "\n" + stderr);
      ex.code = code;
      ex.killed = child.killed || killed;
      ex.signal = signal;
    }
    ex.cmd = cmd;
    callback(ex, stdout, stderr);
  }
  function errorhandler(e) {
    ex = e;
    exithandler();
  }
  function kill() {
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
      const length = typeof chunk === "string" ? Buffer.byteLength(chunk, encoding) : chunk.length;
      const total = (which === "stdout" ? (stdoutLen += length) : (stderrLen += length));
      if (total > options.maxBuffer) {
        const truncatedLen = options.maxBuffer - (total - length);
        chunks.push(chunk.slice(0, truncatedLen));
        ex = new RangeError(which + " maxBuffer length exceeded");
        ex.code = "ERR_CHILD_PROCESS_STDIO_MAXBUFFER";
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
  if (modulePath && typeof modulePath === "object" && typeof modulePath.href === "string") {
    modulePath = decodeURIComponent(new URL(modulePath.href).pathname);
  }
  if (typeof modulePath !== "string") {
    const err = new TypeError('The "modulePath" argument must be of type string');
    err.code = "ERR_INVALID_ARG_TYPE";
    throw err;
  }
  if (args == null) {
    args = [];
  } else if (typeof args === "object" && !Array.isArray(args)) {
    options = args;
    args = [];
  }
  options = { ...options };
  const execPath = options.execPath || process.execPath;
  const execArgv = options.execArgv || process.execArgv;
  if (options.stdio === undefined) options.stdio = options.silent ? "pipe" : "inherit";
  if (Array.isArray(options.stdio) && !options.stdio.includes("ipc")) {
    const err = new Error("Forked processes must have an IPC channel, missing value 'ipc' in options.stdio");
    err.code = "ERR_CHILD_PROCESS_IPC_REQUIRED";
    throw err;
  }
  const argv = [...execArgv, modulePath, ...args.map(String)];
  return asChildProcess(globalThis.__noderatiFork(execPath, argv, options));
}

// Node's ChildProcess is a function: callable without new.
ChildProcess = callableClass(ChildProcess);

export default { ChildProcess, spawn, spawnSync, fork, exec, execSync, execFile, execFileSync };
`

func declareChildProcess() {
	registerJSShim("child_process", childProcessShim)
}
