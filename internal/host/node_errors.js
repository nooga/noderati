// noderati-internal:errors - the shared Node error layer for the JS shims.
// A port of the parts of Node's lib/internal/errors.js (MIT, Node.js
// contributors) that builtins throw through: makeNodeErrorWithCode's error
// shape (the Base class, an own enumerable `code`, a non-enumerable
// `message`, a `toString` of "Name [CODE]: message", and a stack whose
// first line carries the code), the message builders for the argument
// validation codes, and determineSpecificType for the "Received ..." tail.
// Messages must stay byte-identical to real Node's; node_errors_test.go
// checks them against `node --expose-internals`.
import { inspect, format } from "node:util";

export const kIsNodeError = Symbol("kIsNodeError");

const classRegExp = /^([A-Z][a-z0-9]*)+$/;
// Sorted by a rough estimate on most frequently used entries.
const kTypes = [
  "string",
  "function",
  "number",
  "object",
  // Accept 'Function' and 'Object' as alternative to the lower cased version.
  "Function",
  "Object",
  "boolean",
  "bigint",
  "symbol",
];

export function hideStackFrames(fn) {
  return fn;
}

export function addNumericalSeparator(val) {
  let res = "";
  let i = val.length;
  const start = val[0] === "-" ? 1 : 0;
  for (; i >= start + 4; i -= 3) {
    res = `_${val.slice(i - 3, i)}${res}`;
  }
  return `${val.slice(0, i)}${res}`;
}

export function determineSpecificType(value) {
  if (value === null) {
    return "null";
  } else if (value === undefined) {
    return "undefined";
  }

  const type = typeof value;

  switch (type) {
    case "bigint":
      return `type bigint (${value}n)`;
    case "number":
      if (value === 0) {
        return 1 / value === -Infinity ? "type number (-0)" : "type number (0)";
      } else if (value !== value) { // eslint-disable-line no-self-compare
        return "type number (NaN)";
      } else if (value === Infinity) {
        return "type number (Infinity)";
      } else if (value === -Infinity) {
        return "type number (-Infinity)";
      }
      return `type number (${value})`;
    case "boolean":
      return value ? "type boolean (true)" : "type boolean (false)";
    case "symbol":
      return `type symbol (${String(value)})`;
    case "function":
      return `function ${value.name}`;
    case "object":
      if (value.constructor && "name" in value.constructor) {
        return `an instance of ${value.constructor.name}`;
      }
      return `${inspect(value, { depth: -1 })}`;
    case "string":
      if (value.length > 28) value = `${value.slice(0, 25)}...`;
      if (value.indexOf("'") === -1) {
        return `type string ('${value}')`;
      }
      return `type string (${JSON.stringify(value)})`;
    default:
      value = inspect(value, { colors: false });
      if (value.length > 28) {
        value = `${value.slice(0, 25)}...`;
      }
      return `type ${type} (${value})`;
  }
}

const messages = new Map();
export const codes = {};

// fixStack gives the stack Node's prepareStackTrace produces for a Node
// error: "Name [CODE]: message" followed by the engine's frames.
function fixStack(error, key) {
  try {
    const stack = error.stack;
    if (typeof stack !== "string") return;
    const head = `${error.name}`;
    let rest = stack;
    if (rest.startsWith(head)) rest = rest.slice(head.length);
    const nl = rest.indexOf("\n    at ");
    const frames = nl === -1 ? "" : rest.slice(nl);
    Object.defineProperty(error, "stack", {
      value: `${error.name} [${key}]: ${error.message}${frames}`,
      enumerable: false, writable: true, configurable: true,
    });
  } catch {
    // keep whatever stack the engine produced
  }
}

