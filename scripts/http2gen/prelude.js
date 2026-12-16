// noderati-internal:http2, the internals under node:http2 (http2.js).
//
// Below this prelude are Node.js's own lib/internal/http2/util.js and
// compat.js (v26.3.0, MIT, Node.js contributors), kept as close to
// upstream as possible; every local change is marked "noderati:". The
// prelude supplies what they and core.js require from
// Node's internals (primordials, internal/errors, internal/validators,
// stream_base_commons) and a JS face over the Go protocol engine
// (http2_engine.go / http2_binding.go), which stands in for
// internalBinding('http2') and nghttp2.
import __EventEmitter, { addAbortListener as __addAbortListener } from "events";
import __fs from "fs";
import __http from "http";
import __net from "net";
import __tls from "tls";
import * as __stream from "stream";
import * as __timers from "timers";
import { AsyncResource as __AsyncResource } from "async_hooks";
import __dc from "diagnostics_channel";
import __assert from "assert";
import __util from "util";
import { Buffer } from "buffer";

const __goBinding = globalThis.__noderatiHttp2Binding;
const __inspect = __util.inspect;

// ---- primordials -----------------------------------------------------
const primordials = {
  ArrayFrom: Array.from,
  ArrayIsArray: Array.isArray,
  Boolean,
  Error,
  MathMax: Math.max,
  MathMin: Math.min,
  Number,
  NumberIsNaN: Number.isNaN,
  ObjectAssign: Object.assign,
  ObjectDefineProperty: Object.defineProperty,
  ObjectEntries: Object.entries,
  ObjectHasOwn: Object.hasOwn || ((o, k) => Object.prototype.hasOwnProperty.call(o, k)),
  ObjectKeys: Object.keys,
  Promise,
  Proxy,
  ReflectApply: Reflect.apply,
  ReflectGet: Reflect.get,
  ReflectGetPrototypeOf: Reflect.getPrototypeOf,
  ReflectSet: Reflect.set,
  SafeMap: Map,
  SafeSet: Set,
  String,
  StringFromCharCode: String.fromCharCode,
  Symbol,
  SymbolAsyncDispose: Symbol.asyncDispose,
  SymbolDispose: Symbol.dispose,
  Uint32Array,
  Uint8Array,
};

// ---- internal/errors -------------------------------------------------
const kIsNodeError = Symbol("kIsNodeError");
const __messages = new Map();
const codes = {};

function __formatMessage(key, args, self) {
  const msg = __messages.get(key);
  if (typeof msg === "function") return Reflect.apply(msg, self, args);
  if (args.length === 0) return msg;
  return __util.format(msg, ...args);
}

function getMessage(key, args, self) {
  return __formatMessage(key, args, self);
}

function makeNodeErrorWithCode(Base, key) {
  return function NodeError(...args) {
    const error = new Base();
    const message = __formatMessage(key, args, error);
    Object.defineProperty(error, kIsNodeError, { value: true, enumerable: false, writable: false, configurable: true });
    Object.defineProperty(error, "message", { value: message, enumerable: false, writable: true, configurable: true });
    Object.defineProperty(error, "toString", {
      value() { return `${this.name} [${key}]: ${this.message}`; },
      enumerable: false, writable: true, configurable: true,
    });
    error.code = key;
    try {
      const stack = new Base(message).stack;
      if (typeof stack === "string") {
        const nl = stack.indexOf("\n");
        Object.defineProperty(error, "stack", {
          value: `${Base.name} [${key}]: ${message}` + (nl >= 0 ? stack.slice(nl) : ""),
          enumerable: false, writable: true, configurable: true,
        });
      }
    } catch {}
    return error;
  };
}

class HideStackFramesError {}

function E(sym, val, def, ...otherClasses) {
  __messages.set(sym, val);
  const ctor = makeNodeErrorWithCode(def, sym);
  ctor.HideStackFramesError = ctor;
  for (const clazz of otherClasses) {
    if (clazz === HideStackFramesError) continue;
    const c = makeNodeErrorWithCode(clazz, sym);
    c.HideStackFramesError = c;
    ctor[clazz.name] = c;
  }
  codes[sym] = ctor;
}

function hideStackFrames(fn) {
  function wrapped(...args) { return Reflect.apply(fn, this, args); }
  wrapped.withoutStackTrace = fn;
  return wrapped;
}

const __classRegExp = /^[A-Z][a-zA-Z0-9]*$/;
const __kTypes = ["string", "function", "number", "object", "Function", "Object", "boolean", "bigint", "symbol"];

function __formatList(array, type = "and") {
  return array.length < 3 ? array.join(` ${type} `) :
    `${array.slice(0, -1).join(", ")}, ${type} ${array[array.length - 1]}`;
}

