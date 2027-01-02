package host

import (
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// fs_shim.go: the parts of node:fs and node:fs/promises written in JS on
// top of the Go-backed calls - Dir/opendir, cp, exists, appendFile,
// mkdtempDisposable, openAsBlob, Utf8Stream, and the whole promise API
// beyond the original handful (FileHandle included). Streams live in a
// separate shim (fs_streams_shim.go) so using any of these doesn't pay for
// loading node:stream. Both load lazily, on first use of one of their
// exports (installLazyJSExports).

const fsExtraShim = `import fs, { Dir as DirForward, Utf8Stream as Utf8StreamForward } from "fs";
import { EventEmitter } from "events";
import { resolve as resolvePath, dirname, join } from "path";
import { codes } from "noderati-internal:errors";
import { validateFunction, validateInteger } from "noderati-internal:validators";
import { validatePosition } from "noderati-internal:fs-validate";

const constants = { errno: { EEXIST: 17, ENOTDIR: 20, EISDIR: 21, EINVAL: 22 } };
const kFd = Symbol("kFd");
// A FileHandle counts who is using its fd: itself until close(), each
// operation in flight, and each stream made on it. The fd is closed when
// the count drops to zero.
const kRefs = Symbol("kRefs");
const kRef = Symbol("kRef");
const kUnref = Symbol("kUnref");
const kClosing = Symbol("kClosing");
const kClosed = Symbol("kClosed");
const kLocked = Symbol("kLocked");
// What fs.ReadStream and fs.WriteStream ask a FileHandle for.
const kStreamFs = Symbol.for("noderati.fs.streamFs");
const kTransferred = Symbol("kTransferred");
const messaging = globalThis.__noderatiMessaging;
const kDirPath = Symbol("kDirPath");
const kDirEntries = Symbol("kDirEntries");
const kDirClosed = Symbol("kDirClosed");
const kDirPending = Symbol("kDirPending");

// linkLazyClass splices the placeholder prototypes of fs's lazy
// named-export forwarders (fs_shim.go installLazyJSClasses) into cls's
// prototype chain, so instanceof against the forwarder works.
function linkLazyClass(cls, ...forwards) {
  let proto = cls.prototype;
  for (const f of forwards) {
    if (typeof f !== "function" || f === cls) continue;
    const fp = f.prototype;
    if (!fp || typeof fp !== "object" || fp === cls.prototype) continue;
    Object.setPrototypeOf(fp, Object.getPrototypeOf(proto));
    Object.setPrototypeOf(proto, fp);
    proto = fp;
  }
}
function nextTick(fn, ...args) { process.nextTick(() => fn(...args)); }
function maybeCallback(cb) {
  validateFunction(cb, "cb");
  return cb;
}
// callbackify runs a synchronous body and reports to a Node-style
// callback on the next tick.
function callbackify(body, args) {
  const cb = maybeCallback(args[args.length - 1]);
  let res, err = null;
  try { res = body(...args.slice(0, -1)); } catch (e) { err = e; }
  nextTick(() => err ? cb(err) : res === undefined ? cb(null) : cb(null, res));
}
function codeError(Ctor, code, message, props) {
  const err = new Ctor(message);
  err.code = code;
  if (props) Object.assign(err, props);
  return err;
}
function abortError(signal) {
  const err = new Error("The operation was aborted");
  err.name = "AbortError";
  err.code = "ABORT_ERR";
  if (signal && signal.reason !== undefined) err.cause = signal.reason;
  return err;
}
function toPath(p) {
  if (p && typeof p === "object" && typeof p.href === "string" && p.protocol === "file:") {
    return decodeURIComponent(p.pathname);
  }
  return Buffer.isBuffer(p) ? p.toString() : p;
}

// ---------- callback-only additions ----------

export function exists(path, cb) {
  maybeCallback(cb);
  let ok = false;
  try { ok = fs.existsSync(path); } catch {}
  nextTick(cb, ok);
}

function encodingOf(options, def) {
  if (typeof options === "string") return options;
  if (options && options.encoding) return options.encoding;
  return def;
}
function toBuffer(data, encoding) {
  if (typeof data === "string") return Buffer.from(data, encoding || "utf8");
  if (Buffer.isBuffer(data)) return data;
  if (ArrayBuffer.isView(data)) return Buffer.from(data.buffer, data.byteOffset, data.byteLength);
  return Buffer.from(String(data), encoding || "utf8");
}
// validateStringAfterArrayBufferView(data, "data"): what FileHandle.writeFile
// accepts as data, or as a chunk of an iterable.
function checkWriteData(data) {
  if (typeof data === "string" || ArrayBuffer.isView(data)) return;
  const received = data === null || data === undefined ? String(data)
    : typeof data === "object" || typeof data === "function"
      ? "an instance of " + ((data.constructor && data.constructor.name) || "Object")
      : "type " + typeof data + " (" + String(data) + ")";
  throw codeError(TypeError, "ERR_INVALID_ARG_TYPE",
    'The "data" argument must be of type string or an instance of Buffer, TypedArray, or DataView. Received ' + received);
}
function writeAll(fd, buf, position) {
  let off = 0;
  while (off < buf.length) {
    const n = fs.writeSync(fd, buf, off, buf.length - off, position == null ? null : position + off);
    off += n;
  }
  return off;
}
// call runs a callback-style fs function and is a promise for its result.
function call(name, ...args) {
  return new Promise((resolve, reject) => {
    fs[name](...args, (err, value) => { if (err) reject(err); else resolve(value); });
  });
}
async function writeAllAsync(fd, buf) {
  let off = 0;
  while (off < buf.length) off += await call("write", fd, buf, off, buf.length - off, null);
}
// ---------- Dir ----------

function dirClosedError() {
  return new codes.ERR_DIR_CLOSED();
}

// checkDir: Dir's methods want a Dir as this.
function checkDir(dir) {
  if (dir === null || typeof dir !== "object" || dir[kDirEntries] === undefined) {
    throw new codes.ERR_INVALID_THIS("Dir");
  }
}

// The sync methods refuse while an asynchronous one is under way.
function checkIdle(dir) {
  if (dir[kDirPending] > 0) throw new codes.ERR_DIR_CONCURRENT_OPERATION();
}

export class Dir {
  constructor(handle, path) {
    // Node's takes the native directory handle; here its entries.
    if (handle == null) throw new codes.ERR_MISSING_ARGS("handle");
    this[kDirEntries] = handle;
    this[kDirClosed] = false;
    this[kDirPending] = 0;
    this[kDirPath] = path;
  }
  get path() {
    checkDir(this);
    return this[kDirPath];
  }
  readSync() {
    checkDir(this);
    if (this[kDirClosed]) throw dirClosedError();
    checkIdle(this);
    return this[kDirEntries].length ? this[kDirEntries].shift() : null;
  }
  read(cb) {
    if (cb === undefined) {
      return new Promise((resolve, reject) => this.read((err, ent) => (err ? reject(err) : resolve(ent))));
    }
    checkDir(this);
    maybeCallback(cb);
    if (this[kDirClosed]) throw dirClosedError();
    const ent = this[kDirEntries].length ? this[kDirEntries].shift() : null;
    this[kDirPending]++;
    nextTick(() => {
      this[kDirPending]--;
      cb(null, ent);
    });
  }
  closeSync() {
    checkDir(this);
    if (this[kDirClosed]) throw dirClosedError();
    checkIdle(this);
    this[kDirClosed] = true;
    this[kDirEntries] = [];
  }
  close(cb) {
    if (cb === undefined) {
      return new Promise((resolve, reject) => this.close((err) => (err ? reject(err) : resolve())));
    }
    checkDir(this);
    maybeCallback(cb);
    const err = this[kDirClosed] ? dirClosedError() : null;
    this[kDirClosed] = true;
    this[kDirEntries] = [];
    nextTick(() => cb(err));
  }
  async *entries() {
    try {
      for (;;) {
        const ent = await this.read();
        if (ent === null) break;
        yield ent;
      }
    } finally {
      if (!this[kDirClosed]) await this.close();
    }
  }
  [Symbol.asyncIterator]() { return this.entries(); }
  [Symbol.dispose]() { if (!this[kDirClosed]) this.closeSync(); }
  async [Symbol.asyncDispose]() { if (!this[kDirClosed]) this.closeSync(); }
}

function opendirImpl(path, options) {
  path = toPath(path);
  const opts = typeof options === "string" ? { encoding: options } : (options || {});
  let entries;
  try {
    entries = fs.readdirSync(path, { withFileTypes: true, recursive: !!opts.recursive });
  } catch (e) {
    // Real Node reports opendir failures without the path.
    if (e && e.syscall === "scandir") {
      const msg = String(e.message).replace(/, scandir .*$/, ", opendir");
      const err = new Error(msg);
      err.errno = e.errno; err.code = e.code; err.syscall = "opendir";
      throw err;
    }
    throw e;
  }
  return new Dir(entries, path);
}
export function opendirSync(path, options) { return opendirImpl(path, options); }
export function opendir(path, ...rest) { callbackify((p, o) => opendirImpl(p, o), [path, ...rest]); }

// ---------- cp ----------

// cp fails with the shape of Node's SystemError:
// "<what>: cp returned <errno name> (<detail>) <path>".
const cpFailures = {
  ERR_FS_CP_DIR_TO_NON_DIR: ["Cannot overwrite non-directory with directory", "EISDIR"],
  ERR_FS_CP_NON_DIR_TO_DIR: ["Cannot overwrite directory with non-directory", "ENOTDIR"],
  ERR_FS_CP_EEXIST: ["Target already exists", "EEXIST"],
  ERR_FS_CP_EINVAL: ["Invalid src or dest", "EINVAL"],
  ERR_FS_CP_FIFO_PIPE: ["Cannot copy a FIFO pipe", "EINVAL"],
  ERR_FS_CP_SOCKET: ["Cannot copy a socket file", "EINVAL"],
  ERR_FS_CP_UNKNOWN: ["Cannot copy an unknown file type", "EINVAL"],
  ERR_FS_CP_SYMLINK_TO_SUBDIRECTORY: ["Cannot overwrite symlink in subdirectory of self", "EINVAL"],
  ERR_FS_EISDIR: ["Path is a directory", "EISDIR"],
};
function cpError(code, detail, path) {
  const [what, name] = cpFailures[code];
  const errno = -(constants.errno[name]);
  const message = what + ": cp returned " + name + " (" + detail + ") " + path;
  const err = codeError(Error, code, message, { errno, syscall: "cp", path, info: { code: name, message: detail, path, syscall: "cp", errno: -errno } });
  Object.defineProperty(err, "name", { value: "SystemError", enumerable: false, writable: true, configurable: true });
  return err;
}
// isSrcSubdir reports that dest is src or lies under it.
function isSrcSubdir(src, dest) {
  const s = resolvePath(src).split("/").filter(Boolean);
  const d = resolvePath(dest).split("/").filter(Boolean);
  return s.every((part, i) => d[i] === part);
}
function statOrNull(path, opts) {
  try {
    return opts.dereference ? fs.statSync(path) : fs.lstatSync(path);
  } catch (e) {
    if (e.code === "ENOENT") return null;
    throw e;
  }
}
const sameFile = (a, b) => a.ino === b.ino && a.dev === b.dev;

// cpFilter yields what the filter returned, which the sync driver refuses
// if it is a promise and the async driver awaits.
function* cpFilter(src, dest, opts) {
  return !opts.filter || (yield opts.filter(src, dest));
}

// cpGen holds cp's logic once for cpSync, cp and fs.promises.cp.
function* cpGen(src, dest, opts) {
  src = toPath(src); dest = toPath(dest);
  if (!(yield* cpFilter(src, dest, opts))) return;
  const srcStat = opts.dereference ? fs.statSync(src) : fs.lstatSync(src);
  const destStat = statOrNull(dest, opts);
  checkPair(srcStat, destStat, src, dest);
  // A link somewhere above dest can lead back into src.
  for (let parent = dirname(resolvePath(dest)); parent !== dirname(resolvePath(src)) && parent !== dirname(parent); parent = dirname(parent)) {
    let st = null;
    try { st = fs.statSync(parent); } catch (e) { if (e.code !== "ENOENT") throw e; }
    if (st && sameFile(st, srcStat)) throw cpError("ERR_FS_CP_EINVAL", "cannot copy " + src + " to a subdirectory of self " + dest, dest);
  }
  if (!fs.existsSync(dirname(dest))) fs.mkdirSync(dirname(dest), { recursive: true });
  yield* cpEntry(srcStat, destStat, src, dest, opts);
}
function checkPair(srcStat, destStat, src, dest) {
  if (destStat) {
    if (sameFile(srcStat, destStat)) throw cpError("ERR_FS_CP_EINVAL", "src and dest cannot be the same", dest);
    if (srcStat.isDirectory() && !destStat.isDirectory()) {
      throw cpError("ERR_FS_CP_DIR_TO_NON_DIR", "cannot overwrite non-directory " + dest + " with directory " + src, dest);
    }
    if (!srcStat.isDirectory() && destStat.isDirectory()) {
      throw cpError("ERR_FS_CP_NON_DIR_TO_DIR", "cannot overwrite directory " + dest + " with non-directory " + src, dest);
    }
  }
  if (srcStat.isDirectory() && isSrcSubdir(src, dest)) {
    throw cpError("ERR_FS_CP_EINVAL", "cannot copy " + src + " to a subdirectory of self " + dest, dest);
  }
}
function* cpEntry(srcStat, destStat, src, dest, opts) {
  if (srcStat.isDirectory()) {
    if (!opts.recursive) throw cpError("ERR_FS_EISDIR", src + " is a directory (not copied)", src);
    if (destStat && opts.errorOnExist && !opts.force) {
      throw cpError("ERR_FS_CP_EEXIST", dest + " already exists", dest);
    }
    if (!destStat) fs.mkdirSync(dest);
    for (const name of fs.readdirSync(src)) {
      const from = join(src, name), to = join(dest, name);
      if (!(yield* cpFilter(from, to, opts))) continue;
      const fromStat = opts.dereference ? fs.statSync(from) : fs.lstatSync(from);
      const toStat = statOrNull(to, opts);
      checkPair(fromStat, toStat, from, to);
      yield* cpEntry(fromStat, toStat, from, to, opts);
    }
    // Set last, so that a read-only directory can still be filled.
    if (!destStat) fs.chmodSync(dest, srcStat.mode & 0o7777);
    return;
  }
  if (srcStat.isSymbolicLink()) return cpLink(src, dest, destStat, opts);
  if (srcStat.isSocket()) throw cpError("ERR_FS_CP_SOCKET", "cannot copy a socket file " + src, src);
  if (srcStat.isFIFO()) throw cpError("ERR_FS_CP_FIFO_PIPE", "cannot copy a FIFO pipe " + src, src);
  if (!srcStat.isFile() && !srcStat.isCharacterDevice() && !srcStat.isBlockDevice()) {
    throw cpError("ERR_FS_CP_UNKNOWN", "cannot copy an unknown file type " + src, src);
  }
  if (destStat) {
    if (opts.force) fs.unlinkSync(dest);
    else if (opts.errorOnExist) throw cpError("ERR_FS_CP_EEXIST", dest + " already exists", dest);
    else return;
  }
  fs.copyFileSync(src, dest, opts.mode);
  if (opts.preserveTimestamps) {
    if (!(srcStat.mode & 0o200)) fs.chmodSync(dest, srcStat.mode | 0o200);
    // Copying read the source, which may have moved its access time.
    const after = fs.statSync(src);
    fs.utimesSync(dest, after.atime, after.mtime);
  }
  fs.chmodSync(dest, srcStat.mode & 0o7777);
}
function cpLink(src, dest, destStat, opts) {
  let target = fs.readlinkSync(src);
  if (!opts.verbatimSymlinks) target = resolvePath(dirname(src), target);
  if (destStat) {
    let current;
    try { current = fs.readlinkSync(dest); } catch (e) {
      // dest is not a link: making one there fails with EEXIST.
      if (e.code !== "EINVAL" && e.code !== "UNKNOWN") throw e;
      fs.symlinkSync(target, dest);
      return;
    }
    current = resolvePath(dirname(dest), current);
    let isDir = false;
    try { isDir = fs.statSync(src).isDirectory(); } catch {}
    if (isDir && isSrcSubdir(target, current)) {
      throw cpError("ERR_FS_CP_EINVAL", "cannot copy " + target + " to a subdirectory of self " + current, dest);
    }
    if (isDir && isSrcSubdir(current, target)) {
      throw cpError("ERR_FS_CP_SYMLINK_TO_SUBDIRECTORY", "cannot overwrite " + current + " with " + target, dest);
    }
    fs.unlinkSync(dest);
  }
  fs.symlinkSync(target, dest);
}
function cpOptions(options) {
  if (options !== undefined && (options === null || typeof options !== "object")) {
    throw codeError(TypeError, "ERR_INVALID_ARG_TYPE", 'The "options" argument must be of type object.' + " Received " + (options === null ? "null" : "type " + typeof options));
  }
  const opts = Object.assign({ dereference: false, errorOnExist: false, force: true, preserveTimestamps: false, recursive: false, verbatimSymlinks: false, mode: 0 }, options);
  if (opts.force === undefined) opts.force = true;
  if (opts.mode == null) opts.mode = 0;
  if (typeof opts.mode !== "number") {
    throw codeError(TypeError, "ERR_INVALID_ARG_TYPE", 'The "mode" argument must be of type number. Received type ' + typeof opts.mode);
  }
  if (!Number.isInteger(opts.mode) || opts.mode < 0 || opts.mode > 7) {
    throw codeError(RangeError, "ERR_OUT_OF_RANGE", 'The value of "mode" is out of range. It must be >= 0 && <= 7. Received ' + opts.mode);
  }
  return opts;
}
export function cpSync(src, dest, options) {
  const gen = cpGen(src, dest, cpOptions(options));
  let r = gen.next();
  while (!r.done) {
    if (r.value !== null && typeof r.value === "object" && typeof r.value.then === "function") {
      throw codeError(TypeError, "ERR_INVALID_RETURN_VALUE", 'Expected boolean to be returned from the "filter" function but got an instance of Promise.');
    }
    r = gen.next(r.value);
  }
}
async function cpAsync(src, dest, options) {
  const gen = cpGen(src, dest, cpOptions(options));
  let r = gen.next();
  while (!r.done) r = gen.next(await r.value);
}
export function cp(src, dest, options, cb) {
  if (typeof options === "function") { cb = options; options = undefined; }
  maybeCallback(cb);
  cpAsync(src, dest, options).then(() => cb(null, undefined), (err) => cb(err));
}

// ---------- mkdtempDisposable / openAsBlob ----------

export function mkdtempDisposableSync(prefix, options) {
  const path = fs.mkdtempSync(prefix, options);
  // Resolved now: remove() may run after a chdir.
  const full = resolvePath(String(path));
  const remove = () => fs.rmSync(full, { recursive: true, force: true });
  return { path, remove, [Symbol.dispose]: remove };
}

export async function openAsBlob(path, options) {
  const opts = options || {};
  const data = fs.readFileSync(toPath(path));
  return new Blob([data], { type: opts.type || "" });
}

// ---------- Utf8Stream ----------

// A small port of real Node's (sonic-boom derived) fs.Utf8Stream: a
// buffered, string-oriented file writer. Writes are done synchronously
// once minLength bytes are pending (or on flush/end).
export class Utf8Stream extends EventEmitter {
  constructor(opts = {}) {
    super();
    const { fd, dest, minLength = 0, maxLength = 0, maxWrite = 16384, sync = false, append = true, mkdir = false, fsync = false, mode, contentMode = "utf8" } = opts;
    this.minLength = minLength;
    this.maxLength = maxLength;
    this.maxWrite = maxWrite;
    this.sync = sync;
    this.append = append;
    this.mode = mode;
    this.contentMode = contentMode;
    this.fsync = fsync;
    this._mkdir = mkdir;
    this._buf = [];
    this._len = 0;
    this._writing = false;
    this._ending = false;
    this._destroyed = false;
    this.fd = -1;
    this.file = null;
    const target = fd !== undefined ? fd : dest;
    if (typeof target === "number") {
      this.fd = target;
      nextTick(() => this.emit("ready"));
    } else if (typeof target === "string") {
      this._open(target);
    } else {
      throw codeError(Error, "ERR_INVALID_ARG_VALUE", "Utf8Stream requires a fd or dest option");
    }
  }
  get writing() { return this._writing; }
  _open(file) {
    this.file = file;
    const flags = this.append ? "a" : "w";
    const dir = file.replace(/\/[^/]*$/, "") || "/";
    // As Node: a sync stream opens at once but says ready on the next
    // tick, after the caller could attach its listener; an async one
    // opens through fs.open and says ready in its callback.
    if (this.sync) {
      if (this._mkdir) fs.mkdirSync(dir, { recursive: true });
      this.fd = fs.openSync(file, flags, this.mode);
      nextTick(() => this.emit("ready"));
      return;
    }
    const opened = (err, fd) => {
      if (err) { this.emit("error", err); return; }
      this.fd = fd;
      this.emit("ready");
    };
    const open = () => fs.open(file, flags, this.mode, opened);
    if (this._mkdir) fs.mkdir(dir, { recursive: true }, (err) => (err ? opened(err) : open()));
    else open();
  }
  write(data) {
    if (this._destroyed) throw new Error("Utf8Stream destroyed");
    const chunk = this.contentMode === "buffer" ? toBuffer(data) : String(data);
    const len = Buffer.byteLength(chunk);
    if (this.maxLength && this._len + len > this.maxLength) { this.emit("drop", data); return this._len < this.minLength; }
    this._buf.push(chunk);
    this._len += len;
    if (this.fd >= 0 && this._len >= this.minLength) this._flushNow();
    return this._len < 16384;
  }
  _flushNow() {
    if (this.fd < 0 || this._len === 0) return;
    const data = this.contentMode === "buffer" ? Buffer.concat(this._buf.map((c) => toBuffer(c))) : Buffer.from(this._buf.join(""));
    this._buf = [];
    this._len = 0;
    this._writing = true;
    try {
      writeAll(this.fd, data, null);
      if (this.fsync) fs.fsyncSync(this.fd);
    } catch (err) { this._writing = false; this.emit("error", err); return; }
    this._writing = false;
    this.emit("write", data.length);
  }
  flushSync() {
    if (this.fd < 0) throw new Error("Utf8Stream is not ready yet");
    this._flushNow();
  }
  flush(cb) {
    if (this.fd < 0) { const fn = () => this.flush(cb); this.once("ready", fn); return; }
    let err = null;
    try { this._flushNow(); if (this.fsync) fs.fsyncSync(this.fd); } catch (e) { err = e; }
    if (typeof cb === "function") nextTick(cb, err);
  }
  reopen(file) {
    if (this._destroyed) throw new Error("Utf8Stream destroyed");
    this._flushNow();
    if (this.fd > 2) { try { fs.closeSync(this.fd); } catch {} }
    this.fd = -1;
    this._open(file || this.file);
  }
  end() {
    if (this._destroyed) throw new Error("Utf8Stream destroyed");
    if (this._ending) return;
    this._ending = true;
    // As Node's actualClose: flush, then fsync and close the file
    // asynchronously, and say finish and close once it is closed.
    const finish = () => {
      this._flushNow();
      this._destroyed = true;
      const fd = this.fd;
      const done = (err) => {
        if (err) { this.emit("error", err); return; }
        this.emit("finish");
        this.emit("close");
      };
      const closeWrapped = () => {
        if (fd !== 1 && fd !== 2) fs.close(fd, done);
        else done();
      };
      try { fs.fsync(fd, closeWrapped); } catch {}
    };
    if (this.fd < 0) this.once("ready", finish); else finish();
  }
  _close() {
    if (this._destroyed) return;
    this._destroyed = true;
    if (this.fd > 2) { try { fs.closeSync(this.fd); } catch {} }
    nextTick(() => this.emit("close"));
  }
  destroy() {
    if (this._destroyed) return;
    this._close();
  }
}

linkLazyClass(Dir, DirForward);
linkLazyClass(Utf8Stream, Utf8StreamForward);

// ---------- fs/promises ----------

function fileClosed(syscall) {
  const err = new Error("file closed");
  err.code = "EBADF";
  err.syscall = syscall;
  return err;
}

class FileHandle extends EventEmitter {
  constructor(fd) {
    super();
    this[kFd] = fd;
    this[kRefs] = 1;
    this[kClosing] = null;
    this[kClosed] = null;
    this[kLocked] = false;
  }
  [kRef]() { this[kRefs]++; }
  [kUnref]() {
    if (--this[kRefs] > 0 || this[kFd] === -1) return;
    const fd = this[kFd], settle = this[kClosed];
    this[kFd] = -1;
    try { fs.closeSync(fd); } catch (err) {
      if (settle) settle.reject(err);
      return;
    }
    if (settle) settle.resolve();
  }
  // Keeps the fd open until op, a promise for an operation on it, is over.
  _use(op) {
    this[kRef]();
    const over = () => this[kUnref]();
    op.then(over, over);
    return op;
  }
  // The handle as the fs of a stream made on it: the stream calls the
  // handle's methods, as they are at the time of each call.
  [kStreamFs](stream) {
    const handle = this;
    handle[kRef]();
    handle.on("close", () => stream.close());
    return {
      read(fd, buffer, offset, length, position, cb) {
        handle.read(buffer, offset, length, position).then((r) => cb(null, r.bytesRead, r.buffer), cb);
      },
      write(fd, buffer, offset, length, position, cb) {
        handle.write(buffer, offset, length, position).then((r) => cb(null, r.bytesWritten, r.buffer), cb);
      },
      writev(fd, buffers, position, cb) {
        handle.writev(buffers, position).then((r) => cb(null, r.bytesWritten, r.buffers), cb);
      },
      fsync(fd, cb) { handle.sync().then(() => cb(), cb); },
      close(fd, cb) {
        handle[kUnref]();
        handle.close().then(() => cb(), cb);
      },
    };
  }
  get fd() { return this[kFd]; }
  _fd(syscall) {
    if (this[kTransferred]) {
      const err = fileClosed(syscall);
      err.message = "The FileHandle has been transferred";
      throw err;
    }
    if (this[kFd] === -1) throw fileClosed(syscall);
    return this[kFd];
  }
  // What another thread gets when this is on a transfer list.
  [messaging.transferSymbol]() {
    if (this[kFd] === -1 || this[kRefs] > 1) {
      throw new DOMException("Cannot transfer FileHandle while in use", "DataCloneError");
    }
    const fd = this[kFd];
    this[kFd] = -1;
    this[kTransferred] = true;
    messaging.fdMoved(fd, false);
    return { data: { fd }, deserializeInfo: "internal/fs/promises:FileHandle" };
  }
  async appendFile(data, options) { return this.writeFile(data, options); }
  async chmod(mode) { fs.fchmodSync(this._fd("fchmod"), mode); }
  async chown(uid, gid) { fs.fchownSync(this._fd("fchown"), uid, gid); }
  close() {
    if (this[kFd] === -1) return Promise.resolve();
    if (this[kClosing]) return this[kClosing];
    const closing = new Promise((resolve, reject) => { this[kClosed] = { resolve, reject }; });
    this[kClosing] = closing;
    this[kUnref]();
    // Streams made on the handle close themselves on this.
    this.emit("close");
    return closing;
  }
  async datasync() { fs.fdatasyncSync(this._fd("fdatasync")); }
  async sync() { fs.fsyncSync(this._fd("fsync")); }
  async read(buffer, offset, length, position) {
    const fd = this._fd("read");
    let opts = {};
    if (buffer === null || (typeof buffer === "object" && !ArrayBuffer.isView(buffer))) {
      opts = buffer ?? {};
      buffer = opts.buffer;
    } else if (offset != null && typeof offset === "object") {
      opts = offset;
      offset = undefined;
    }
    if (buffer === undefined) buffer = Buffer.alloc(16384);
    // Checked here too: nothing is read for a length of 0.
    if (!ArrayBuffer.isView(buffer)) {
      throw new codes.ERR_INVALID_ARG_TYPE("buffer", ["Buffer", "TypedArray", "DataView"], buffer);
    }
    if (offset == null) offset = opts.offset != null ? opts.offset : 0;
    validateInteger(offset, "offset", 0);
    if (length == null) length = opts.length != null ? opts.length : buffer.byteLength - offset;
    if (position === undefined) position = opts.position;
    if (position === undefined) position = null;
    if (position !== null) validatePosition(position, "position", length);
    if (length === 0) return { bytesRead: 0, buffer };
    const bytesRead = await this._use(call("read", fd, buffer, offset, length, position));
    return { bytesRead, buffer };
  }
  async readv(buffers, position) {
    const bytesRead = await this._use(call("readv", this._fd("read"), buffers, position));
    return { bytesRead, buffers };
  }
  async write(buffer, offsetOrOptions, length, position) {
    const fd = this._fd("write");
    if (typeof buffer !== "string" && !ArrayBuffer.isView(buffer)) {
      // lib/internal/fs/promises.js: validateStringAfterArrayBufferView. The
      // validating fs.writeSync wrapper throws ERR_INVALID_ARG_TYPE for
      // "buffer" before touching the fd or the data.
      fs.writeSync(fd, buffer);
    }
    if (typeof buffer === "string") {
      const bytesWritten = await this._use(call("write", fd, buffer, offsetOrOptions, length));
      return { bytesWritten, buffer };
    }
    let offset = offsetOrOptions;
    if (offset != null && typeof offset === "object") {
      ({ offset = 0, length = buffer.byteLength - offset, position = null } = offset);
    }
    if (offset == null) offset = 0;
    if (length == null) length = buffer.byteLength - offset;
    if (position === undefined) position = null;
    const bytesWritten = await this._use(call("write", fd, buffer, offset, length, position));
    return { bytesWritten, buffer };
  }
  async writev(buffers, position) {
    const bytesWritten = await this._use(call("writev", this._fd("write"), buffers, position));
    return { bytesWritten, buffers };
  }
  async readFile(options) {
    return this._use(call("readFile", this._fd("read"), options));
  }
  async writeFile(data, options) {
    const fd = this._fd("write");
    const enc = encodingOf(options);
    // lib/internal/fs/promises.js writeFileHandle: checkAborted(signal) before
    // every chunk (512 KiB for a buffer).
    const signal = options && typeof options === "object" ? options.signal : undefined;
    const check = () => { if (signal && signal.aborted) throw abortError(signal); };
    const write = (buf) => this._use(writeAllAsync(fd, buf));
    check();
    if (typeof data === "string" || ArrayBuffer.isView(data)) {
      const buf = toBuffer(data, enc);
      if (!signal) { await write(buf); return; }
      const kChunk = 512 * 1024;
      for (let off = 0; off < buf.length; off += kChunk) {
        await write(buf.subarray(off, Math.min(off + kChunk, buf.length)));
        check();
      }
      return;
    }
    if (data !== null && typeof data === "object" && (typeof data[Symbol.asyncIterator] === "function" || typeof data[Symbol.iterator] === "function")) {
      for await (const chunk of data) {
        check();
        checkWriteData(chunk);
        await write(toBuffer(chunk, enc));
        check();
      }
      // An already-drained source yields no chunk to check at.
      if (signal) { await new Promise((resolve) => setImmediate(resolve)); check(); }
      return;
    }
    checkWriteData(data);
    await write(toBuffer(data, enc));
  }
  async stat(options) { return fs.fstatSync(this._fd("fstat"), options); }
  async truncate(len) { fs.ftruncateSync(this._fd("ftruncate"), len || 0); }
  async utimes(atime, mtime) { fs.futimesSync(this._fd("futime"), atime, mtime); }
  createReadStream(options) { return new fs.ReadStream(undefined, Object.assign({}, options, { fd: this })); }
  createWriteStream(options) { return new fs.WriteStream(undefined, Object.assign({}, options, { fd: this })); }
  readLines(options) {
    const input = this.createReadStream(options);
    return fs.ReadStream[Symbol.for("noderati.fs.readLines")](input);
  }
  readableWebStream(options = {}) {
    if (options === null || typeof options !== "object") {
      throw new codes.ERR_INVALID_ARG_TYPE("options", "Object", options);
    }
    const { autoClose = false, type } = options;
    if (typeof autoClose !== "boolean") {
      throw new codes.ERR_INVALID_ARG_TYPE("options.autoClose", "boolean", autoClose);
    }
    if (type !== undefined && type !== "bytes") {
      process.emitWarning('A non-"bytes" options.type has no effect. A byte-oriented steam is always created.', "ExperimentalWarning");
    }
    const state = this[kFd] === -1 ? "closed" : this[kClosing] ? "closing" : this[kLocked] ? "locked" : null;
    if (state) throw new codes.ERR_INVALID_STATE("The FileHandle is " + state);
    this[kLocked] = true;
    this[kRef]();
    const handle = this;
    let controller, done = false;
    // Lets go of the handle once, when the stream is over.
    const finish = () => {
      if (done) return Promise.resolve();
      done = true;
      handle.removeListener("close", onClose);
      handle[kUnref]();
      return autoClose ? handle.close() : Promise.resolve();
    };
    const end = () => {
      controller.close();
      if (controller.byobRequest) controller.byobRequest.respond(0);
    };
    const onClose = () => {
      if (done) return;
      end();
      finish();
    };
    handle.on("close", onClose);
    return new ReadableStream({
      type: "bytes",
      autoAllocateChunkSize: 16384,
      start(c) { controller = c; },
      async pull() {
        // paserati has no byobRequest yet (nooga/paserati#841).
        const request = controller.byobRequest;
        const view = request ? request.view : new Uint8Array(16384);
        const { bytesRead } = await handle.read(view, 0, view.byteLength, null);
        if (done) return;
        if (bytesRead > 0) {
          if (request) request.respond(bytesRead);
          else controller.enqueue(view.subarray(0, bytesRead));
          return;
        }
        end();
        await finish();
      },
      cancel() { return finish(); },
    });
  }
  async [Symbol.asyncDispose]() { return this.close(); }
}

export const promises_open = async function open(path, flags, mode) {
  return new FileHandle(await call("open", path, flags == null ? "r" : flags, mode == null ? 0o666 : mode));
};
messaging.restorers["internal/fs/promises:FileHandle"] = ({ fd }) => {
  messaging.fdMoved(fd, true);
  return new FileHandle(fd);
};
// fs.promises.writeFile(fileHandle | path, data, options): a FileHandle is
// written through its own writeFile (the Go-native version below it takes
// only paths and would have used the handle's string form as one).
export async function promises_writeFile(file, data, options) {
  if (file instanceof FileHandle) return file.writeFile(data, options);
  const signal = options && typeof options === "object" ? options.signal : undefined;
  if (signal && signal.aborted) throw abortError(signal);
  if (data !== null && typeof data === "object" && !ArrayBuffer.isView(data) &&
      (typeof data[Symbol.asyncIterator] === "function" || typeof data[Symbol.iterator] === "function")) {
    const flag = options && typeof options === "object" && options.flag != null ? options.flag : "w";
    const handle = await promises_open(file, flag, options && options.mode);
    try { await handle.writeFile(data, options); } finally { await handle.close(); }
    return;
  }
  await call("writeFile", file, data, options);
}
export async function promises_appendFile(path, data, options) {
  if (path instanceof FileHandle) return path.appendFile(data, options);
  checkWriteData(data);
  await call("appendFile", path, data, options);
}
export async function promises_chmod(path, mode) { fs.chmodSync(path, mode); }
export async function promises_chown(path, uid, gid) { fs.chownSync(path, uid, gid); }
export async function promises_lchown(path, uid, gid) { fs.lchownSync(path, uid, gid); }
export async function promises_lchmod(path, mode) { fs.lchmodSync(path, mode); }
export async function promises_copyFile(src, dest, mode) { fs.copyFileSync(src, dest, mode); }
export async function promises_cp(src, dest, options) { return cpAsync(src, dest, options); }
export async function* promises_glob(pattern, options) {
  for (const m of fs.globSync(pattern, options)) yield m;
}
export async function promises_link(existing, newPath) { fs.linkSync(existing, newPath); }
export async function promises_lutimes(path, atime, mtime) { fs.lutimesSync(path, atime, mtime); }
export async function promises_mkdtemp(prefix, options) { return fs.mkdtempSync(prefix, options); }
export async function promises_mkdtempDisposable(prefix, options) {
  const path = fs.mkdtempSync(prefix, options);
  const full = resolvePath(String(path));
  const remove = async () => { fs.rmSync(full, { recursive: true, force: true }); };
  return { path, remove, [Symbol.asyncDispose]: remove };
}
export async function promises_opendir(path, options) { return opendirImpl(path, options); }
export async function promises_readlink(path, options) { return fs.readlinkSync(path, options); }
export async function promises_rename(from, to) { fs.renameSync(from, to); }
export async function promises_rmdir(path, options) { fs.rmdirSync(path, options); }
export async function promises_statfs(path, options) { return fs.statfsSync(path, options); }
export async function promises_symlink(target, path, type) { fs.symlinkSync(target, path, type); }
export async function promises_truncate(path, len) { fs.truncateSync(path, len); }
export async function promises_utimes(path, atime, mtime) { fs.utimesSync(path, atime, mtime); }
`

func declareFSShims() {
	registerJSShim("noderati-internal:fs-extra", fsExtraShim)
	registerJSShim("noderati-internal:fs-streams", fsStreamsShim)
}

// installFSLazyExtras wires the JS-implemented fs and fs/promises exports
// in. Must run after installFSPromisesAlias, which rebuilds fs's default
// export object.
func installFSLazyExtras(p *driver.Paserati) {
	installLazyJSExports(p, "fs", "noderati-internal:fs-extra",
		[]string{"exists", "opendir", "opendirSync", "cp", "cpSync", "mkdtempDisposableSync", "openAsBlob"},
		nil)
	installLazyJSClasses(p, "fs", "noderati-internal:fs-extra", []string{"Dir", "Utf8Stream"})
	installLazyJSExports(p, "fs", "noderati-internal:fs-streams",
		[]string{"createReadStream", "createWriteStream"}, nil)
	installLazyJSClasses(p, "fs", "noderati-internal:fs-streams", []string{"ReadStream", "WriteStream", "FileReadStream", "FileWriteStream"})
	installLazyJSExports(p, "fs", "noderati-internal:fs-watch", []string{"watch", "watchFile", "unwatchFile"}, nil)
	promiseFns := []string{"open", "writeFile", "appendFile", "chmod", "chown", "lchown", "copyFile", "cp", "glob", "link",
		"lutimes", "mkdtemp", "mkdtempDisposable", "opendir", "readlink", "rename", "rmdir", "statfs",
		"symlink", "truncate", "utimes"}
	if fsHasLchmod {
		promiseFns = append(promiseFns, "lchmod")
	}
	installLazyJSExportsRenamed(p, "fs/promises", "noderati-internal:fs-extra", "promises_", promiseFns)
	installLazyJSExportsRenamed(p, "fs/promises", "noderati-internal:fs-watch", "promises", []string{"watch"})
	installLazyJSExports(p, "fs", "noderati-internal:fs-validate", []string{"_toUnixTimestamp"}, nil)
	setNativeExport(p, "fs/promises", "constants", fsConstantsObject(p.GetVM()))
}

// installLazyJSExportsRenamed is installLazyJSExports for functions the
// shim exports under prefix+name (fs-extra serves both fs and fs/promises,
// whose same-named functions differ).
func installLazyJSExportsRenamed(p *driver.Paserati, module, spec, prefix string, functions []string) {
	vmInst := p.GetVM()
	lazy := &lazyJSModule{p: p, spec: spec}
	rec, err := p.LoadModule(module, ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	var def *vm.PlainObject
	if d, ok := exports["default"]; ok && d.Type() == vm.TypeObject {
		def = d.AsPlainObject()
	}
	yes := true
	for _, name := range functions {
		name, inner := name, prefix+name
		exports[name] = vm.NewNativeFunction(0, true, name, func(args []vm.Value) (vm.Value, error) {
			fn, err := lazy.get(inner)
			if err != nil {
				return vm.Undefined, err
			}
			return vmInst.Call(fn, vmInst.GetThis(), args)
		})
		if def == nil {
			continue
		}
		getter := vm.NewNativeFunction(0, false, "get "+name, func(_ []vm.Value) (vm.Value, error) {
			return lazy.get(inner)
		})
		setter := vm.NewNativeFunction(1, false, "set "+name, func(args []vm.Value) (vm.Value, error) {
			def.DeleteOwn(name)
			def.SetOwn(name, argAt(args, 0))
			return vm.Undefined, nil
		})
		def.DefineAccessorProperty(name, getter, true, setter, true, &yes, &yes)
	}
}

// installLazyJSClasses is installLazyJSExports's class form. Each
// named-export forwarder (what `import { WriteStream } from "fs"` binds)
// gets a placeholder prototype object; the shim, once loaded, splices
// those placeholders into the real class's prototype chain
// (linkLazyClass), so `x instanceof WriteStream` holds for real instances
// without loading the shim up front.
func installLazyJSClasses(p *driver.Paserati, module, spec string, classes []string) {
	vmInst := p.GetVM()
	lazy := &lazyJSModule{p: p, spec: spec}
	rec, err := p.LoadModule(module, ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	var def *vm.PlainObject
	if d, ok := exports["default"]; ok && d.Type() == vm.TypeObject {
		def = d.AsPlainObject()
	}
	yes := true
	for _, name := range classes {
		name := name
		forward := vm.NewConstructorWithProps(0, true, name, func(args []vm.Value) (vm.Value, error) {
			cls, err := lazy.get(name)
			if err != nil {
				return vm.Undefined, err
			}
			return vmInst.Construct(cls, args)
		})
		if props := forward.AsNativeFunctionWithProps(); props != nil && props.Properties != nil {
			placeholder := vm.NewObject(vmInst.ObjectPrototype)
			props.Properties.DefineFixedProperty("prototype", placeholder)
		}
		exports[name] = forward
		if def == nil {
			continue
		}
		getter := vm.NewNativeFunction(0, false, "get "+name, func(_ []vm.Value) (vm.Value, error) {
			return lazy.get(name)
		})
		setter := vm.NewNativeFunction(1, false, "set "+name, func(args []vm.Value) (vm.Value, error) {
			def.DeleteOwn(name)
			def.SetOwn(name, argAt(args, 0))
			return vm.Undefined, nil
		})
		def.DefineAccessorProperty(name, getter, true, setter, true, &yes, &yes)
	}
}