function makeNodeErrorWithCode(Base, key, msg = messages.get(key)) {
  if (typeof msg === "function") {
    return class NodeError extends Base {
      code = key;

      constructor(...args) {
        super();
        Object.defineProperty(this, "message", {
          __proto__: null,
          value: msg.apply(this, args),
          enumerable: false,
          writable: true,
          configurable: true,
        });
        fixStack(this, key);
      }

      // Node: wpt tests expect the error constructor to carry the name
      // of the base class.
      get ["constructor"]() {
        return Base;
      }

      get [kIsNodeError]() {
        return true;
      }

      toString() {
        return `${this.name} [${key}]: ${this.message}`;
      }
    };
  }
  const expectedLength = (msg.match(/%[dfijoOs]/g) || []).length;
  return class NodeError extends Base {
    code = key;

    constructor(...args) {
      if (args.length !== expectedLength) {
        throw new Error(`Code: ${key}; The provided arguments length (${args.length}) does not ` +
          `match the required ones (${expectedLength}).`);
      }
      super(args.length === 0 ? msg : format(msg, ...args));
      fixStack(this, key);
    }

    get ["constructor"]() {
      return Base;
    }

    get [kIsNodeError]() {
      return true;
    }

    toString() {
      return `${this.name} [${key}]: ${this.message}`;
    }
  };
}

// E registers a code the way Node's errors.js does: sym, message (a format
// string or a function of the constructor arguments), the Base class and
// any extra classes exposed as properties (codes.X.HideStackFramesError
// and the like are not modelled).
export function E(sym, val, def, ...otherClasses) {
  messages.set(sym, val);
  const ctor = makeNodeErrorWithCode(def, sym);
  for (const clazz of otherClasses) {
    ctor[clazz.name] = makeNodeErrorWithCode(clazz, sym);
  }
  codes[sym] = ctor;
  return ctor;
}

// makeCodedError builds a Node error of class Base with an arbitrary,
// already-formatted message: for codes not registered here.
const adHoc = new Map();
export function makeCodedError(Base, key, message) {
  let ctor = adHoc.get(Base)?.get(key);
  if (ctor === undefined) {
    if (!adHoc.has(Base)) adHoc.set(Base, new Map());
    ctor = makeNodeErrorWithCode(Base, key, (m) => m);
    adHoc.get(Base).set(key, ctor);
  }
  return new ctor(message);
}

function invalidArgTypeMessage(name, expected, actual) {
  if (!Array.isArray(expected)) {
    expected = [expected];
  }

  let msg = "The ";
  if (name.endsWith(" argument")) {
    // For cases like 'first argument'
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
    if (kTypes.includes(value)) {
      types.push(value.toLowerCase());
    } else if (classRegExp.exec(value) !== null) {
      instances.push(value);
    } else {
      other.push(value);
    }
  }

  // Special handle `object` in case other instances are allowed to outline
  // the differences between each other.
  if (instances.length > 0) {
    const pos = types.indexOf("object");
    if (pos !== -1) {
      types.splice(pos, 1);
      instances.push("Object");
    }
  }

  if (types.length > 0) {
    switch (types.length) {
      case 1:
        msg += `of type ${types[0]}`;
        break;
      case 2:
        msg += `one of type ${types[0]} or ${types[1]}`;
        break;
      default: {
        const last = types.pop();
        msg += `one of type ${types.join(", ")}, or ${last}`;
      }
    }
    if (instances.length > 0 || other.length > 0)
      msg += " or ";
  }

  if (instances.length > 0) {
    switch (instances.length) {
      case 1:
        msg += `an instance of ${instances[0]}`;
        break;
      case 2:
        msg += `an instance of ${instances[0]} or ${instances[1]}`;
        break;
      default: {
        const last = instances.pop();
        msg += `an instance of ${instances.join(", ")}, or ${last}`;
      }
    }
    if (other.length > 0)
      msg += " or ";
  }

  switch (other.length) {
    case 0:
      break;
    case 1:
      if (other[0].toLowerCase() !== other[0])
        msg += "an ";
      msg += `${other[0]}`;
      break;
    case 2:
      msg += `one of ${other[0]} or ${other[1]}`;
      break;
    default: {
      const last = other.pop();
      msg += `one of ${other.join(", ")}, or ${last}`;
    }
  }

  return `${msg}. Received ${determineSpecificType(actual)}`;
}

