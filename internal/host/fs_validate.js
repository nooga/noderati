// noderati-internal:fs-validate - node:fs argument validation, ported
// from Node's lib/fs.js and lib/internal/fs/utils.js (MIT, Node.js
// contributors). fs's functions are Go; fs_validate.go puts a wrapper in
// front of each one named here, which runs the validator with the call's
// arguments before the Go body. A validator throws Node's error for bad
// arguments; it may return a replacement argument list when Node
// normalises an argument the Go body would misread (an octal mode
// string, -0 for an fd, a negative length).
import { codes, makeCodedError } from "noderati-internal:errors";
import nodeFs from "node:fs";
import {
  validateAbortSignal,
  validateBoolean,
  validateFunction,
  validateInt32,
  validateInteger,
  validateObject,
  validateOneOf,
  validateString,
  validateUint32,
  validateEncoding,
  parseFileMode,
  kValidateObjectAllowNullable,
} from "noderati-internal:validators";
import { Buffer } from "node:buffer";
import { fileURLToPath } from "node:url";

const {
  ERR_INVALID_ARG_TYPE,
  ERR_INVALID_ARG_VALUE,
  ERR_OUT_OF_RANGE,
} = codes;

const kMaxUserId = 2 ** 32 - 1;
const kSymlinkTypes = ["dir", "file", "junction", null, undefined];
const isArrayBufferView = ArrayBuffer.isView;
const isUint8Array = (v) => v instanceof Uint8Array;

// ---- lib/internal/fs/utils.js -----------------------------------------

function isURL(self) {
  return Boolean(self?.href && self.protocol && self.auth === undefined && self.path === undefined);
}

function toPathIfFileURL(fileURLOrPath) {
  if (!isURL(fileURLOrPath)) return fileURLOrPath;
  return fileURLToPath(fileURLOrPath);
}

function nullCheck(path, propName, throwError = true) {
  const pathIsString = typeof path === "string";
  const pathIsUint8Array = isUint8Array(path);
  // We can only perform meaningful checks on strings and Uint8Arrays.
  if ((!pathIsString && !pathIsUint8Array) ||
      (pathIsString && !path.includes("\u0000")) ||
      (pathIsUint8Array && !path.includes(0))) {
    return;
  }
  const err = new ERR_INVALID_ARG_VALUE(
    propName,
    path,
    "must be a string, Uint8Array, or URL without null bytes",
  );
  if (throwError) throw err;
  return err;
}

function validatePath(path, propName = "path") {
  if (typeof path !== "string" && !isUint8Array(path)) {
    throw new ERR_INVALID_ARG_TYPE(propName, ["string", "Buffer", "URL"], path);
  }
  const err = nullCheck(path, propName, false);
  if (err !== undefined) throw err;
}

export function getValidatedPath(fileURLOrPath, propName = "path") {
  const path = toPathIfFileURL(fileURLOrPath);
  validatePath(path, propName);
  return path;
}

export function getValidatedFd(fd, propName = "fd") {
  if (Object.is(fd, -0)) return 0;
  validateInt32(fd, propName, 0);
  return fd;
}

function assertEncoding(encoding) {
  if (encoding && !Buffer.isEncoding(encoding)) {
    const reason = "is invalid encoding";
    throw new ERR_INVALID_ARG_VALUE("encoding", encoding, reason);
  }
}

export function getOptions(options, defaultOptions = {}) {
  if (options == null || typeof options === "function") {
    return defaultOptions;
  }
  if (typeof options === "string") {
    defaultOptions = { ...defaultOptions };
    defaultOptions.encoding = options;
    options = defaultOptions;
  } else if (typeof options !== "object") {
    throw new ERR_INVALID_ARG_TYPE("options", ["string", "Object"], options);
  }
  if (options.encoding !== "buffer") assertEncoding(options.encoding);
  if (options.signal !== undefined) {
    validateAbortSignal(options.signal, "options.signal");
  }
  return options;
}

function makeCallback(cb) {
  validateFunction(cb, "cb");
}

const kFlags = new Set(["r", "rs", "sr", "r+", "rs+", "sr+", "w", "wx", "xw", "w+", "wx+", "xw+",
  "a", "ax", "xa", "as", "sa", "a+", "ax+", "xa+", "as+", "sa+"]);
export function stringToFlags(flags, name = "flags") {
  if (typeof flags === "number") return;
  if (flags == null) return;
  if (kFlags.has(flags)) return;
  throw new ERR_INVALID_ARG_VALUE(name, flags);
}