function determineSpecificType(value) {
  if (value === null) return "null";
  if (value === undefined) return "undefined";
  const type = typeof value;
  switch (type) {
    case "bigint": return `type bigint (${value}n)`;
    case "number":
      if (value === 0) return 1 / value === -Infinity ? "type number (-0)" : "type number (0)";
      if (value !== value) return "type number (NaN)";
      if (value === Infinity) return "type number (Infinity)";
      if (value === -Infinity) return "type number (-Infinity)";
      return `type number (${value})`;
    case "boolean": return value ? "type boolean (true)" : "type boolean (false)";
    case "symbol": return `type symbol (${String(value)})`;
    case "function": return `function ${value.name}`;
    case "object":
      if (value.constructor && "name" in value.constructor) return `an instance of ${value.constructor.name}`;
      return `${__inspect(value, { depth: -1 })}`;
    case "string": {
      if (value.length > 28) value = `${value.slice(0, 25)}...`;
      if (value.indexOf("'") === -1) return `type string ('${value}')`;
      return `type string (${JSON.stringify(value)})`;
    }
    default: {
      let inspected = __inspect(value, { colors: false });
      if (inspected.length > 28) inspected = `${inspected.slice(0, 25)}...`;
      return `type ${type} (${inspected})`;
    }
  }
}

function __addNumericalSeparator(val) {
  let res = "";
  let i = val.length;
  const start = val[0] === "-" ? 1 : 0;
  for (; i >= start + 4; i -= 3) res = `_${val.slice(i - 3, i)}${res}`;
  return `${val.slice(0, i)}${res}`;
}

E("ERR_HTTP2_ALTSVC_INVALID_ORIGIN", "HTTP/2 ALTSVC frames require a valid origin", TypeError);
E("ERR_HTTP2_ALTSVC_LENGTH", "HTTP/2 ALTSVC frames are limited to 16382 bytes", TypeError);
E("ERR_HTTP2_CONNECT_AUTHORITY", ":authority header is required for CONNECT requests", Error);
E("ERR_HTTP2_CONNECT_PATH", "The :path header is forbidden for CONNECT requests", Error);
E("ERR_HTTP2_CONNECT_SCHEME", "The :scheme header is forbidden for CONNECT requests", Error);
E("ERR_HTTP2_GOAWAY_SESSION", "New streams cannot be created after receiving a GOAWAY", Error);
E("ERR_HTTP2_HEADERS_AFTER_RESPOND", "Cannot specify additional headers after response initiated", Error);
E("ERR_HTTP2_HEADERS_SENT", "Response has already been initiated.", Error);
E("ERR_HTTP2_HEADER_SINGLE_VALUE", 'Header field "%s" must only have a single value', TypeError);
E("ERR_HTTP2_INFO_STATUS_NOT_ALLOWED", "Informational status codes cannot be used", RangeError);
E("ERR_HTTP2_INVALID_CONNECTION_HEADERS", 'HTTP/1 Connection specific headers are forbidden: "%s"', TypeError);
E("ERR_HTTP2_INVALID_HEADER_VALUE", 'Invalid value "%s" for header "%s"', TypeError, HideStackFramesError);
E("ERR_HTTP2_INVALID_INFO_STATUS", "Invalid informational status code: %s", RangeError);
E("ERR_HTTP2_INVALID_ORIGIN", "HTTP/2 ORIGIN frames require a valid origin", TypeError);
E("ERR_HTTP2_INVALID_PACKED_SETTINGS_LENGTH", "Packed settings length must be a multiple of six", RangeError);
E("ERR_HTTP2_INVALID_PSEUDOHEADER", '"%s" is an invalid pseudoheader or is used incorrectly', TypeError, HideStackFramesError);
E("ERR_HTTP2_INVALID_SESSION", "The session has been destroyed", Error);
E("ERR_HTTP2_INVALID_SETTING_VALUE",
  function(name, actual, min = undefined, max = undefined) {
    this.actual = actual;
    if (min !== undefined) {
      this.min = min;
      this.max = max;
    }
    return `Invalid value for setting "${name}": ${actual}`;
  }, TypeError, RangeError, HideStackFramesError);
