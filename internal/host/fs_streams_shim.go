package host

// fsStreamsShim is fs.ReadStream / fs.WriteStream, behaving as Node's on
// top of the public stream API (_construct, _read/push, _write/_writev,
// _destroy).
//
// They are plain constructor functions, as Node's are, so that a subclass
// made the old way (`fs.ReadStream.call(this, path)`, graceful-fs) gets a
// stream in `this`, and its own open() is called in place of fs.open.
//
// `fd` may be a number or a fs/promises FileHandle, which then serves as
// the stream's fs; `fs` may supply replacement open, read, write, writev,
// close and fsync functions. The fs functions are looked up on each call,
// so ones patched later are the ones used.
const fsStreamsShim = `import fs, { ReadStream as RSForward, FileReadStream as FRSForward, WriteStream as WSForward, FileWriteStream as FWSForward } from "fs";
import { Readable, Writable, Stream, finished } from "stream";
import { createInterface } from "readline";
import { codes } from "noderati-internal:errors";
import { getOptions, getValidatedFd, getValidatedPath, toPathIfFileURL } from "noderati-internal:fs-validate";
import { validateBoolean, validateFunction, validateInteger } from "noderati-internal:validators";

const kFs = Symbol("kFs");
const kIsPerformingIO = Symbol("kIsPerformingIO");
const kIoDone = Symbol("kIoDone");
const kStreamFs = Symbol.for("noderati.fs.streamFs");
const errorOrDestroy = Stream[Symbol.for("noderati.stream.errorOrDestroy")];

// The options as a fresh object, inherited ones included.
function copyOptions(options) {
  options = getOptions(options, {});
  const copy = {};
  for (const key in options) copy[key] = options[key];
  copy.autoDestroy = copy.autoClose === undefined ? true : copy.autoClose;
  return copy;
}

// init gives stream its fs, fd, path, flags and mode; checkFs checks the
// functions of a given fs that this kind of stream calls.
function init(stream, path, options, defaultFlags, checkFs) {
  const fd = options.fd;
  if (fd == null) {
    stream[kFs] = options.fs || fs;
    validateFunction(stream[kFs].open, "options.fs.open");
    stream.fd = null;
  } else if (typeof fd === "object" && typeof fd[kStreamFs] === "function") {
    if (options.fs) throw new codes.ERR_METHOD_NOT_IMPLEMENTED("FileHandle with fs");
    const number = getValidatedFd(fd.fd);
    stream[kFs] = fd[kStreamFs](stream);
    stream.fd = number;
  } else if (typeof fd === "number") {
    stream[kFs] = options.fs || fs;
    stream.fd = getValidatedFd(fd);
  } else {
    throw new codes.ERR_INVALID_ARG_TYPE("options.fd", ["number", "FileHandle"], fd);
  }
  if (options.fs) {
    checkFs(stream, stream[kFs]);
    if (options.autoDestroy) validateFunction(stream[kFs].close, "options.fs.close");
  }
  if (fd == null) {
    stream.path = toPathIfFileURL(path);
    getValidatedPath(stream.path);
    stream.flags = options.flags === undefined ? defaultFlags : options.flags;
    stream.mode = options.mode === undefined ? 0o666 : options.mode;
  } else {
    stream.path = undefined;
    stream.flags = undefined;
    stream.mode = undefined;
  }
}

// construct is the streams' _construct: it opens the file, unless there is
// an fd already. An open() that a program put on the stream or its
// prototype is called instead, and reports by emitting 'open' or 'error'.
function construct(stream, callback) {
  if (typeof stream.fd === "number") {
    callback();
  } else if (typeof stream.open === "function") {
    const emit = stream.emit;
    stream.emit = function(...args) {
      if (args[0] === "open") {
        this.emit = emit;
        callback();
        Reflect.apply(emit, this, args);
      } else if (args[0] === "error") {
        this.emit = emit;
        callback(args[1]);
      } else {
        Reflect.apply(emit, this, args);
      }
    };
    stream.open();
  } else {
    stream[kFs].open(stream.path, stream.flags, stream.mode, (err, fd) => {
      if (err) {
        callback(err);
        return;
      }
      stream.fd = fd;
      callback();
      stream.emit("open", stream.fd);
      stream.emit("ready");
    });
  }
}

function closeFd(stream, err, callback) {
  if (stream.fd === null) {
    callback(err);
    return;
  }
  stream[kFs].close(stream.fd, (er) => callback(er || err));
  stream.fd = null;
}

// destroy is the streams' _destroy: after the operation in flight, sync the
// file if the stream is to be flushed, then close it.
function destroy(stream, err, callback) {
  const close = (er) => {
    if (stream.flush && stream.fd !== null) {
      stream[kFs].fsync(stream.fd, (syncError) => closeFd(stream, syncError || er, callback));
    } else {
      closeFd(stream, er, callback);
    }
  };
  if (stream[kIsPerformingIO]) stream.once(kIoDone, (er) => close(err || er));
  else close(err);
}

function defineAccessors(cls, stateName) {
  const check = (stream) => {
    if (stream === null || typeof stream !== "object" || stream[stateName] === undefined) {
      throw new codes.ERR_INVALID_THIS(cls.name);
    }
    return stream[stateName];
  };
  Object.defineProperty(cls.prototype, "autoClose", {
    get() { return check(this).autoDestroy; },
    set(value) { check(this).autoDestroy = value; },
  });
  Object.defineProperty(cls.prototype, "pending", {
    get() { return this.fd === null; },
    configurable: true,
  });
}

function checkReadFs(stream, fs) {
  validateFunction(fs.read, "options.fs.read");
}
// A given fs may write with write, writev or both.
function checkWriteFs(stream, fs) {
  const { write, writev } = fs;
  if (write || !writev) validateFunction(write, "options.fs.write");
  else stream._write = null;
  if (writev) validateFunction(writev, "options.fs.writev");
  else stream._writev = null;
}

function ReadStream(path, options) {
  if (!(this instanceof ReadStream)) return new ReadStream(path, options);
  options = copyOptions(options);
  if (options.highWaterMark === undefined) options.highWaterMark = 64 * 1024;
  init(this, path, options, "r", checkReadFs);
  this.start = options.start;
  this.end = options.end;
  this.pos = undefined;
  if (this.start !== undefined) {
    validateInteger(this.start, "start", 0);
    this.pos = this.start;
  }
  if (this.end === undefined) {
    this.end = Infinity;
  } else if (this.end !== Infinity) {
    validateInteger(this.end, "end", 0);
    if (this.start !== undefined && this.start > this.end) {
      throw new codes.ERR_OUT_OF_RANGE("start", '<= "end" (here: ' + this.end + ")", this.start);
    }
  }
  this.bytesRead = 0;
  this[kIsPerformingIO] = false;
  Readable.call(this, options);
}
Object.setPrototypeOf(ReadStream.prototype, Readable.prototype);
Object.setPrototypeOf(ReadStream, Readable);
defineAccessors(ReadStream, "_readableState");

ReadStream.prototype._construct = function _construct(callback) { construct(this, callback); };
ReadStream.prototype._read = function _read(size) {
  // Without a position, end counts from the first byte read.
  const left = this.end - (this.pos !== undefined ? this.pos : this.bytesRead) + 1;
  size = Math.min(left, size);
  if (size <= 0) {
    this.push(null);
    return;
  }
  const buffer = Buffer.allocUnsafeSlow(size);
  this[kIsPerformingIO] = true;
  this[kFs].read(this.fd, buffer, 0, size, this.pos, (err, bytesRead) => {
    this[kIsPerformingIO] = false;
    // destroy() is waiting for the read to be over.
    if (this.destroyed) {
      this.emit(kIoDone, err);
      return;
    }
    if (err) {
      errorOrDestroy(this, err);
      return;
    }
    if (bytesRead > 0) {
      if (this.pos !== undefined) this.pos += bytesRead;
      this.bytesRead += bytesRead;
      let chunk = buffer;
      if (bytesRead !== buffer.length) {
        // Not to keep the unused rest of the buffer alive.
        chunk = Buffer.allocUnsafeSlow(bytesRead);
        buffer.copy(chunk, 0, 0, bytesRead);
      }
      this.push(chunk);
    } else {
      this.push(null);
    }
  });
};
ReadStream.prototype._destroy = function _destroy(err, callback) { destroy(this, err, callback); };
ReadStream.prototype.close = function close(callback) {
  if (typeof callback === "function") finished(this, callback);
  this.destroy();
};

function WriteStream(path, options) {
  if (!(this instanceof WriteStream)) return new WriteStream(path, options);
  options = copyOptions(options);
  options.decodeStrings = true;
  init(this, path, options, "w", checkWriteFs);
  if (options.flush == null) {
    this.flush = false;
  } else {
    validateBoolean(options.flush, "options.flush");
    this.flush = options.flush;
  }
  if (this.flush && options.fs) validateFunction(this[kFs].fsync, "options.fs.fsync");
  this.start = options.start;
  this.pos = undefined;
  if (this.start !== undefined) {
    validateInteger(this.start, "start", 0);
    this.pos = this.start;
  }
  this.bytesWritten = 0;
  this[kIsPerformingIO] = false;
  Writable.call(this, options);
  if (options.encoding) this.setDefaultEncoding(options.encoding);
}
Object.setPrototypeOf(WriteStream.prototype, Writable.prototype);
Object.setPrototypeOf(WriteStream, Writable);
defineAccessors(WriteStream, "_writableState");

// How often in a row a write may make no progress (zero bytes, or EAGAIN).
const kMaxRetries = 5;

function noProgress(syscall) {
  const err = new Error("A system error occurred: undefined returned undefined (undefined)");
  err.name = "SystemError";
  err.code = "ERR_SYSTEM_ERROR";
  err.syscall = syscall;
  return err;
}

// writeAll writes all of data, going on after short writes and EAGAIN.
// With several buffers it uses writev.
function writeAll(stream, buffers, callback) {
  const syscall = buffers.length === 1 && stream[kFs].write ? "write" : "writev";
  let size = 0;
  for (const b of buffers) size += b.length;
  let position = stream.pos;
  if (stream.pos !== undefined) stream.pos += size;
  let retries = 0;
  const done = (err, written) => {
    if (err && err.code === "EAGAIN") {
      err = null;
      written = 0;
    }
    if (err || stream.destroyed) {
      callback(err);
      return;
    }
    stream.bytesWritten += written;
    retries = written ? 0 : retries + 1;
    size -= written;
    if (position !== undefined) position += written;
    if (retries > kMaxRetries) {
      callback(noProgress(syscall));
    } else if (size > 0) {
      if (written) {
        buffers = [(buffers.length === 1 ? buffers[0] : Buffer.concat(buffers)).subarray(written)];
      }
      write();
    } else {
      callback();
    }
  };
  const write = () => {
    if (syscall === "write") {
      stream[kFs].write(stream.fd, buffers[0], 0, buffers[0].length, position, done);
    } else {
      stream[kFs].writev(stream.fd, buffers, position, done);
    }
  };
  write();
}

function writeChunks(stream, buffers, callback) {
  stream[kIsPerformingIO] = true;
  writeAll(stream, buffers, (err) => {
    stream[kIsPerformingIO] = false;
    if (!stream.destroyed) {
      callback(err);
      return;
    }
    callback(err || new codes.ERR_STREAM_DESTROYED("write"));
    // destroy() is waiting for the write to be over.
    stream.emit(kIoDone, err);
  });
}

WriteStream.prototype._construct = function _construct(callback) { construct(this, callback); };
// Writable calls this when it has one chunk, unless a fs without write
// removed it.
WriteStream.prototype._write = function _write(data, encoding, callback) {
  writeChunks(this, [data], callback);
};
WriteStream.prototype._writev = function _writev(chunks, callback) {
  writeChunks(this, chunks.map((c) => c.chunk), callback);
};
WriteStream.prototype._destroy = function _destroy(err, callback) { destroy(this, err, callback); };
WriteStream.prototype.close = function close(callback) {
  if (callback) {
    if (this.closed) {
      process.nextTick(callback);
      return;
    }
    this.on("close", callback);
  }
  // Without autoClose, 'finish' alone would leave the file open.
  if (!this.autoClose) this.on("finish", this.destroy);
  this.end();
};
WriteStream.prototype.destroySoon = Writable.prototype.end;

Object.defineProperty(ReadStream, Symbol.for("noderati.fs.readLines"), {
  value: (input) => createInterface({ input, crlfDelay: Infinity }),
});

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
linkLazyClass(ReadStream, RSForward, FRSForward);
linkLazyClass(WriteStream, WSForward, FWSForward);

export { ReadStream, WriteStream };
export const FileReadStream = ReadStream;
export const FileWriteStream = WriteStream;

export function createReadStream(path, options) {
  return new ReadStream(path, options);
}
export function createWriteStream(path, options) {
  return new WriteStream(path, options);
}
`