const kMinimumAccessMode = 0;
const kMaximumAccessMode = 7;
const kMinimumCopyMode = 0;
const kMaximumCopyMode = 7;
// getValidMode: access/copyFile check their mode in C++ in Node 26, with
// these messages.
function getValidMode(mode, type) {
  let min = kMinimumAccessMode;
  let max = kMaximumAccessMode;
  if (type === "copyFile") {
    min = kMinimumCopyMode;
    max = kMaximumCopyMode;
  }
  if (mode == null) return;
  if (!isInt32(mode)) {
    throw makeCodedError(TypeError, "ERR_INVALID_ARG_TYPE", "mode must be int32 or null/undefined");
  }
  if (mode < min || mode > max) {
    throw makeCodedError(RangeError, "ERR_OUT_OF_RANGE", `mode is out of range: >= ${min} && <= ${max}`);
  }
}

function toUnixTimestamp(time, name = "time") {
  if (typeof time === "string" && +time == time) return;
  if (Number.isFinite(time)) return;
  if (time instanceof Date) return;
  throw new ERR_INVALID_ARG_TYPE(name, ["Date", "Time in seconds"], time);
}

function validateOffsetLengthRead(offset, length, bufferLength) {
  if (offset < 0) {
    throw new ERR_OUT_OF_RANGE("offset", ">= 0", offset);
  }
  if (length < 0) {
    throw new ERR_OUT_OF_RANGE("length", ">= 0", length);
  }
  if (offset + length > bufferLength) {
    throw new ERR_OUT_OF_RANGE("length", `<= ${bufferLength - offset}`, length);
  }
}

function validateOffsetLengthWrite(offset, length, byteLength) {
  if (offset > byteLength) {
    throw new ERR_OUT_OF_RANGE("offset", `<= ${byteLength}`, offset);
  }
  if (length > byteLength - offset) {
    throw new ERR_OUT_OF_RANGE("length", `<= ${byteLength - offset}`, length);
  }
  if (length < 0) {
    throw new ERR_OUT_OF_RANGE("length", ">= 0", length);
  }
  validateInt32(length, "length", 0);
}

function validatePosition(position, name, length) {
  if (typeof position === "number") {
    validateInteger(position, name, -1);
  } else if (typeof position === "bigint") {
    const maxPosition = 2n ** 63n - 1n - BigInt(length);
    if (!(position >= -1n && position <= maxPosition)) {
      throw new ERR_OUT_OF_RANGE(name, `>= -1 && <= ${maxPosition}`, position);
    }
  } else {
    throw new ERR_INVALID_ARG_TYPE(name, ["integer", "bigint"], position);
  }
}

function validateStringAfterArrayBufferView(buffer, name) {
  if (typeof buffer !== "string") {
    throw new ERR_INVALID_ARG_TYPE(name, ["string", "Buffer", "TypedArray", "DataView"], buffer);
  }
}

function validateBufferArray(buffers, propName = "buffers") {
  if (!Array.isArray(buffers))
    throw new ERR_INVALID_ARG_TYPE(propName, "ArrayBufferView[]", buffers);
  for (let i = 0; i < buffers.length; i++) {
    if (!isArrayBufferView(buffers[i]))
      throw new ERR_INVALID_ARG_TYPE(propName, "ArrayBufferView[]", buffers);
  }
}

function isIterable(obj) {
  return obj != null && typeof obj[Symbol.iterator] === "function";
}
function isCustomIterable(obj) {
  return isIterable(obj) && !isArrayBufferView(obj) && typeof obj !== "string";
}

const defaultRmdirOptions = { retryDelay: 100, maxRetries: 0, recursive: false };
function validateRmdirOptions(options, defaults = defaultRmdirOptions) {
  if (options === undefined) return defaults;
  validateObject(options, "options");
  options = { ...defaults, ...options };
  validateBoolean(options.recursive, "options.recursive");
  validateInt32(options.retryDelay, "options.retryDelay", 0);
  validateUint32(options.maxRetries, "options.maxRetries");
  return options;
}
const defaultRmOptions = { recursive: false, force: false, retryDelay: 100, maxRetries: 0 };
function validateRmOptions(options) {
  options = validateRmdirOptions(options, defaultRmOptions);
  validateBoolean(options.force, "options.force");
}