E("ERR_INVALID_ARG_TYPE", invalidArgTypeMessage, TypeError);
E("ERR_INVALID_ARG_VALUE", (name, value, reason = "is invalid") => {
  let inspected = inspect(value);
  if (inspected.length > 128) {
    inspected = `${inspected.slice(0, 128)}...`;
  }
  const type = name.includes(".") ? "property" : "argument";
  return `The ${type} '${name}' ${reason}. Received ${inspected}`;
}, TypeError, RangeError);
E("ERR_OUT_OF_RANGE", (str, range, input, replaceDefaultBoolean = false) => {
  let msg = replaceDefaultBoolean ? str : `The value of "${str}" is out of range.`;
  let received;
  if (Number.isInteger(input) && Math.abs(input) > 2 ** 32) {
    received = addNumericalSeparator(String(input));
  } else if (typeof input === "bigint") {
    received = String(input);
    if (input > 2n ** 32n || input < -(2n ** 32n)) {
      received = addNumericalSeparator(received);
    }
    received += "n";
  } else {
    received = inspect(input);
  }
  msg += ` It must be ${range}. Received ${received}`;
  return msg;
}, RangeError);
E("ERR_MISSING_ARGS", (...args) => {
  let msg = "The ";
  const len = args.length;
  const wrap = (a) => `"${a}"`;
  args = args.map((a) => (Array.isArray(a) ? a.map(wrap).join(" or ") : wrap(a)));
  switch (len) {
    case 1:
      msg += `${args[0]} argument`;
      break;
    case 2:
      msg += `${args[0]} and ${args[1]} arguments`;
      break;
    default: {
      const last = args.pop();
      msg += `${args.join(", ")}, and ${last} arguments`;
      break;
    }
  }
  return `${msg} must be specified`;
}, TypeError);
E("ERR_INVALID_RETURN_VALUE", (input, name, value) => {
  const type = determineSpecificType(value);
  return `Expected ${input} to be returned from the "${name}"` +
         ` function but got ${type}.`;
}, TypeError, RangeError);
E("ERR_SOCKET_BAD_PORT", (name, port, allowZero = true) => {
  const operator = allowZero ? ">=" : ">";
  return `${name} should be ${operator} 0 and < 65536. Received ${determineSpecificType(port)}.`;
}, RangeError);
E("ERR_UNKNOWN_SIGNAL", "Unknown signal: %s", TypeError);
E("ERR_UNKNOWN_ENCODING", "Unknown encoding: %s", TypeError);
E("ERR_INVALID_THIS", 'Value of "this" must be of type %s', TypeError);
E("ERR_VM_MODULE_STATUS", "Module status %s", Error);
E("ERR_VM_MODULE_ALREADY_LINKED", "Module has already been linked", Error);
E("ERR_VM_MODULE_NOT_MODULE", "Provided module is not an instance of Module", Error);
E("ERR_VM_MODULE_DIFFERENT_CONTEXT", "Linked modules must use the same context", Error);
E("ERR_VM_MODULE_LINK_FAILURE", function(message, cause) {
  if (cause !== undefined) this.cause = cause;
  return message;
}, Error);
E("ERR_VM_MODULE_CACHED_DATA_REJECTED", "cachedData buffer was rejected", Error);
E("ERR_VM_MODULE_CANNOT_CREATE_CACHED_DATA", "Cached data cannot be created for a module which has been evaluated", Error);
E("ERR_MODULE_LINK_MISMATCH", "%s", TypeError);
E("ERR_METHOD_NOT_IMPLEMENTED", "The %s method is not implemented", Error);
E("ERR_INVALID_STATE", "Invalid state: %s", Error, TypeError, RangeError);
E("ERR_ILLEGAL_CONSTRUCTOR", "Illegal constructor", TypeError);
E("ERR_INVALID_URL", function(input, base = null) {
  this.input = input;
  if (base != null) this.base = base;
  return "Invalid URL";
}, TypeError);
E("ERR_INVALID_FD", '"fd" must be a positive integer: %s', RangeError);
E("ERR_INVALID_FD_TYPE", "Unsupported fd type: %s", TypeError);
E("ERR_INVALID_CHAR", (name, field) => {
  let msg = `Invalid character in ${name}`;
  if (field !== undefined) {
    msg += ` ["${field}"]`;
  }
  return msg;
}, TypeError);
E("ERR_INCOMPATIBLE_OPTION_PAIR",
  'Option "%s" cannot be used in combination with option "%s"', TypeError);