E("ERR_HTTP2_INVALID_STREAM", "The stream has been destroyed", Error);
E("ERR_HTTP2_MAX_PENDING_SETTINGS_ACK", "Maximum number of pending settings acknowledgements", Error);
E("ERR_HTTP2_NESTED_PUSH", "A push stream cannot initiate another push stream.", Error);
E("ERR_HTTP2_NO_MEM", "Out of memory", Error);
E("ERR_HTTP2_NO_SOCKET_MANIPULATION", "HTTP/2 sockets should not be directly manipulated (e.g. read and written)", Error);
E("ERR_HTTP2_ORIGIN_LENGTH", "HTTP/2 ORIGIN frames are limited to 16382 bytes", TypeError);
E("ERR_HTTP2_OUT_OF_STREAMS", "No stream ID is available because maximum stream ID has been reached", Error);
E("ERR_HTTP2_PAYLOAD_FORBIDDEN", "Responses with %s status must not have a payload", Error);
E("ERR_HTTP2_PING_CANCEL", "HTTP2 ping cancelled", Error);
E("ERR_HTTP2_PING_LENGTH", "HTTP2 ping payload must be 8 bytes", RangeError);
E("ERR_HTTP2_PSEUDOHEADER_NOT_ALLOWED", "Cannot set HTTP/2 pseudo-headers", TypeError, HideStackFramesError);
E("ERR_HTTP2_PUSH_DISABLED", "HTTP/2 client has disabled push streams", Error);
E("ERR_HTTP2_SEND_FILE", "Directories cannot be sent", Error);
E("ERR_HTTP2_SEND_FILE_NOSEEK", "Offset or length can only be specified for regular files", Error);
E("ERR_HTTP2_SESSION_ERROR", "Session closed with error code %s", Error);
E("ERR_HTTP2_SETTINGS_CANCEL", "HTTP2 session settings canceled", Error);
E("ERR_HTTP2_SOCKET_BOUND", "The socket is already bound to an Http2Session", Error);
E("ERR_HTTP2_SOCKET_UNBOUND", "The socket has been disconnected from the Http2Session", Error);
E("ERR_HTTP2_STATUS_101", "HTTP status code 101 (Switching Protocols) is forbidden in HTTP/2", Error);
E("ERR_HTTP2_STATUS_INVALID", "Invalid status code: %s", RangeError);
E("ERR_HTTP2_STREAM_CANCEL", function(error) {
  let msg = "The pending stream has been canceled";
  if (error) {
    this.cause = error;
    if (typeof error.message === "string")
      msg += ` (caused by: ${error.message})`;
  }
  return msg;
}, Error);
E("ERR_HTTP2_STREAM_ERROR", "Stream closed with error code %s", Error);
E("ERR_HTTP2_STREAM_SELF_DEPENDENCY", "A stream cannot depend on itself", Error);
E("ERR_HTTP2_TOO_MANY_CUSTOM_SETTINGS", "Number of custom settings exceeds MAX_ADDITIONAL_SETTINGS", Error);
E("ERR_HTTP2_TOO_MANY_INVALID_FRAMES", "Too many invalid HTTP/2 frames", Error);
E("ERR_HTTP2_TRAILERS_ALREADY_SENT", "Trailing headers have already been sent", Error);
E("ERR_HTTP2_TRAILERS_NOT_READY", "Trailing headers cannot be sent until after the wantTrailers event is emitted", Error);
E("ERR_HTTP2_UNSUPPORTED_PROTOCOL", 'protocol "%s" is unsupported.', Error);
E("ERR_INVALID_ARG_TYPE",
  (name, expected, actual) => {
    if (!Array.isArray(expected)) expected = [expected];
    let msg = "The ";
    if (name.endsWith(" argument")) {
      msg += `${name} `;
    } else {
      const type = name.includes(".") ? "property" : "argument";
      msg += `"${name}" ${type} `;
    }
    msg += "must be ";
    const types = [];
    const instances = [];
    const other = [];
    for (const value of expected) {
      if (__kTypes.includes(value)) types.push(value.toLowerCase());
      else if (__classRegExp.exec(value) !== null) instances.push(value);
      else other.push(value);
    }
    if (instances.length > 0) {
      const pos = types.indexOf("object");
      if (pos !== -1) {
        types.splice(pos, 1);
        instances.push("Object");
      }
    }
    if (types.length > 0) {
      msg += `${types.length > 1 ? "one of type" : "of type"} ${__formatList(types, "or")}`;
      if (instances.length > 0 || other.length > 0) msg += " or ";
    }
    if (instances.length > 0) {
      msg += `an instance of ${__formatList(instances, "or")}`;
      if (other.length > 0) msg += " or ";
    }
    if (other.length > 0) {
      if (other.length > 1) {
        msg += `one of ${__formatList(other, "or")}`;
      } else {
        if (other[0].toLowerCase() !== other[0]) msg += "an ";
        msg += `${other[0]}`;
      }
    }
    msg += `. Received ${determineSpecificType(actual)}`;
    return msg;
  }, TypeError, HideStackFramesError);
E("ERR_INVALID_ARG_VALUE", (name, value, reason = "is invalid") => {
  let inspected = __inspect(value);
  if (inspected.length > 128) inspected = `${inspected.slice(0, 128)}...`;
  const type = name.includes(".") ? "property" : "argument";
  return `The ${type} '${name}' ${reason}. Received ${inspected}`;
}, TypeError, RangeError, HideStackFramesError);
E("ERR_INVALID_CHAR", (name, field = undefined) => {
  let msg = `Invalid character in ${name}`;
  if (field !== undefined) msg += ` ["${field}"]`;
  return msg;
}, TypeError, HideStackFramesError);
E("ERR_INVALID_HTTP_TOKEN", '%s must be a valid HTTP token ["%s"]', TypeError, HideStackFramesError);
E("ERR_OUT_OF_RANGE",
  (str, range, input, replaceDefaultBoolean = false) => {
    let msg = replaceDefaultBoolean ? str : `The value of "${str}" is out of range.`;
    let received;
    if (Number.isInteger(input) && Math.abs(input) > 2 ** 32) {
      received = __addNumericalSeparator(String(input));
    } else if (typeof input === "bigint") {
      received = String(input);
      if (input > 2n ** 32n || input < -(2n ** 32n)) received = __addNumericalSeparator(received);
      received += "n";
    } else {
      received = __inspect(input);
    }
    msg += ` It must be ${range}. Received ${received}`;
    return msg;
  }, RangeError, HideStackFramesError);