function validateCpOptions(options) {
  if (options === undefined) return;
  validateObject(options, "options");
  const o = { dereference: false, errorOnExist: false, force: true, preserveTimestamps: false,
    recursive: false, verbatimSymlinks: false, mode: 0, ...options };
  validateBoolean(o.dereference, "options.dereference");
  validateBoolean(o.errorOnExist, "options.errorOnExist");
  validateBoolean(o.force, "options.force");
  validateBoolean(o.preserveTimestamps, "options.preserveTimestamps");
  validateBoolean(o.recursive, "options.recursive");
  validateBoolean(o.verbatimSymlinks, "options.verbatimSymlinks");
  o.mode = getValidCopyMode(o.mode);
  if (o.dereference === true && o.verbatimSymlinks === true) {
    throw new codes.ERR_INCOMPATIBLE_OPTION_PAIR("dereference", "verbatimSymlinks");
  }
  if (o.filter !== undefined) {
    validateFunction(o.filter, "options.filter");
  }
}
function getValidCopyMode(mode) {
  if (mode == null) return 0;
  validateInteger(mode, "mode", kMinimumCopyMode, kMaximumCopyMode);
  return mode;
}

// fdOrPath: readFile/writeFile and friends take an fd (an int32 >= 0) in
// place of a path.
function isFd(path) {
  return (path >>> 0) === path;
}
function isInt32(value) {
  return value === (value | 0);
}

function modeArg(args, i, name, def) {
  if (i < args.length || def !== undefined) {
    const m = parseFileMode(args[i], name, def);
    if (i < args.length && m !== args[i]) {
      args = Array.from(args);
      args[i] = m;
      return args;
    }
  }
  return undefined;
}

function fdArg(args, i = 0) {
  if (Object.is(args[i], -0)) {
    args = Array.from(args);
    args[i] = 0;
    return args;
  }
  getValidatedFd(args[i]);
  return undefined;
}

let warnedExistsSync = false;

// ---- the validators, by export name ------------------------------------