E("ERR_FALSY_VALUE_REJECTION", function(reason) {
  this.reason = reason;
  return "Promise was rejected with falsy value";
}, Error);
E("ERR_MULTIPLE_CALLBACK", "Callback called multiple times", Error);
E("ERR_STREAM_PREMATURE_CLOSE", "Premature close", Error);
E("ERR_STREAM_DESTROYED", "Cannot call %s after a stream was destroyed", Error);
E("ERR_STREAM_WRITE_AFTER_END", "write after end", Error);
E("ERR_STREAM_NULL_VALUES", "May not write null values to stream", TypeError);
E("ERR_STREAM_PUSH_AFTER_EOF", "stream.push() after EOF", Error);
E("ERR_STREAM_UNSHIFT_AFTER_END_EVENT", "stream.unshift() after end event", Error);
E("ERR_STREAM_ALREADY_FINISHED", "Cannot call %s after a stream was finished", Error);
E("ERR_STREAM_CANNOT_PIPE", "Cannot pipe, not readable", Error);
E("ERR_SERVER_ALREADY_LISTEN", "Listen method has been called more than once without closing.", Error);
E("ERR_SERVER_NOT_RUNNING", "Server is not running.", Error);
E("ERR_SOCKET_CLOSED", "Socket is closed", Error);
E("ERR_SOCKET_DGRAM_NOT_RUNNING", "Not running", Error);
E("ERR_INVALID_ADDRESS_FAMILY", function(addressType, host, port) {
  this.host = host;
  this.port = port;
  return `Invalid address family: ${addressType} ${host}:${port}`;
}, RangeError);
E("ERR_INVALID_IP_ADDRESS", "Invalid IP address: %s", TypeError);
E("ERR_INVALID_HTTP_TOKEN", '%s must be a valid HTTP token ["%s"]', TypeError);
E("ERR_HTTP_INVALID_HEADER_VALUE", 'Invalid value "%s" for header "%s"', TypeError);
E("ERR_HTTP_HEADERS_SENT", "Cannot %s headers after they are sent to the client", Error);
E("ERR_INVALID_PROTOCOL", 'Protocol "%s" not supported. Expected "%s"', TypeError);
E("ERR_UNESCAPED_CHARACTERS", "%s contains unescaped characters", TypeError);
E("ERR_HTTP_INVALID_STATUS_CODE", "Invalid status code: %s", RangeError);
E("ERR_INVALID_CURSOR_POS", "Cannot set cursor row without setting its column", TypeError);
E("ERR_BUFFER_OUT_OF_BOUNDS", (name = undefined) => {
  if (name) {
    return `"${name}" is outside of buffer bounds`;
  }
  return "Attempt to access memory outside buffer bounds";
}, RangeError);
E("ERR_INVALID_BUFFER_SIZE", "Buffer size must be a multiple of %s", RangeError);
E("ERR_INVALID_ASYNC_ID", 'Invalid %s value: %s', RangeError);
E("ERR_ASYNC_CALLBACK", "%s must be a function", TypeError);
E("ERR_ASYNC_TYPE", 'Invalid name for async "type": %s', TypeError);
E("ERR_CHILD_PROCESS_IPC_REQUIRED", "Forked processes must have an IPC channel, missing value 'ipc' in %s", Error);
E("ERR_CHILD_PROCESS_STDIO_MAXBUFFER", "%s maxBuffer length exceeded", RangeError);
E("ERR_IPC_CHANNEL_CLOSED", "Channel closed", Error);
E("ERR_IPC_DISCONNECTED", "IPC channel is already disconnected", Error);
E("ERR_IPC_ONE_PIPE", "Child process can have only one IPC pipe", Error);
E("ERR_IPC_SYNC_FORK", "IPC cannot be used with synchronous forks", Error);
E("ERR_EVENT_RECURSION", 'The event "%s" is already being dispatched', Error);
E("ERR_UNHANDLED_ERROR", (err = undefined) => {
  const msg = "Unhandled error.";
  if (err === undefined) return msg;
  return `${msg} (${err})`;
}, Error);
E("ERR_DIR_CLOSED", "Directory handle was closed", Error);
E("ERR_DIR_CONCURRENT_OPERATION",
  "Cannot do synchronous work on directory handle with concurrent " +
  "asynchronous operations", Error);