E("ERR_SOCKET_CLOSED", "Socket is closed", Error);
E("ERR_STREAM_WRITE_AFTER_END", "write after end", Error);
E("ERR_HTTP_HEADERS_SENT", "Cannot %s headers after they are sent to the client", Error);

class AbortError extends Error {
  constructor(message = "The operation was aborted", options = undefined) {
    super(message, options);
    this.code = "ABORT_ERR";
    this.name = "AbortError";
  }
}

function aggregateTwoErrors(innerError, outerError) {
  if (innerError && outerError && innerError !== outerError) {
    if (Array.isArray(outerError.errors)) {
      outerError.errors.push(innerError);
      return outerError;
    }
    const err = new AggregateError([outerError, innerError], outerError.message);
    err.code = outerError.code;
    return err;
  }
  return innerError || outerError;
}

// ---- internal/validators ---------------------------------------------
const { ERR_INVALID_ARG_TYPE: __E_ARG_TYPE, ERR_OUT_OF_RANGE: __E_RANGE, ERR_INVALID_ARG_VALUE: __E_ARG_VALUE } = codes;
const __isArrayBufferView = ArrayBuffer.isView;
const validators = {
  isUint32: (value) => value === (value >>> 0),
  validateAbortSignal: hideStackFrames((signal, name) => {
    if (signal !== undefined && (signal === null || typeof signal !== "object" || !("aborted" in signal)))
      throw new __E_ARG_TYPE(name, "AbortSignal", signal);
  }),
  validateBoolean: hideStackFrames((value, name) => {
    if (typeof value !== "boolean") throw new __E_ARG_TYPE(name, "boolean", value);
  }),
  validateBuffer: hideStackFrames((buffer, name = "buffer") => {
    if (!__isArrayBufferView(buffer)) throw new __E_ARG_TYPE(name, ["Buffer", "TypedArray", "DataView"], buffer);
  }),
  validateFunction: hideStackFrames((value, name) => {
    if (typeof value !== "function") throw new __E_ARG_TYPE(name, "Function", value);
  }),
  validateInt32: hideStackFrames((value, name, min = -2147483648, max = 2147483647) => {
    if (typeof value !== "number") throw new __E_ARG_TYPE(name, "number", value);
    if (!Number.isInteger(value)) throw new __E_RANGE(name, "an integer", value);
    if (value < min || value > max) throw new __E_RANGE(name, `>= ${min} && <= ${max}`, value);
  }),
  validateInteger: hideStackFrames((value, name, min = Number.MIN_SAFE_INTEGER, max = Number.MAX_SAFE_INTEGER) => {
    if (typeof value !== "number") throw new __E_ARG_TYPE(name, "number", value);
    if (!Number.isInteger(value)) throw new __E_RANGE(name, "an integer", value);
    if (value < min || value > max) throw new __E_RANGE(name, `>= ${min} && <= ${max}`, value);
  }),
  validateNumber: hideStackFrames((value, name, min = undefined, max) => {
    if (typeof value !== "number") throw new __E_ARG_TYPE(name, "number", value);
    if ((min != null && value < min) || (max != null && value > max) ||
        ((min != null || max != null) && Number.isNaN(value))) {
      throw new __E_RANGE(
        name,
        `${min != null ? `>= ${min}` : ""}${min != null && max != null ? " && " : ""}${max != null ? `<= ${max}` : ""}`,
        value);
    }
  }),
  validateString: hideStackFrames((value, name) => {
    if (typeof value !== "string") throw new __E_ARG_TYPE(name, "string", value);
  }),
  validateUint32: hideStackFrames((value, name, positive = false) => {
    if (typeof value !== "number") throw new __E_ARG_TYPE(name, "number", value);
    if (!Number.isInteger(value)) throw new __E_RANGE(name, "an integer", value);
    const min = positive ? 1 : 0;
    const max = 4294967295;
    if (value < min || value > max) throw new __E_RANGE(name, `>= ${min} && <= ${max}`, value);
  }),
  validateObject: hideStackFrames((value, name, options = 0) => {
    if (options === 0) {
      if (value === null || Array.isArray(value) || typeof value !== "object")
        throw new __E_ARG_TYPE(name, "Object", value);
    } else {
      if ((options & 1) === 0 && value === null) throw new __E_ARG_TYPE(name, "Object", value);
      if ((options & 2) === 0 && Array.isArray(value)) throw new __E_ARG_TYPE(name, "Object", value);
      const t = typeof value;
      if (t !== "object" && ((options & 4) === 0 || t !== "function")) throw new __E_ARG_TYPE(name, "Object", value);
    }
  }),
};
const __linkValueRegExp = /^(?:<[^>\r\n]*>)(?:\s*;\s*[^;"\s]+(?:=(")?[^;"\s]*\1)?)*$/;
const __validateLinkHeaderFormat = hideStackFrames((value, name) => {
  if (typeof value === "undefined" || !__linkValueRegExp.exec(value)) {
    throw new __E_ARG_VALUE(name, value, 'must be an array or string of format "</styles.css>; rel=preload; as=style"');
  }
});
validators.validateLinkHeaderValue = hideStackFrames((hints) => {
  if (typeof hints === "string") {
    __validateLinkHeaderFormat.withoutStackTrace(hints, "hints");
    return hints;
  } else if (Array.isArray(hints)) {
    const hintsLength = hints.length;
    let result = "";
    if (hintsLength === 0) return result;
    for (let i = 0; i < hintsLength; i++) {
      const link = hints[i];
      __validateLinkHeaderFormat.withoutStackTrace(link, "hints");
      result += link;
      if (i !== hintsLength - 1) result += ", ";
    }
    return result;
  }
  throw new __E_ARG_VALUE("hints", hints, 'must be an array or string of format "</styles.css>; rel=preload; as=style"');
});

// ---- internal/util ---------------------------------------------------
const kEmptyObject = Object.freeze({ __proto__: null });
const __deprecated = new Set();
function deprecate(fn, msg, code) {
  function deprecated(...args) {
    if (!process.noDeprecation && !__deprecated.has(code || msg)) {
      __deprecated.add(code || msg);
      process.emitWarning(msg, "DeprecationWarning", code);
    }
    if (new.target) return Reflect.construct(fn, args, new.target);
    return Reflect.apply(fn, this, args);
  }
  Object.defineProperty(deprecated, "name", { value: fn.name, configurable: true });
  return deprecated;
}
function deprecateProperty(name, msg, code) {
  return (options) => {
    if (options != null && typeof options === "object" && options[name] !== undefined &&
        !process.noDeprecation && !__deprecated.has(code)) {
      __deprecated.add(code);
      process.emitWarning(msg, "DeprecationWarning", code);
    }
  };
}
const internalUtil = {
  assignFunctionName(name, fn) {
    Object.defineProperty(fn, "name", { value: typeof name === "symbol" ? `[${name.description}]` : name, configurable: true });
    return fn;
  },
  assertCrypto() {},
  customInspectSymbol: Symbol.for("nodejs.util.inspect.custom"),
  kEmptyObject,
  promisify: __util.promisify,
  deprecate,
  deprecateProperty,
};

// ---- timers / stream_base_commons -------------------------------------
const kTimeout = Symbol("timeout");
const owner_symbol = Symbol("owner_symbol");
const async_id_symbol = Symbol("asyncId");
const kAfterAsyncWrite = Symbol("kAfterAsyncWrite");
const kMaybeDestroy = Symbol("kMaybeDestroy");
const kUpdateTimer = Symbol("kUpdateTimer");
const kHandle = Symbol("kHandle");
const kSession = Symbol("kSession");
const kBoundSession = Symbol("kBoundSession");
const UV_EOF = -4095;

function __getTimerDuration(msecs, name) {
  validators.validateNumber(msecs, name);
  if (msecs < 0 || !Number.isFinite(msecs)) throw new __E_RANGE(name, "a non-negative finite number", msecs);
  if (msecs > 2147483647) return 1;
  return msecs;
}

function setStreamTimeout(msecs, callback) {
  if (this.destroyed) return this;
  this.timeout = msecs;
  msecs = __getTimerDuration(msecs, "msecs");
  clearTimeout(this[kTimeout]);
  if (msecs === 0) {
    if (callback !== undefined) {
      validators.validateFunction(callback, "callback");
      this.removeListener("timeout", callback);
    }
  } else {
    const t = setTimeout(this._onTimeout.bind(this), msecs);
    if (t && typeof t.unref === "function") t.unref();
    this[kTimeout] = t;
    if (this[kSession]) this[kSession][kUpdateTimer]();
    if (this[kBoundSession]) this[kBoundSession][kUpdateTimer]();
    if (callback !== undefined) {
      validators.validateFunction(callback, "callback");
      this.once("timeout", callback);
    }
  }
  return this;
}

function __uvException(code, syscall) {
  const err = new Error(`${syscall} ${code < 0 ? "EPIPE" : code}`);
  err.code = "EPIPE";
  err.syscall = syscall;
  return err;
}

// noderati: the stream handle's writeData(buf, cb) replaces StreamBase's
// writeBuffer/writev; cb runs once the bytes have been handed to the socket.
function writeGeneric(self, data, encoding, cb) {
  const buf = typeof data === "string" ? Buffer.from(data, encoding) : data;
  const req = { bytes: buf.length, async: true };
  const err = self[kHandle].writeData(buf, () => {
    self[kAfterAsyncWrite](req);
    cb();
  });
  if (err < 0) {
    self[kAfterAsyncWrite](req);
    process.nextTick(cb, __uvException(err, "write"));
  }
  return req;
}

function writevGeneric(self, data, cb) {
  const chunks = [];
  for (let i = 0; i < data.length; i++) {
    const c = data[i].chunk;
    chunks.push(typeof c === "string" ? Buffer.from(c, data[i].encoding) : c);
  }
  const buf = chunks.length === 1 ? chunks[0] : Buffer.concat(chunks);
  return writeGeneric(self, buf, "", cb);
}

// noderati: the engine calls handle.onread(buf) per DATA chunk and
// handle.onread(null) at END_STREAM.
function onStreamRead(buf) {
  const handle = this;
  const stream = this[owner_symbol];
  if (!stream) return;
  stream[kUpdateTimer]();
  if (buf !== null && buf !== undefined) {
    if (stream.destroyed) return;
    const ret = stream.push(buf);
    if (!ret) {
      handle.reading = false;
      if (!stream.destroyed) handle.readStop();
    }
    return ret;
  }
  if (stream._readableState.endEmitted) {
    if (stream[kMaybeDestroy]) stream[kMaybeDestroy]();
  } else {
    if (stream[kMaybeDestroy]) stream.on("end", stream[kMaybeDestroy]);
    stream.push(null);
    stream.read(0);
  }
}

// ---- internalBinding('http2') ------------------------------------------
const IDX_SETTINGS_COUNT = 7;
const __settingsBuffer = new Uint32Array(IDX_SETTINGS_COUNT + 1 + 1 + 2 * 10);
const __optionsBuffer = new Uint32Array(14);
const __sessionState = new Float64Array(9);
const __streamState = new Float64Array(6);
const __optionNames = [
  "maxDeflateDynamicTableSize", "maxReservedRemoteStreams", "maxSendHeaderBlockLength",
  "peerMaxConcurrentStreams", "paddingStrategy", "maxHeaderListPairs", "maxOutstandingPings",
  "maxOutstandingSettings", "maxSessionMemory", "maxSettings", "streamResetRate",
  "streamResetBurst", "strictFieldWhitespaceValidation",
];
const __settingIds = [1, 2, 4, 5, 3, 6, 8];

function __settingsEntriesFromBuffer() {
  const flags = __settingsBuffer[IDX_SETTINGS_COUNT];
  const out = [];
  // in SETTINGS id order, as Node's HTTP2_SETTINGS list does
  for (const i of [0, 1, 4, 2, 3, 5, 6]) {
    if (flags & (1 << i)) out.push(__settingIds[i], __settingsBuffer[i]);
  }
  const n = __settingsBuffer[IDX_SETTINGS_COUNT + 1];
  for (let i = 0; i < n; i++) {
    out.push(__settingsBuffer[IDX_SETTINGS_COUNT + 1 + 2 * i + 1], __settingsBuffer[IDX_SETTINGS_COUNT + 1 + 2 * i + 2]);
  }
  return out;
}

function __settingsIntoBuffer(arr) {
  // arr: [headerTableSize, enablePush, initialWindowSize, maxFrameSize,
  //       maxConcurrentStreams, maxHeaderListSize, enableConnectProtocol,
  //       ...customId, customValue]
  const order = [0, 1, 2, 3, 4, 5, 6];
  __settingsBuffer[0] = arr[0];
  __settingsBuffer[1] = arr[1];
  __settingsBuffer[2] = arr[2];
  __settingsBuffer[3] = arr[3];
  __settingsBuffer[4] = arr[4];
  __settingsBuffer[5] = arr[5];
  __settingsBuffer[6] = arr[6];
  void order;
  let n = 0;
  for (let i = 7; i + 1 < arr.length && n < 10; i += 2, n++) {
    __settingsBuffer[IDX_SETTINGS_COUNT + 1 + 2 * n + 1] = arr[i];
    __settingsBuffer[IDX_SETTINGS_COUNT + 1 + 2 * n + 2] = arr[i + 1];
  }
  __settingsBuffer[IDX_SETTINGS_COUNT + 1] = n;
}

function __optionsFromBuffer() {
  const flags = __optionsBuffer[13];
  const o = {};
  for (let i = 0; i < __optionNames.length; i++) {
    if (flags & (1 << i)) o[__optionNames[i]] = __optionsBuffer[i];
  }
  return o;
}

let __remoteCustomSettingIds = null;

class __Http2SessionHandle {
  constructor(type) {
    const opts = __optionsFromBuffer();
    if (__pendingSessionLimits) {
      Object.assign(opts, __pendingSessionLimits);
      __pendingSessionLimits = null;
    }
    const h = __goBinding.Session(type, opts);
    const goSettings = h.settings;
    h.settings = function settings(cb) { return goSettings(cb, __settingsEntriesFromBuffer()); };
    const goLocal = h.localSettings;
    h.localSettings = function localSettings() { __settingsIntoBuffer(goLocal()); };
    const goRemote = h.remoteSettings;
    const remoteIds = __remoteCustomSettingIds;
    __remoteCustomSettingIds = null;
    h.remoteSettings = function remoteSettings() {
      const arr = goRemote();
      if (remoteIds) {
        const filtered = arr.slice(0, 7);
        for (let i = 7; i + 1 < arr.length; i += 2) {
          if (remoteIds.includes(arr[i])) filtered.push(arr[i], arr[i + 1]);
        }
        __settingsIntoBuffer(filtered);
      } else {
        __settingsIntoBuffer(arr.slice(0, 7));
      }
    };
    const goState = h.refreshState;
    h.refreshState = function refreshState() {
      const arr = goState();
      for (let i = 0; i < arr.length; i++) __sessionState[i] = arr[i];
    };
    h.fields = new Uint8Array(24);
    return h;
  }
}
let __pendingSessionLimits = null;
function __setSessionLimits(o) { __pendingSessionLimits = o; }
function __setRemoteCustomSettingIds(a) { __remoteCustomSettingIds = a; }

const __constants = __CONSTANTS_LITERAL__;
for (const [k, v] of [
  ["NGHTTP2_HCAT_REQUEST", 0], ["NGHTTP2_HCAT_RESPONSE", 1], ["NGHTTP2_HCAT_PUSH_RESPONSE", 2],
  ["NGHTTP2_HCAT_HEADERS", 3], ["NGHTTP2_NV_FLAG_NONE", 0], ["NGHTTP2_NV_FLAG_NO_INDEX", 1],
  ["NGHTTP2_ERR_DEFERRED", -508], ["NGHTTP2_ERR_STREAM_ID_NOT_AVAILABLE", -509],
  ["NGHTTP2_ERR_INVALID_ARGUMENT", -501], ["NGHTTP2_ERR_STREAM_CLOSED", -510],
  ["NGHTTP2_ERR_NOMEM", -901], ["STREAM_OPTION_EMPTY_PAYLOAD", 1], ["STREAM_OPTION_GET_TRAILERS", 2],
]) {
  Object.defineProperty(__constants, k, { value: v, enumerable: false, writable: false, configurable: false });
}

const __nameForErrorCode = [
  "NGHTTP2_NO_ERROR", "NGHTTP2_PROTOCOL_ERROR", "NGHTTP2_INTERNAL_ERROR", "NGHTTP2_FLOW_CONTROL_ERROR",
  "NGHTTP2_SETTINGS_TIMEOUT", "NGHTTP2_STREAM_CLOSED", "NGHTTP2_FRAME_SIZE_ERROR", "NGHTTP2_REFUSED_STREAM",
  "NGHTTP2_CANCEL", "NGHTTP2_COMPRESSION_ERROR", "NGHTTP2_CONNECT_ERROR", "NGHTTP2_ENHANCE_YOUR_CALM",
  "NGHTTP2_INADEQUATE_SECURITY", "NGHTTP2_HTTP_1_1_REQUIRED",
];

const http2Binding = {
  constants: __constants,
  nameForErrorCode: __nameForErrorCode,
  settingsBuffer: __settingsBuffer,
  optionsBuffer: __optionsBuffer,
  sessionState: __sessionState,
  streamState: __streamState,
  kBitfield: 0,
  kSessionPriorityListenerCount: 1,
  kSessionFrameErrorListenerCount: 2,
  kSessionMaxInvalidFrames: 4,
  kSessionMaxRejectedStreams: 8,
  kSessionUint8FieldCount: 12,
  kSessionHasRemoteSettingsListeners: 0,
  kSessionRemoteSettingsIsUpToDate: 1,
  kSessionHasPingListeners: 2,
  kSessionHasAltsvcListeners: 3,
  Http2Session: __Http2SessionHandle,
  nghttp2ErrorString: (code) => __goBinding.nghttp2ErrorString(code),
  refreshDefaultSettings() {
    __settingsIntoBuffer([4096, 1, 65535, 16384, 4294967295, 65535, 0]);
    __settingsBuffer[IDX_SETTINGS_COUNT] = 0x7f;
    __settingsBuffer[IDX_SETTINGS_COUNT + 1] = 0;
  },
  packSettings: () => __goBinding.packSettings(__settingsEntriesFromBuffer()),
  setCallbackFunctions: (...fns) => __goBinding.setCallbackFunctions(...fns),
};

function __fillStreamState(arr) {
  for (let i = 0; i < arr.length; i++) __streamState[i] = arr[i];
}

// noderati: in place of handle.consume(socket._handle). The session handle
// is fed from the socket's 'data' events and writes through socket.write,
// so any Duplex works (Node wraps non-native ones in a JSStreamSocket).
function __attachSocket(handle, socket) {
  socket.on("data", (buf) => {
    if (typeof buf === "string") buf = Buffer.from(buf);
    handle.receive(buf);
  });
  handle.onflush = (buf) => {
    if (socket.destroyed || socket.writableEnded || !socket.writable) {
      process.nextTick(() => handle.afterWrite());
      return;
    }
    // Like JSStreamSocket's doWrite, completion is dispatched in a later
    // turn (setImmediate) after the socket accepted the bytes.
    socket.write(buf, () => setImmediate(() => handle.afterWrite()));
  };
  handle.onschedule = () => {
    setImmediate(() => handle.send());
  };
}

// noderati: in place of FileHandle + StreamPipe (respondWithFD/File).
function __startFilePipe(self, fd, offset, length, onDone) {
  const chunkSize = 64 * 1024;
  let pos = offset >= 0 ? offset : null;
  let remaining = length >= 0 ? length : Infinity;
  let finished = false;
  const finish = (err) => {
    if (finished) return;
    finished = true;
    onDone(err);
  };
  const end = () => {
    const h = self[kHandle];
    if (h) h.shutdown();
    finish();
  };
  const next = () => {
    if (self.destroyed || !self[kHandle]) return finish();
    const n = Math.min(chunkSize, remaining);
    if (n <= 0) return end();
    const buf = Buffer.allocUnsafe(n);
    __fs.read(fd, buf, 0, n, pos, (err, bytes) => {
      if (err) return finish(err);
      if (bytes === 0) return end();
      if (pos !== null) pos += bytes;
      remaining -= bytes;
      const h = self[kHandle];
      if (!h) return finish();
      h.writeData(buf.subarray(0, bytes), next);
    });
  };
  next();
}

// ---- module plumbing ---------------------------------------------------
const __tokenRegExp = /^[\^_`a-zA-Z\-0-9!#$%&'*+.|~]+$/;
let __dateCache;
function __utcDate() {
  if (!__dateCache) {
    const d = new Date();
    __dateCache = d.toUTCString();
    setTimeout(() => { __dateCache = undefined; }, 1000 - d.getMilliseconds()).unref();
  }
  return __dateCache;
}

class __FileHandleCheck {
  static [Symbol.hasInstance](v) {
    return v !== null && typeof v === "object" && typeof v.fd === "number" &&
      typeof v.close === "function" && typeof v.stat === "function";
  }
}

const __factories = Object.create(null);
const __cache = Object.create(null);
const __builtins = {
  "internal/util": internalUtil,
  "assert": __assert,
  "internal/assert": Object.assign((v, m) => __assert(v, m), { fail: __assert.fail }),
  "events": __EventEmitter,
  "internal/events/abort_listener": { addAbortListener: __addAbortListener },
  "fs": __fs,
  "http": __http,
  "internal/buffer": {
    readUInt16BE: (buf, off) => buf[off] * 2 ** 8 + buf[off + 1],
    readUInt32BE: (buf, off) => buf[off] * 2 ** 24 + buf[off + 1] * 2 ** 16 + buf[off + 2] * 2 ** 8 + buf[off + 3],
  },
  "internal/url": {
    URL,
    getURLOrigin: (input) => {
      return new URL(input).origin;
    },
  },
  "net": __net,
  "stream": __stream.default && __stream.default.Duplex ? __stream.default : __stream,
  "tls": __tls,
  "timers": __timers,
  "_http_server": {
    Server: __http.Server,
    httpServerPreClose() {},
    setupConnectionsTracking() {},
    storeHTTPOptions() {},
  },
  "internal/js_stream_socket": class JSStreamSocket {},
  "internal/async_hooks": {
    defaultTriggerAsyncIdScope: (id, fn, ...args) => fn(...args),
    symbols: { async_id_symbol, owner_symbol },
  },
  "async_hooks": { AsyncResource: __AsyncResource },
  "internal/errors": { AbortError, aggregateTwoErrors, codes, hideStackFrames, getMessage, kIsNodeError },
  "internal/validators": validators,
  "internal/fs/promises": { FileHandle: __FileHandleCheck },
  "internal/http": { utcDate: __utcDate },
  "internal/stream_base_commons": {
    writeGeneric, writevGeneric, onStreamRead, kAfterAsyncWrite, kMaybeDestroy,
    kUpdateTimer, kHandle, kSession, kBoundSession, setStreamTimeout,
  },
  "internal/timers": { kTimeout },
  "internal/util/types": { isArrayBufferView: __isArrayBufferView },
  "internal/util/inspect": { format: __util.format },
  "diagnostics_channel": __dc,
  "internal/util/debuglog": {
    debuglog() { const f = () => {}; f.enabled = false; return f; },
  },
  "_http_common": { _checkIsHttpToken: (v) => __tokenRegExp.test(v) },
};
const __bindings = {
  "http2": http2Binding,
  "fs": { FileHandle: class FileHandle {} },
  "stream_wrap": { ShutdownWrap: class ShutdownWrap {}, kReadBytesOrError: 0, streamBaseState: [] },
  "uv": { UV_EOF },
  "stream_pipe": { StreamPipe: class StreamPipe {} },
};

function require(id) {
  if (id in __cache) return __cache[id].exports;
  if (id in __factories) {
    const mod = { exports: {} };
    __cache[id] = mod;
    mod.exports = __factories[id]();
    return mod.exports;
  }
  if (id in __builtins) return __builtins[id];
  throw new Error(`noderati http2: unknown internal module ${id}`);
}

function internalBinding(name) {
  if (name in __bindings) return __bindings[name];
  throw new Error(`noderati http2: unknown binding ${name}`);
}