export const fs = {
  access(path, mode, callback) {
    if (typeof mode === "function") {
      callback = mode;
      mode = undefined;
    }
    getValidatedPath(path);
    getValidMode(mode, "access");
    makeCallback(callback);
  },
  accessSync(path, mode) {
    getValidatedPath(path);
    getValidMode(mode, "access");
  },
  existsSync(path) {
    try {
      getValidatedPath(path);
    } catch {
      if (!warnedExistsSync) {
        warnedExistsSync = true;
        process.emitWarning("Passing invalid argument types to fs.existsSync is deprecated",
          "DeprecationWarning", "DEP0187");
      }
      // No file has such a path.
      return [""];
    }
  },
  readFile(path, options, callback) {
    callback ||= options;
    validateFunction(callback, "cb");
    options = getOptions(options, { flag: "r" });
    if (!isFd(path)) getValidatedPath(path);
    stringToFlags(options.flag);
  },
  readFileSync(path, options) {
    options = getOptions(options, { flag: "r" });
    if (!isInt32(path)) getValidatedPath(path);
    stringToFlags(options.flag);
  },
  writeFile(path, data, options, callback) {
    callback ||= options;
    validateFunction(callback, "cb");
    options = getOptions(options, { encoding: "utf8", mode: 0o666, flag: "w", flush: false });
    const flush = options.flush ?? false;
    validateBoolean(flush, "options.flush");
    if (!isArrayBufferView(data) && !isCustomIterable(data)) {
      validateStringAfterArrayBufferView(data, "data");
    }
    if (!isFd(path)) {
      getValidatedPath(path);
      stringToFlags(options.flag || "w");
      parseFileMode(options.mode, "mode", 0o666);
    }
  },
  writeFileSync(path, data, options) {
    options = getOptions(options, { encoding: "utf8", mode: 0o666, flag: "w", flush: false });
    const flush = options.flush ?? false;
    validateBoolean(flush, "options.flush");
    const flag = options.flag || "w";
    if (typeof data === "string") {
      if (!isInt32(path)) getValidatedPath(path);
      stringToFlags(flag);
      parseFileMode(options.mode, "mode", 0o666);
      return;
    }
    // Only the callback and promise forms take an iterable.
    if (!isArrayBufferView(data)) validateStringAfterArrayBufferView(data, "data");
    if (!isFd(path)) {
      getValidatedPath(path);
      stringToFlags(flag);
      parseFileMode(options.mode, "mode", 0o666);
    }
  },
  appendFileSync(path, data, options) {
    isFd(path); // as Node's isUserFd: throws for a Symbol path
    options = getOptions(options, { encoding: "utf8", mode: 0o666, flag: "a" });
    fs.writeFileSync(path, data, { ...options, flag: options.flag || "a" });
  },
  appendFile(path, data, options, callback) {
    callback ||= options;
    validateFunction(callback, "cb");
    options = getOptions(options, { encoding: "utf8", mode: 0o666, flag: "a" });
    fs.writeFile(path, data, { ...options, flag: options.flag || "a" }, callback);
  },
  close(fd, callback) {
    if (callback !== undefined) makeCallback(callback);
    return fdArg([fd, callback]);
  },
  closeSync(fd) {
    return fdArg([fd]);
  },
  open(path, flags, mode, callback) {
    getValidatedPath(path);
    if (arguments.length < 3) {
      callback = flags;
      flags = "r";
    } else if (typeof mode === "function") {
      callback = mode;
    } else {
      parseFileMode(mode, "mode", 0o666);
    }
    stringToFlags(flags);
    makeCallback(callback);
    if (arguments.length >= 4 && typeof mode !== "function") {
      return modeArg(arguments, 2, "mode", 0o666);
    }
  },
  openSync(path, flags, mode) {
    getValidatedPath(path);
    stringToFlags(flags);
    parseFileMode(mode, "mode", 0o666);
    if (arguments.length >= 3) return modeArg(arguments, 2, "mode", 0o666);
  },
  read(fd, buffer, offsetOrOptions, length, position, callback) {
    getValidatedFd(fd);
    let offset = offsetOrOptions;
    let params = null;
    if (arguments.length <= 4) {
      if (arguments.length === 4) {
        validateObject(offsetOrOptions, "options", kValidateObjectAllowNullable);
        callback = length;
        params = offsetOrOptions;
      } else if (arguments.length === 3) {
        if (!isArrayBufferView(buffer)) {
          params = buffer;
          ({ buffer = Buffer.alloc(16384) } = params ?? {});
        }
        callback = offsetOrOptions;
      } else {
        callback = buffer;
        buffer = Buffer.alloc(16384);
      }
      if (params !== undefined) {
        validateObject(params, "options", kValidateObjectAllowNullable);
      }
      ({
        offset = 0,
        length = buffer?.byteLength - offset,
        position = null,
      } = params ?? {});
    }
    validateBuffer(buffer);
    validateFunction(callback, "cb");
    if (offset == null) {
      offset = 0;
    } else {
      validateInteger(offset, "offset", 0);
    }
    length |= 0;
    if (position != null) validatePosition(position, "position", length);
    if (length === 0) return;
    if (buffer.byteLength === 0) {
      throw new ERR_INVALID_ARG_VALUE("buffer", buffer, "is empty and cannot be written");
    }
    validateOffsetLengthRead(offset, length, buffer.byteLength);
  },
  readSync(fd, buffer, offsetOrOptions, length, position) {
    validateBuffer(buffer);
    let offset = offsetOrOptions;
    if (arguments.length <= 3 || typeof offsetOrOptions === "object") {
      if (offsetOrOptions !== undefined) {
        validateObject(offsetOrOptions, "options", kValidateObjectAllowNullable);
      }
      ({
        offset = 0,
        length = buffer.byteLength - offset,
        position = null,
      } = offsetOrOptions ?? {});
    }
    if (offset === undefined) {
      offset = 0;
    } else {
      validateInteger(offset, "offset", 0);
    }
    length |= 0;
    if (position != null) validatePosition(position, "position", length);
    if (length === 0) return;
    if (buffer.byteLength === 0) {
      throw new ERR_INVALID_ARG_VALUE("buffer", buffer, "is empty and cannot be written");
    }
    validateOffsetLengthRead(offset, length, buffer.byteLength);
    getValidatedFd(fd);
  },
  readv(fd, buffers, position, callback) {
    getValidatedFd(fd);
    validateBufferArray(buffers);
    validateFunction(callback || position, "cb");
  },
  readvSync(fd, buffers) {
    validateBufferArray(buffers);
    getValidatedFd(fd);
  },
  write(fd, buffer, offsetOrOptions, length, position, callback) {
    getValidatedFd(fd);
    let offset = offsetOrOptions;
    if (isArrayBufferView(buffer)) {
      validateFunction(callback || position || length || offset, "cb");
      if (typeof offset === "object") {
        ({
          offset = 0,
          length = buffer.byteLength - offset,
          position = null,
        } = offsetOrOptions ?? {});
      }
      if (offset == null || typeof offset === "function") {
        offset = 0;
      } else {
        validateInteger(offset, "offset", 0);
      }
      if (typeof length !== "number") length = buffer.byteLength - offset;
      validateOffsetLengthWrite(offset, length, buffer.byteLength);
      return;
    }
    validateStringAfterArrayBufferView(buffer, "buffer");
    if (typeof position !== "function") {
      if (typeof offset === "function") {
        position = offset;
        offset = null;
      } else {
        position = length;
      }
      length = "utf8";
    }
    validateEncoding(buffer, length);
    validateFunction(position, "cb");
  },
  writeSync(fd, buffer, offsetOrOptions, length, position) {
    let offset = offsetOrOptions;
    if (isArrayBufferView(buffer)) {
      if (typeof offset === "object") {
        ({
          offset = 0,
          length = buffer.byteLength - offset,
          position = null,
        } = offsetOrOptions ?? {});
      }
      if (offset == null) {
        offset = 0;
      } else {
        validateInteger(offset, "offset", 0);
      }
      if (typeof length !== "number") length = buffer.byteLength - offset;
      validateOffsetLengthWrite(offset, length, buffer.byteLength);
      getValidatedFd(fd);
      return;
    }
    validateStringAfterArrayBufferView(buffer, "buffer");
    validateEncoding(buffer, length);
    getValidatedFd(fd);
  },
  writev(fd, buffers, position, callback) {
    getValidatedFd(fd);
    validateBufferArray(buffers);
    validateFunction(callback || position, "cb");
  },
  writevSync(fd, buffers) {
    validateBufferArray(buffers);
    getValidatedFd(fd);
  },
  rename(oldPath, newPath, callback) {
    makeCallback(callback);
    getValidatedPath(oldPath, "oldPath");
    getValidatedPath(newPath, "newPath");
  },
  renameSync(oldPath, newPath) {
    getValidatedPath(oldPath, "oldPath");
    getValidatedPath(newPath, "newPath");
  },
  truncate(path, len, callback) {
    if (typeof len === "function") {
      callback = len;
      len = 0;
    } else if (len === undefined) {
      len = 0;
    }
    validateInteger(len, "len");
    validateFunction(callback, "cb");
    getValidatedPath(path);
    if (len < 0) return [path, 0, callback];
  },
  truncateSync(path, len) {
    if (len === undefined) len = 0;
    getValidatedPath(path);
    // Node opens the file first and checks len in ftruncateSync: a path
    // that cannot be opened reports that instead.
    if (typeof len !== "number" || !Number.isInteger(len)) {
      if (!nodeFs.existsSync(path)) return;
    }
    validateInteger(len, "len");
    if (len < 0) return [path, 0];
  },
  ftruncate(fd, len = 0, callback) {
    if (typeof len === "function") {
      callback = len;
      len = 0;
    }
    validateInteger(len, "len");
    validateFunction(callback, "cb");
    getValidatedFd(fd);
    if (len < 0) return [fd, 0, callback];
  },
  ftruncateSync(fd, len = 0) {
    validateInteger(len, "len");
    getValidatedFd(fd);
    if (len < 0) return [fd, 0];
  },
  rmdir(path, options, callback) {
    if (typeof options === "function") {
      callback = options;
      options = undefined;
    }
    if (options?.recursive !== undefined) {
      validateRecursiveRmdir(options);
    }
    makeCallback(callback);
    getValidatedPath(path);
  },
  rmdirSync(path, options) {
    getValidatedPath(path);
    if (options?.recursive !== undefined) {
      validateRecursiveRmdir(options);
    }
  },
  rm(path, options, callback) {
    if (typeof options === "function") {
      callback = options;
      options = undefined;
    }
    getValidatedPath(path);
    validateRmOptions(options);
    validateFunction(callback, "cb");
  },
  rmSync(path, options) {
    validateRmOptions(options);
    getValidatedPath(path);
  },
  mkdir(path, options, callback) {
    let recursive = false;
    let args;
    if (typeof options === "function") {
      callback = options;
    } else if (typeof options === "number" || typeof options === "string") {
      const mode = parseFileMode(options, "mode");
      if (mode !== options) args = [path, mode, callback];
    } else if (options) {
      if (options.recursive !== undefined) recursive = options.recursive;
      if (options.mode !== undefined) {
        const mode = parseFileMode(options.mode, "options.mode");
        if (mode !== options.mode) args = [path, { ...options, mode }, callback];
      }
    }
    makeCallback(callback);
    getValidatedPath(path);
    validateBoolean(recursive, "options.recursive");
    return args;
  },
  mkdirSync(path, options) {
    let recursive = false;
    let args;
    if (typeof options === "number" || typeof options === "string") {
      const mode = parseFileMode(options, "mode");
      if (mode !== options) args = [path, mode];
    } else if (options) {
      if (options.recursive !== undefined) recursive = options.recursive;
      if (options.mode !== undefined) {
        const mode = parseFileMode(options.mode, "options.mode");
        if (mode !== options.mode) args = [path, { ...options, mode }];
      }
    }
    validateBoolean(recursive, "options.recursive");
    getValidatedPath(path);
    return args;
  },
  readdir(path, options, callback) {
    makeCallback(typeof options === "function" ? options : callback);
    options = getOptions(options);
    getValidatedPath(path);
    if (options.recursive != null) {
      validateBoolean(options.recursive, "options.recursive");
    }
  },
  readdirSync(path, options) {
    options = getOptions(options);
    getValidatedPath(path);
    if (options.recursive != null) {
      validateBoolean(options.recursive, "options.recursive");
    }
  },
  fstat(fd, options, callback) {
    if (typeof options === "function") callback = options;
    makeCallback(callback);
    return fdArg(arguments);
  },
  lstat(path, options, callback) {
    if (typeof options === "function") callback = options;
    makeCallback(callback);
    getValidatedPath(path);
  },
  stat(path, options, callback) {
    if (typeof options === "function") callback = options;
    makeCallback(callback);
    getValidatedPath(path);
  },
  statfs(path, options, callback) {
    if (typeof options === "function") callback = options;
    validateFunction(callback, "cb");
    getValidatedPath(path);
  },
  fstatSync(fd) {
    return fdArg(arguments);
  },
  lstatSync(path) {
    getValidatedPath(path);
  },
  statSync(path) {
    getValidatedPath(path);
  },
  statfsSync(path) {
    getValidatedPath(path);
  },
  readlink(path, options, callback) {
    makeCallback(typeof options === "function" ? options : callback);
    getOptions(options);
    getValidatedPath(path);
  },
  readlinkSync(path, options) {
    getOptions(options);
    getValidatedPath(path);
  },
  symlink(target, path, type_, callback_) {
    makeCallback(typeof type_ === "function" ? type_ : callback_);
    if (typeof type_ !== "function") validateOneOf(type_, "type", kSymlinkTypes);
    getValidatedPath(target, "target");
    getValidatedPath(path);
  },
  symlinkSync(target, path, type) {
    validateOneOf(type, "type", kSymlinkTypes);
    getValidatedPath(target, "target");
    getValidatedPath(path);
  },
  link(existingPath, newPath, callback) {
    makeCallback(callback);
    getValidatedPath(existingPath, "existingPath");
    getValidatedPath(newPath, "newPath");
  },
  linkSync(existingPath, newPath) {
    getValidatedPath(existingPath, "existingPath");
    getValidatedPath(newPath, "newPath");
  },
  unlink(path, callback) {
    makeCallback(callback);
    getValidatedPath(path);
  },
  unlinkSync(path) {
    getValidatedPath(path);
  },
  fchmod(fd, mode, callback) {
    const m = parseFileMode(mode, "mode");
    makeCallback(callback);
    getValidatedFd(fd);
    if (m !== mode) return [fd, m, callback];
  },
  fchmodSync(fd, mode) {
    const m = parseFileMode(mode, "mode");
    getValidatedFd(fd);
    if (m !== mode) return [fd, m];
  },
  lchmod(path, mode, callback) {
    validateFunction(callback, "cb");
    const m = parseFileMode(mode, "mode");
    getValidatedPath(path);
    if (m !== mode) return [path, m, callback];
  },
  lchmodSync(path, mode) {
    getValidatedPath(path);
    const m = parseFileMode(mode, "mode");
    if (m !== mode) return [path, m];
  },
  chmod(path, mode, callback) {
    getValidatedPath(path);
    const m = parseFileMode(mode, "mode");
    makeCallback(callback);
    if (m !== mode) return [path, m, callback];
  },
  chmodSync(path, mode) {
    getValidatedPath(path);
    const m = parseFileMode(mode, "mode");
    if (m !== mode) return [path, m];
  },
  lchown(path, uid, gid, callback) {
    makeCallback(callback);
    getValidatedPath(path);
    validateInteger(uid, "uid", -1, kMaxUserId);
    validateInteger(gid, "gid", -1, kMaxUserId);
  },
  lchownSync(path, uid, gid) {
    getValidatedPath(path);
    validateInteger(uid, "uid", -1, kMaxUserId);
    validateInteger(gid, "gid", -1, kMaxUserId);
  },
  fchown(fd, uid, gid, callback) {
    validateInteger(uid, "uid", -1, kMaxUserId);
    validateInteger(gid, "gid", -1, kMaxUserId);
    makeCallback(callback);
    getValidatedFd(fd);
  },
  fchownSync(fd, uid, gid) {
    validateInteger(uid, "uid", -1, kMaxUserId);
    validateInteger(gid, "gid", -1, kMaxUserId);
    getValidatedFd(fd);
  },
  chown(path, uid, gid, callback) {
    makeCallback(callback);
    getValidatedPath(path);
    validateInteger(uid, "uid", -1, kMaxUserId);
    validateInteger(gid, "gid", -1, kMaxUserId);
  },
  chownSync(path, uid, gid) {
    getValidatedPath(path);
    validateInteger(uid, "uid", -1, kMaxUserId);
    validateInteger(gid, "gid", -1, kMaxUserId);
  },
  utimes(path, atime, mtime, callback) {
    makeCallback(callback);
    getValidatedPath(path);
    toUnixTimestamp(atime);
    toUnixTimestamp(mtime);
  },
  utimesSync(path, atime, mtime) {
    getValidatedPath(path);
    toUnixTimestamp(atime);
    toUnixTimestamp(mtime);
  },
  futimes(fd, atime, mtime, callback) {
    toUnixTimestamp(atime, "atime");
    toUnixTimestamp(mtime, "mtime");
    makeCallback(callback);
    getValidatedFd(fd);
  },
  futimesSync(fd, atime, mtime) {
    toUnixTimestamp(atime, "atime");
    toUnixTimestamp(mtime, "mtime");
    getValidatedFd(fd);
  },
  lutimes(path, atime, mtime, callback) {
    makeCallback(callback);
    getValidatedPath(path);
    toUnixTimestamp(atime);
    toUnixTimestamp(mtime);
  },
  lutimesSync(path, atime, mtime) {
    getValidatedPath(path);
    toUnixTimestamp(atime);
    toUnixTimestamp(mtime);
  },
  fsync(fd, callback) {
    makeCallback(callback);
    getValidatedFd(fd);
  },
  fsyncSync(fd) {
    getValidatedFd(fd);
  },
  fdatasync(fd, callback) {
    makeCallback(callback);
    getValidatedFd(fd);
  },
  fdatasyncSync(fd) {
    getValidatedFd(fd);
  },
  mkdtemp(prefix, options, callback) {
    makeCallback(typeof options === "function" ? options : callback);
    getOptions(options);
    getValidatedPath(prefix, "prefix");
  },
  mkdtempSync(prefix, options) {
    getOptions(options);
    getValidatedPath(prefix, "prefix");
  },
  copyFile(src, dest, mode, callback) {
    if (typeof mode === "function") {
      callback = mode;
      mode = 0;
    }
    getValidatedPath(src, "src");
    getValidatedPath(dest, "dest");
    makeCallback(callback);
    getValidMode(mode, "copyFile");
  },
  copyFileSync(src, dest, mode) {
    getValidatedPath(src, "src");
    getValidatedPath(dest, "dest");
    getValidMode(mode, "copyFile");
  },
  realpath(p, options, callback) {
    if (typeof options !== "function") validateFunction(callback, "cb");
    getOptions(options);
    p = toPathIfFileURL(p);
    if (typeof p !== "string") p += "";
    validatePath(p);
  },
  realpathSync(p, options) {
    getOptions(options);
    p = toPathIfFileURL(p);
    if (typeof p !== "string") p += "";
    validatePath(p);
  },
  exists(path, callback) {
    validateFunction(callback, "cb");
  },
  opendir(path, options, callback) {
    callback = typeof options === "function" ? options : callback;
    validateFunction(callback, "callback");
    getValidatedPath(path);
    getOptions(options, { encoding: "utf8" });
  },
  opendirSync(path, options) {
    getValidatedPath(path);
    options = getOptions(options, { encoding: "utf8" });
    // Node opens the directory before the Dir constructor checks
    // bufferSize: a path that cannot be opened reports that instead.
    if (nodeFs.existsSync(path)) validateDirOptions(options);
  },
  cp(src, dest, options, callback) {
    if (typeof options === "function") {
      callback = options;
      options = undefined;
    }
    validateFunction(callback, "cb");
    validateCpOptions(options);
    getValidatedPath(src, "src");
    getValidatedPath(dest, "dest");
  },
  cpSync(src, dest, options) {
    validateCpOptions(options);
    getValidatedPath(src, "src");
    getValidatedPath(dest, "dest");
  },
  watch(filename, options, listener) {
    if (typeof options === "function") {
      listener = options;
    }
    getValidatedPath(filename);
    options = getOptions(options);
    if (options.encoding !== undefined && options.encoding !== "buffer") validateEncodingName(options.encoding);
    if (options.ignore !== undefined && options.ignore !== null) validateIgnore(options.ignore);
  },
  watchFile(filename, options, listener) {
    getValidatedPath(filename);
    if (options === null || typeof options !== "object") {
      listener = options;
      options = null;
    }
    validateFunction(listener, "listener");
    const interval = options?.interval ?? 5007;
    validateUint32(interval, "interval");
  },
  unwatchFile(filename) {
    getValidatedPath(filename);
  },
  createReadStream(path, options) {
    validateStreamOptions(path, options, true);
  },
  createWriteStream(path, options) {
    validateStreamOptions(path, options, false);
  },
};