E("ERR_FS_FILE_TOO_LARGE", "File size (%s) is greater than 2 GiB", RangeError);
E("ERR_FEATURE_UNAVAILABLE_ON_PLATFORM",
  "The feature %s is unavailable on the current platform" +
  ", which is being used to run Node.js", TypeError);
E("ERR_INVALID_PACKAGE_CONFIG", (path, base, message) => {
  return `Invalid package config ${path}${base ? ` while importing ${base}` : ""}${message ? `. ${message}` : ""}`;
}, Error);
E("ERR_ACCESS_DENIED", "Access to this API has been restricted", Error);
E("ERR_INVALID_MIME_SYNTAX", (production, str, invalidIndex) => {
  const msg = invalidIndex !== -1 ? ` at ${invalidIndex}` : "";
  return `The MIME syntax for a ${production} in "${str}" is invalid` + msg;
}, TypeError);
E("ERR_ZLIB_INITIALIZATION_FAILED", "Initialization failed", Error);
E("ERR_INTERNAL_ASSERTION", (message) => {
  const suffix = "This is caused by either a bug in Node.js or incorrect usage of Node.js internals.\n" +
    "Please open an issue with this stack trace at https://github.com/nodejs/node/issues\n";
  return message === undefined ? suffix : `${message}\n${suffix}`;
}, Error);
E("ERR_CRYPTO_CUSTOM_ENGINE_NOT_SUPPORTED", "Custom engines not supported by this OpenSSL", Error);
E("ERR_TLS_ALPN_CALLBACK_WITH_PROTOCOLS", "The ALPNCallback and ALPNProtocols TLS options are mutually exclusive", TypeError);
E("ERR_TLS_CERT_ALTNAME_FORMAT", "Invalid subject alternative name string", SyntaxError);
E("ERR_TLS_HANDSHAKE_TIMEOUT", "TLS handshake timeout", Error);
E("ERR_TLS_INVALID_CONTEXT", "%s must be a SecureContext", TypeError);
E("ERR_TLS_INVALID_PROTOCOL_METHOD", "%s", TypeError);
E("ERR_TLS_INVALID_STATE", "TLS socket connection must be securely established", Error);
E("ERR_TLS_RENEGOTIATION_DISABLED", "TLS session renegotiation disabled for this socket", Error);
E("ERR_TLS_REQUIRED_SERVER_NAME", '"servername" is required parameter for Server.addContext', Error);
E("ERR_TLS_SNI_FROM_SERVER", "Cannot issue SNI from a TLS server-side socket", Error);
E("ERR_TLS_INVALID_PROTOCOL_VERSION", "%j is not a valid %s TLS protocol version", TypeError);
E("ERR_TLS_PROTOCOL_VERSION_CONFLICT", "TLS protocol version %j conflicts with secureProtocol %j", TypeError);
E("ERR_INVALID_OBJECT_DEFINE_PROPERTY", "%s", TypeError);
E("ERR_OPERATION_FAILED", "Operation failed: %s", Error, TypeError);
E("ERR_NOT_SUPPORTED_IN_SNAPSHOT", "%s is not supported in startup snapshot", Error);