function validateBuffer(buffer) {
  if (!isArrayBufferView(buffer)) {
    throw new ERR_INVALID_ARG_TYPE("buffer", ["Buffer", "TypedArray", "DataView"], buffer);
  }
}

function validateRecursiveRmdir(options) {
  // Node 26: rmdir's recursive option is gone; a truthy one is an error.
  if (options.recursive) {
    throw new ERR_INVALID_ARG_VALUE("options.recursive", options.recursive,
      "is no longer supported");
  }
}

function validateDirOptions(options) {
  const bufferSize = options.bufferSize === undefined ? 32 : options.bufferSize;
  validateUint32(bufferSize, "options.bufferSize", true);
}

function validateEncodingName(encoding) {
  if (!Buffer.isEncoding(encoding)) {
    throw new ERR_INVALID_ARG_VALUE("encoding", encoding, "is invalid encoding");
  }
}

export function validateIgnore(ignore) {
  const one = (v, name) => {
    if (typeof v === "string") {
      if (v.length === 0) throw new ERR_INVALID_ARG_VALUE(name, v, "must be a non-empty string");
      return;
    }
    if (v instanceof RegExp || typeof v === "function") return;
    throw new ERR_INVALID_ARG_TYPE(name, ["string", "RegExp", "Function"], v);
  };
  if (Array.isArray(ignore)) {
    for (let i = 0; i < ignore.length; i++) one(ignore[i], `options.ignore[${i}]`);
  } else {
    one(ignore, "options.ignore");
  }
}

// ReadStream/WriteStream constructor checks (lib/internal/fs/streams.js).
function validateStreamOptions(path, options, readable) {
  options = copyStreamOptions(options);
  if (options.fd == null) {
    getValidatedPath(path);
  }
  if (options.fs !== undefined && options.fs !== null) {
    validateStreamFs(options.fs, readable, options.fd);
  }
  if (options.highWaterMark != null) {
    const hwm = options.highWaterMark;
    if (!Number.isInteger(hwm) || hwm < 0) {
      throw new ERR_INVALID_ARG_VALUE("options.highWaterMark", hwm);
    }
  }
  if (readable) {
    if (options.start !== undefined) validateInteger(options.start, "start", 0);
    if (options.end === undefined) {
      options.end = Infinity;
    } else if (options.end !== Infinity) {
      validateInteger(options.end, "end", 0);
      if (options.start !== undefined && options.start > options.end) {
        throw new ERR_OUT_OF_RANGE("start", `<= "end" (here: ${options.end})`, options.start);
      }
    }
  } else {
    if (options.start !== undefined) validateInteger(options.start, "start", 0);
    if (options.flush != null) validateBoolean(options.flush, "options.flush");
  }
}

function copyStreamOptions(options) {
  if (options == null || typeof options === "function") return {};
  if (typeof options === "string") {
    assertEncoding(options);
    return { encoding: options };
  }
  if (options === null || typeof options !== "object") {
    throw new ERR_INVALID_ARG_TYPE("options", ["string", "Object"], options);
  }
  if (options.encoding !== undefined && options.encoding !== null && options.encoding !== "buffer") {
    assertEncoding(options.encoding);
  }
  return { ...options };
}

function validateStreamFs(stream, readable, fd) {
  const names = readable ? ["open", "read", "close"] : ["open", "write", "close"];
  const toCheck = fd == null ? names : names.slice(1);
  for (const fn of toCheck) {
    validateFunction(stream[fn], `options.fs.${fn}`);
  }
}

export { validateOneOf, validateString };
