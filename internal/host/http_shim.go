package host

// http_shim.go is node:http/node:https's JS layer. The wire work stays in
// Go (http.go: net/http.Client; http_server.go: net/http.Server); this
// layer gives it Node's object model on top: OutgoingMessage/
// ClientRequest with real header bookkeeping (headers are only handed to
// Go once the request is actually sent - first write()/end()/
// flushHeaders(), exactly when Node would put them on the wire), Agent/
// globalAgent, Server as a constructible class over the native server,
// METHODS/STATUS_CODES and the header validators.
//
// maxHeaderSize is http-only (https has no such export in real Node);
// real undici reads http.maxHeaderSize at Client construction and throws
// without it.

const httpShim = `import EventEmitter from "events";
import { callableClass } from "noderati-internal:legacy";
import { codes as C } from "noderati-internal:errors";
import * as V from "noderati-internal:validators";
import { channel as dcChannel } from "diagnostics_channel";
const onClientRequestCreatedChannel = dcChannel("http.client.request.created");
const onClientRequestStartChannel = dcChannel("http.client.request.start");
const onClientRequestErrorChannel = dcChannel("http.client.request.error");
const onClientResponseFinishChannel = dcChannel("http.client.response.finish");
const onRequestStartChannel = dcChannel("http.server.request.start");
const onResponseCreatedChannel = dcChannel("http.server.response.created");
const onResponseFinishChannel = dcChannel("http.server.response.finish");
const serverDiagnostics = {
  responseCreated(request, response) {
    guardServerResponse(response);
    if (onResponseCreatedChannel.hasSubscribers) onResponseCreatedChannel.publish({ request, response });
  },
  requestStart(request, response, socket, server) {
    if (onRequestStartChannel.hasSubscribers) onRequestStartChannel.publish({ request, response, socket, server });
  },
  responseFinish(request, response, socket, server) {
    if (onResponseFinishChannel.hasSubscribers) onResponseFinishChannel.publish({ request, response, socket, server });
  },
};
import net from "net";
import { Stream, Readable } from "stream";
import { Buffer } from "buffer";

const NativeAgent = globalThis.__noderatiHTTPAgentCtor;
const nativeRequest = globalThis.__noderatiHTTPRequest;
const nativeCreateServer = globalThis.__noderatiHTTPCreateServer;
const I = globalThis.__noderatiNetInternals;
const { makeErr, ERR_INVALID_ARG_TYPE, validateString } = I;

const maxHeaderSize = 16384;

const METHODS = ["ACL", "BIND", "CHECKOUT", "CONNECT", "COPY", "DELETE", "GET", "HEAD", "LINK", "LOCK", "M-SEARCH", "MERGE", "MKACTIVITY", "MKCALENDAR", "MKCOL", "MOVE", "NOTIFY", "OPTIONS", "PATCH", "POST", "PROPFIND", "PROPPATCH", "PURGE", "PUT", "QUERY", "REBIND", "REPORT", "SEARCH", "SOURCE", "SUBSCRIBE", "TRACE", "UNBIND", "UNLINK", "UNLOCK", "UNSUBSCRIBE"];
const STATUS_CODES = {
  100: "Continue", 101: "Switching Protocols", 102: "Processing", 103: "Early Hints",
  200: "OK", 201: "Created", 202: "Accepted", 203: "Non-Authoritative Information", 204: "No Content", 205: "Reset Content", 206: "Partial Content", 207: "Multi-Status", 208: "Already Reported", 226: "IM Used",
  300: "Multiple Choices", 301: "Moved Permanently", 302: "Found", 303: "See Other", 304: "Not Modified", 305: "Use Proxy", 307: "Temporary Redirect", 308: "Permanent Redirect",
  400: "Bad Request", 401: "Unauthorized", 402: "Payment Required", 403: "Forbidden", 404: "Not Found", 405: "Method Not Allowed", 406: "Not Acceptable", 407: "Proxy Authentication Required", 408: "Request Timeout", 409: "Conflict", 410: "Gone", 411: "Length Required", 412: "Precondition Failed", 413: "Payload Too Large", 414: "URI Too Long", 415: "Unsupported Media Type", 416: "Range Not Satisfiable", 417: "Expectation Failed", 418: "I'm a Teapot", 421: "Misdirected Request", 422: "Unprocessable Entity", 423: "Locked", 424: "Failed Dependency", 425: "Too Early", 426: "Upgrade Required", 428: "Precondition Required", 429: "Too Many Requests", 431: "Request Header Fields Too Large", 451: "Unavailable For Legal Reasons",
  500: "Internal Server Error", 501: "Not Implemented", 502: "Bad Gateway", 503: "Service Unavailable", 504: "Gateway Timeout", 505: "HTTP Version Not Supported", 506: "Variant Also Negotiates", 507: "Insufficient Storage", 508: "Loop Detected", 509: "Bandwidth Limit Exceeded", 510: "Not Extended", 511: "Network Authentication Required",
};

const tokenRegExp = /^[\^_\x60a-zA-Z\-0-9!#$%&'*+.|~]+$/;
const headerCharRegex = /[^\t\x20-\x7e\x80-\xff]/;
function checkIsHttpToken(val) { return tokenRegExp.test(val); }
function validateHeaderName(name, label = "Header name") {
  if (typeof name !== "string" || !name || !checkIsHttpToken(name)) {
    throw makeErr(TypeError, "ERR_INVALID_HTTP_TOKEN", label + ' must be a valid HTTP token ["' + name + '"]');
  }
}
function validateHeaderValue(name, value) {
  if (value === undefined) {
    throw makeErr(TypeError, "ERR_HTTP_INVALID_HEADER_VALUE", 'Invalid value "' + value + '" for header "' + name + '"');
  }
  const vals = Array.isArray(value) ? value : [value];
  for (const v of vals) {
    if (headerCharRegex.test(String(v))) {
      throw makeErr(TypeError, "ERR_INVALID_CHAR", 'Invalid character in header content ["' + name + '"]');
    }
  }
}
// guardServerResponse puts Node's argument and state checks
// (_http_outgoing.js, _http_server.js) in front of a Go server
// response's own header and body methods.
function validateChunk(chunk) {
  if (chunk === null) throw new C.ERR_STREAM_NULL_VALUES();
  if (typeof chunk !== "string" && !(chunk instanceof Uint8Array)) {
    throw new C.ERR_INVALID_ARG_TYPE("chunk", ["string", "Buffer", "Uint8Array"], chunk);
  }
}
function guardServerResponse(res) {
  const native = {
    setHeader: res.setHeader, appendHeader: res.appendHeader, removeHeader: res.removeHeader,
    write: res.write, end: res.end, writeHead: res.writeHead,
  };
  Object.assign(res, {
    setHeader(name, value) {
      if (this.headersSent) throw headersSentError("set");
      validateHeaderName(name);
      validateHeaderValue(name, value);
      return native.setHeader.call(this, name, value);
    },
    appendHeader(name, value) {
      if (this.headersSent) throw headersSentError("append");
      validateHeaderName(name);
      validateHeaderValue(name, value);
      return native.appendHeader.call(this, name, value);
    },
    removeHeader(name) {
      validateString(name, "name");
      if (this.headersSent) throw headersSentError("remove");
      return native.removeHeader.call(this, name);
    },
    write(chunk, encoding, cb) {
      validateChunk(chunk);
      return native.write.apply(this, arguments);
    },
    end(chunk, encoding, cb) {
      if (typeof chunk !== "function" && chunk && !this.writableEnded) validateChunk(chunk);
      return native.end.apply(this, arguments);
    },
    writeHead(statusCode, reason, obj) {
      if (this.headersSent) throw headersSentError("write");
      const original = statusCode;
      statusCode |= 0;
      if (statusCode < 100 || statusCode > 999) throw new C.ERR_HTTP_INVALID_STATUS_CODE(original);
      const message = typeof reason === "string" ? reason : (this.statusMessage || STATUS_CODES[statusCode] || "unknown");
      if (typeof reason !== "string") obj ??= reason;
      if (Array.isArray(obj)) {
        if (obj.length % 2 !== 0) throw new C.ERR_INVALID_ARG_VALUE("headers", obj);
        for (let n = 0; n < obj.length; n += 2) {
          if (obj[n]) {
            validateHeaderName(obj[n]);
            validateHeaderValue(obj[n], obj[n + 1]);
          }
        }
        // The Go writeHead takes an object; repeated names append.
        const headers = {};
        for (let n = 0; n < obj.length; n += 2) {
          if (!obj[n]) continue;
          const v = obj[n + 1];
          if (headers[obj[n]] === undefined) headers[obj[n]] = v;
          else headers[obj[n]] = [].concat(headers[obj[n]], v);
        }
        obj = headers;
      } else if (obj) {
        for (const k of Object.keys(obj)) {
          if (k) {
            validateHeaderName(k);
            validateHeaderValue(k, obj[k]);
          }
        }
      }
      if (headerCharRegex.test(message)) throw new C.ERR_INVALID_CHAR("statusMessage");
      return typeof reason === "string" ? native.writeHead.call(this, statusCode, reason, obj)
        : native.writeHead.call(this, statusCode, obj);
    },
  });
}

function headersSentError(op) {
  return makeErr(Error, "ERR_HTTP_HEADERS_SENT", "Cannot " + op + " headers after they are sent to the client");
}
function setMaxIdleHTTPParsers(max) {
  if (typeof max !== "number") throw ERR_INVALID_ARG_TYPE("max", "number", max);
  if (!Number.isInteger(max) || max < 1) {
    throw makeErr(RangeError, "ERR_OUT_OF_RANGE", 'The value of "max" is out of range. It must be >= 1 && <= 9007199254740991. Received ' + max);
  }
}

// ---- OutgoingMessage -----------------------------------------------
const kOutHeaders = Symbol("kOutHeaders");
const kCorked = Symbol("corked");
class OutgoingMessage extends Stream {
  constructor(options) {
    super();
    this.outputData = [];
    this.outputSize = 0;
    this.writable = true;
    this.destroyed = false;
    this._last = false;
    this.chunkedEncoding = false;
    this.shouldKeepAlive = true;
    this.maxRequestsOnConnectionReached = false;
    this._defaultKeepAlive = true;
    this.useChunkedEncodingByDefault = true;
    this.sendDate = false;
    this._removedConnection = false;
    this._removedContLen = false;
    this._removedTE = false;
    this.strictContentLength = false;
    this._contentLength = null;
    this._hasBody = true;
    this._trailer = "";
    this.finished = false;
    this._headerSent = false;
    this._closed = false;
    this.socket = null;
    this._header = null;
    this[kOutHeaders] = null;
    this[kCorked] = 0;
    this._keepAliveTimeout = 0;
  }
  get writableFinished() { return this.finished && this.outputSize === 0 && (!this.socket || this.socket.writableLength === 0 || this.socket.writableLength === undefined); }
  get writableObjectMode() { return false; }
  get writableLength() { return this.outputSize; }
  get writableHighWaterMark() { return 16384; }
  get writableCorked() { return this[kCorked]; }
  get writableEnded() { return this.finished; }
  get writableNeedDrain() { return false; }
  get closed() { return this._closed; }
  get errored() { return null; }
  get headersSent() { return !!this._header; }
  get connection() { return this.socket; }
  cork() { this[kCorked]++; }
  uncork() { if (this[kCorked]) this[kCorked]--; }
  setTimeout(msecs, callback) {
    if (callback) this.on("timeout", callback);
    if (this.socket) this.socket.setTimeout(msecs);
    else this.once("socket", (s) => s.setTimeout(msecs));
    return this;
  }
  setHeader(name, value) {
    if (this._header) throw headersSentError("set");
    validateHeaderName(name);
    validateHeaderValue(name, value);
    let headers = this[kOutHeaders];
    if (headers === null) this[kOutHeaders] = headers = Object.create(null);
    headers[name.toLowerCase()] = [name, value];
    return this;
  }
  setHeaders(headers) {
    if (this._header) throw headersSentError("set");
    if (!headers || Array.isArray(headers) || typeof headers.keys !== "function" || typeof headers.get !== "function") {
      throw ERR_INVALID_ARG_TYPE("headers", ["Headers", "Map"], headers);
    }
    for (const key of headers.keys()) this.setHeader(key, headers.get(key));
    return this;
  }
  appendHeader(name, value) {
    if (this._header) throw headersSentError("append");
    validateHeaderName(name);
    validateHeaderValue(name, value);
    const field = name.toLowerCase();
    const headers = this[kOutHeaders];
    if (headers === null || !headers[field]) return this.setHeader(name, value);
    const existing = headers[field][1];
    const list = Array.isArray(existing) ? existing : [existing];
    headers[field][1] = list.concat(value);
    return this;
  }
  getHeader(name) {
    validateString(name, "name");
    const headers = this[kOutHeaders];
    if (headers === null) return;
    const entry = headers[name.toLowerCase()];
    return entry && entry[1];
  }
  getHeaderNames() { return this[kOutHeaders] !== null ? Object.keys(this[kOutHeaders]) : []; }
  getRawHeaderNames() {
    const headersMap = this[kOutHeaders];
    if (headersMap === null) return [];
    return Object.values(headersMap).map((e) => e[0]);
  }
  getHeaders() {
    const headers = this[kOutHeaders];
    const ret = Object.create(null);
    if (headers) {
      for (const key of Object.keys(headers)) ret[key] = headers[key][1];
    }
    return ret;
  }
  hasHeader(name) {
    validateString(name, "name");
    return this[kOutHeaders] !== null && !!this[kOutHeaders][name.toLowerCase()];
  }
  removeHeader(name) {
    validateString(name, "name");
    if (this._header) throw headersSentError("remove");
    const key = name.toLowerCase();
    if (this[kOutHeaders] !== null) delete this[kOutHeaders][key];
  }
  addTrailers(headers) { this._trailer = headers; }
  flushHeaders() { this._implicitHeader(); }
  _implicitHeader() {
    throw makeErr(Error, "ERR_METHOD_NOT_IMPLEMENTED", "The _implicitHeader() method is not implemented");
  }
  pipe() {
    this.emit("error", makeErr(Error, "ERR_STREAM_CANNOT_PIPE", "Cannot pipe, not readable"));
  }
  write(chunk, encoding, cb) { return this._writeImpl(chunk, encoding, cb); }
  end(chunk, encoding, cb) { return this._endImpl(chunk, encoding, cb); }
  destroy(err) { return this._destroyImpl(err); }
  _send() { return this._sendImpl(); }
}

// ---- Agent ----------------------------------------------------------
class Agent extends EventEmitter {
  constructor(options) {
    super();
    this.defaultPort = 80;
    this.protocol = "http:";
    this.options = { __proto__: null, ...options };
    if (this.options.noDelay === undefined) this.options.noDelay = true;
    this.options.path = null;
    this.requests = Object.create(null);
    this.sockets = Object.create(null);
    this.freeSockets = Object.create(null);
    this.keepAliveMsecs = (this.options.keepAliveMsecs) || 1000;
    this.keepAlive = this.options.keepAlive || false;
    this.maxSockets = this.options.maxSockets || Agent.defaultMaxSockets;
    this.maxFreeSockets = this.options.maxFreeSockets || 256;
    this.scheduling = this.options.scheduling || "lifo";
    this.maxTotalSockets = this.options.maxTotalSockets;
    this.totalSocketCount = 0;
    V.validateOneOf(this.scheduling, "scheduling", ["fifo", "lifo"]);
    if (this.maxTotalSockets !== undefined) V.validateNumber(this.maxTotalSockets, "maxTotalSockets", 1);
    else this.maxTotalSockets = Infinity;
    Object.defineProperty(this, "_native", { value: new NativeAgent({ keepAlive: this.keepAlive }), enumerable: false });
  }
  getName(options = {}) {
    let name = options.host || "localhost";
    name += ":";
    if (options.port) name += options.port;
    name += ":";
    if (options.localAddress) name += options.localAddress;
    if (options.family === 4 || options.family === 6) name += ":" + options.family;
    if (options.socketPath) name += ":" + options.socketPath;
    return name;
  }
  createConnection(...args) { return net.createConnection(...args); }
  keepSocketAlive(socket) {
    socket.setKeepAlive(true, this.keepAliveMsecs);
    socket.unref();
    return true;
  }
  reuseSocket(socket, req) {
    req.reusedSocket = true;
    socket.ref();
  }
  addRequest(req, options) {}
  removeSocket(s, options) {}
  destroy() { this._native.destroy(); }
}
Agent.defaultMaxSockets = Infinity;
const globalAgent = new Agent({ keepAlive: true, scheduling: "lifo", timeout: 5000 });

// ---- ClientRequest --------------------------------------------------
// The socket handed out by 'socket' stands in for the pooled Go
// connection: connect/timeout/destroy behave like node's, the bytes go
// through net/http.
class ClientSocket extends EventEmitter {
  constructor(req) {
    super();
    this._req = req;
    this.connecting = true;
    this.destroyed = false;
    this.readable = true;
    this.writable = true;
    this.timeout = 0;
    this._timer = null;
  }
  setTimeout(msecs, cb) {
    if (this._timer) clearTimeout(this._timer);
    this._timer = null;
    this.timeout = msecs;
    if (cb) this.once("timeout", cb);
    if (msecs > 0) {
      const arm = () => {
        this._timer = setTimeout(() => { this._timer = null; this.emit("timeout"); }, msecs);
        if (this._timer.unref) this._timer.unref();
      };
      arm();
      this._rearm = arm;
    }
    return this;
  }
  _activity() {
    if (this._timer && this._rearm) { clearTimeout(this._timer); this._rearm(); }
  }
  setKeepAlive() { return this; }
  setNoDelay() { return this; }
  ref() { return this; }
  unref() { return this; }
  address() { return {}; }
  destroy(err) {
    if (this.destroyed) return this;
    this.destroyed = true;
    if (this._timer) clearTimeout(this._timer);
    this._req.destroy(err);
    process.nextTick(() => this.emit("close", !!err));
    return this;
  }
  end() { return this; }
  write() { return true; }
  get writableLength() { return 0; }
}

function urlToHttpOptions(url) {
  const options = {
    protocol: url.protocol,
    hostname: url.hostname.startsWith("[") ? url.hostname.slice(1, -1) : url.hostname,
    hash: url.hash,
    search: url.search,
    pathname: url.pathname,
    path: (url.pathname || "") + (url.search || ""),
    href: url.href,
  };
  if (url.port !== "") options.port = Number(url.port);
  if (url.username || url.password) options.auth = decodeURIComponent(url.username) + ":" + decodeURIComponent(url.password);
  return options;
}

const INVALID_PATH_REGEX = /[^!-ÿ]/;
const kNative = Symbol("native");
const kPath = Symbol("kPath");
const TIMEOUT_MAX = 2 ** 31 - 1;

function validateHost(host, name) {
  if (host !== null && host !== undefined && typeof host !== "string") {
    throw new C.ERR_INVALID_ARG_TYPE("options." + name, ["string", "undefined", "null"], host);
  }
  return host;
}

// internal/timers' getTimerDuration.
function getTimerDuration(msecs, name) {
  V.validateNumber(msecs, name);
  if (msecs < 0 || !Number.isFinite(msecs)) {
    throw new C.ERR_OUT_OF_RANGE(name, "a non-negative finite number", msecs);
  }
  if (msecs > TIMEOUT_MAX) {
    process.emitWarning(msecs + " does not fit into a 32-bit signed integer." +
      "\nTimer duration was truncated to " + TIMEOUT_MAX + ".", "TimeoutOverflowWarning");
    return TIMEOUT_MAX;
  }
  return msecs;
}

function hangUp() {
  const e = makeErr(Error, "ECONNRESET", "socket hang up");
  return e;
}

class ClientRequest extends OutgoingMessage {
  constructor(input, options, cb) {
    super();
    if (typeof input === "string") {
      input = urlToHttpOptions(new URL(input));
    } else if (input instanceof URL) {
      input = urlToHttpOptions(input);
    } else {
      cb = options;
      options = input;
      input = null;
    }
    if (typeof options === "function") {
      cb = options;
      options = input || {};
    } else {
      options = Object.assign(input || {}, options);
    }
    let agent = options.agent;
    const defaultAgent = options._defaultAgent || globalAgent;
    if (agent === false) {
      agent = new defaultAgent.constructor();
    } else if (agent === null || agent === undefined) {
      if (typeof options.createConnection !== "function") agent = defaultAgent;
    } else if (typeof agent.addRequest !== "function") {
      throw ERR_INVALID_ARG_TYPE("options.agent", ["Agent-like Object", "undefined", "false"], agent);
    }
    this.agent = agent;
    const protocol = options.protocol || defaultAgent.protocol;
    let expectedProtocol = defaultAgent.protocol;
    if (this.agent && this.agent.protocol) expectedProtocol = this.agent.protocol;
    if (options.path) {
      const path = String(options.path);
      if (INVALID_PATH_REGEX.test(path)) throw makeErr(TypeError, "ERR_UNESCAPED_CHARACTERS", "Request path contains unescaped characters");
    }
    if (protocol !== expectedProtocol) {
      throw makeErr(TypeError, "ERR_INVALID_PROTOCOL", 'Protocol "' + protocol + '" not supported. Expected "' + expectedProtocol + '"');
    }
    const defaultPort = options.defaultPort || (this.agent && this.agent.defaultPort);
    const port = options.port = options.port || defaultPort || 80;
    const host = options.host = validateHost(options.hostname, "hostname") || validateHost(options.host, "host") || "localhost";
    const setHost = options.setHost === undefined || Boolean(options.setHost);
    this.socketPath = options.socketPath;
    if (options.timeout !== undefined) this.timeout = getTimerDuration(options.timeout, "timeout");
    let method = options.method;
    const methodIsString = typeof method === "string";
    if (method !== null && method !== undefined && !methodIsString) throw ERR_INVALID_ARG_TYPE("options.method", "string", method);
    if (methodIsString && method) {
      if (!checkIsHttpToken(method)) throw makeErr(TypeError, "ERR_INVALID_HTTP_TOKEN", 'Method must be a valid HTTP token ["' + method + '"]');
      method = this.method = method.toUpperCase();
    } else {
      method = this.method = "GET";
    }
    if (options.maxHeaderSize !== undefined) V.validateInteger(options.maxHeaderSize, "maxHeaderSize", 0);
    this.maxHeaderSize = options.maxHeaderSize;
    if (options.insecureHTTPParser !== undefined) V.validateBoolean(options.insecureHTTPParser, "options.insecureHTTPParser");
    this.insecureHTTPParser = options.insecureHTTPParser;
    if (options.httpValidation !== undefined) {
      V.validateOneOf(options.httpValidation, "options.httpValidation", ["strict", "relaxed", "insecure"]);
      if (options.insecureHTTPParser !== undefined) {
        throw new C.ERR_INVALID_ARG_VALUE("options.httpValidation", options.httpValidation,
          "cannot be used together with options.insecureHTTPParser");
      }
    }
    if (options.joinDuplicateHeaders !== undefined) V.validateBoolean(options.joinDuplicateHeaders, "options.joinDuplicateHeaders");
    this.joinDuplicateHeaders = options.joinDuplicateHeaders;
    this[kPath] = options.path || "/";
    if (cb) this.once("response", cb);
    this.useChunkedEncodingByDefault = !(method === "GET" || method === "HEAD" || method === "DELETE" || method === "OPTIONS" || method === "TRACE" || method === "CONNECT");
    this._ended = false;
    this.res = null;
    this.aborted = false;
    this.timeoutCb = null;
    this.upgradeOrConnect = false;
    this.parser = null;
    this.maxHeadersCount = null;
    this.reusedSocket = false;
    this.httpValidation = options.httpValidation;
    this.host = host;
    this.protocol = protocol;
    if (this.agent) {
      if (!this.agent.keepAlive && !Number.isFinite(this.agent.maxSockets)) {
        this._last = true;
        this.shouldKeepAlive = false;
      } else {
        this._last = false;
        this.shouldKeepAlive = true;
      }
    }
    const headersArray = Array.isArray(options.headers);
    if (!headersArray) {
      if (options.headers) {
        for (const key of Object.keys(options.headers)) this.setHeader(key, options.headers[key]);
      }
      if (host && !this.getHeader("host") && setHost) {
        let hostHeader = host;
        const posColon = hostHeader.indexOf(":");
        if (posColon !== -1 && hostHeader.includes(":", posColon + 1) && hostHeader.charCodeAt(0) !== 91) hostHeader = "[" + hostHeader + "]";
        if (port && +port !== defaultPort) hostHeader += ":" + port;
        this.setHeader("Host", hostHeader);
      }
      if (options.auth && !this.getHeader("Authorization")) {
        this.setHeader("Authorization", "Basic " + Buffer.from(options.auth).toString("base64"));
      }
    } else {
      for (let i = 0; i + 1 < options.headers.length; i += 2) this.appendHeader(options.headers[i], options.headers[i + 1]);
    }
    // Node's Agent#addRequest (calculateServerName) checks a Host header.
    if (this.agent && !options.servername) {
      const hostHeader = this.getHeader("host");
      if (hostHeader) V.validateString(hostHeader, "options.headers.host");
    }
    this._options = options;
    this[kNative] = null;
    const sock = new ClientSocket(this);
    sock.on("timeout", () => this.emit("timeout"));
    if (options.signal) {
      const signal = options.signal;
      const onAbort = () => this.destroy(I.abortError(signal));
      if (signal.aborted) process.nextTick(onAbort);
      else signal.addEventListener("abort", onAbort, { once: true });
    }
    process.nextTick(() => {
      if (this.destroyed) return;
      this.socket = sock;
      this.emit("socket", sock);
      if (this.timeout !== undefined) sock.setTimeout(this.timeout);
    });
    this._sock = sock;
    if (onClientRequestCreatedChannel.hasSubscribers) onClientRequestCreatedChannel.publish({ request: this });
  }

  _implicitHeader() { this._send(); }

  _sendImpl() {
    if (this[kNative] || this.destroyed) return this[kNative];
    if (onClientRequestStartChannel.hasSubscribers) onClientRequestStartChannel.publish({ request: this });
    const o = this._options;
    const headers = {};
    for (const [name, value] of Object.values(this[kOutHeaders] || {})) headers[name] = Array.isArray(value) ? value.map(String) : String(value);
    this._header = this.method + " " + this.path + " HTTP/1.1\r\n";
    this._headerSent = true;
    const scheme = this.protocol === "https:" ? "https" : "http";
    const native = nativeRequest(scheme, {
      hostname: this.host, port: o.port, path: this.path, method: this.method, headers,
      agent: this.agent && this.agent._native, socketPath: o.socketPath,
      ca: o.ca, rejectUnauthorized: o.rejectUnauthorized, servername: o.servername,
    });
    this[kNative] = native;
    const sock = this._sock;
    if (native.socket && typeof native.socket.on === "function") {
      native.socket.on("connect", () => {
        sock.connecting = false;
        sock.emit("connect");
      });
    }
    native.on("response", (nres) => {
      if (this.destroyed && this.aborted) return;
      sock._activity();
      const res = new ClientIncomingMessage(nres, this);
      this.res = res;
      res.on("end", () => {
        if (!this._closed) {
          this._closed = true;
          process.nextTick(() => this.emit("close"));
        }
      });
      if (onClientResponseFinishChannel.hasSubscribers) onClientResponseFinishChannel.publish({ request: this, response: res });
      if (!this.emit("response", res)) {
        if (typeof res.resume === "function") res.resume();
      }
    });
    // 101: the native side hands over a real net.Socket for the conn
    native.on("upgrade", (nres, socket, head) => {
      const res = new ClientIncomingMessage(nres, this);
      res.upgrade = true;
      res.socket = socket;
      this.res = res;
      this.upgradeOrConnect = true;
      if (!this.emit("upgrade", res, socket, head)) socket.destroy();
      this._closed = true;
      process.nextTick(() => this.emit("close"));
    });
    native.on("error", (err) => {
      if (this.destroyed) return;
      this.destroyed = true;
      if (onClientRequestErrorChannel.hasSubscribers) onClientRequestErrorChannel.publish({ request: this, error: err });
      this.emit("error", err);
      this._closed = true;
      process.nextTick(() => this.emit("close"));
    });
    return native;
  }

  _writeImpl(chunk, encoding, cb) {
    if (typeof encoding === "function") { cb = encoding; encoding = undefined; }
    if (this.finished) {
      const err = makeErr(Error, "ERR_STREAM_WRITE_AFTER_END", "write after end");
      process.nextTick(() => { if (cb) cb(err); this.emit("error", err); });
      return true;
    }
    if (chunk === null) throw makeErr(TypeError, "ERR_STREAM_NULL_VALUES", "May not write null values to stream");
    if (typeof chunk !== "string" && !(chunk instanceof Uint8Array)) {
      throw ERR_INVALID_ARG_TYPE("chunk", ["string", "Buffer", "Uint8Array"], chunk);
    }
    const native = this._send();
    if (!native) return false;
    const buf = typeof chunk === "string" ? Buffer.from(chunk, encoding || "utf8") : chunk;
    native.write(buf);
    if (cb) process.nextTick(cb);
    return true;
  }

  _endImpl(chunk, encoding, cb) {
    if (typeof chunk === "function") { cb = chunk; chunk = null; encoding = null; }
    else if (typeof encoding === "function") { cb = encoding; encoding = null; }
    if (this.finished) {
      if (cb) process.nextTick(cb);
      return this;
    }
    const native = this._send();
    if (chunk !== null && chunk !== undefined && native) {
      const buf = typeof chunk === "string" ? Buffer.from(chunk, encoding || "utf8") : chunk;
      native.write(buf);
    }
    this.finished = true;
    if (native) native.end();
    process.nextTick(() => {
      if (cb) cb();
      this.emit("prefinish");
      this.emit("finish");
    });
    return this;
  }

  destroy(err) { return this._destroyImpl(err); }

  abort() {
    if (this.aborted) return;
    this.aborted = true;
    process.nextTick(() => this.emit("abort"));
    this.destroy();
  }

  _destroyImpl(err) {
    if (this.destroyed) return this;
    this.destroyed = true;
    if (this.res && typeof this.res.destroy === "function") this.res.destroy(err);
    if (this[kNative]) this[kNative].destroy();
    if (this._sock._timer) clearTimeout(this._sock._timer);
    if (!err && !this.res && !this.aborted) err = hangUp();
    process.nextTick(() => {
      if (err && !(this.aborted && err.code === "ECONNRESET")) this.emit("error", err);
      if (!this._closed) {
        this._closed = true;
        this.emit("close");
      }
    });
    return this;
  }

  onSocket(socket) {}
  clearTimeout(cb) { this.setTimeout(0, cb); }
  setTimeout(msecs, callback) {
    if (this._ended) return this;
    msecs = getTimerDuration(msecs, "msecs");
    if (callback) this.once("timeout", callback);
    this._sock.setTimeout(msecs);
    return this;
  }
  setNoDelay(noDelay) { return this; }
  setSocketKeepAlive(enable, initialDelay) { return this; }
}

function request(url, options, cb) {
  return new ClientRequest(url, options, cb);
}
function get(url, options, cb) {
  const req = request(url, options, cb);
  req.end();
  return req;
}

// Client-side responses: a real Readable fed from the native body pump.
class ClientIncomingMessage extends Readable {
  constructor(native, req) {
    super();
    this._native = native;
    this.req = req;
    this.socket = req._sock;
    this.httpVersion = native.httpVersion;
    const [maj, min] = String(native.httpVersion || "1.1").split(".");
    this.httpVersionMajor = Number(maj);
    this.httpVersionMinor = Number(min || 0);
    this.complete = false;
    this.headers = native.headers;
    this.rawHeaders = native.rawHeaders || [];
    this.trailers = {};
    this.rawTrailers = [];
    this.aborted = false;
    this.upgrade = false;
    this.url = "";
    this.method = null;
    this.statusCode = native.statusCode;
    this.statusMessage = native.statusMessage;
    native.on("data", (chunk) => {
      req._sock._activity();
      if (typeof chunk === "string") chunk = Buffer.from(chunk);
      if (!this.push(chunk) && typeof native.pause === "function") native.pause();
    });
    native.on("end", () => {
      this.complete = true;
      this.push(null);
    });
    native.on("error", (err) => this.destroy(typeof err === "string" ? new Error(err) : err));
  }
  get connection() { return this.socket; }
  get headersDistinct() {
    const out = Object.create(null);
    for (const [k, v] of Object.entries(this.headers)) out[k] = Array.isArray(v) ? v : [v];
    return out;
  }
  get trailersDistinct() { return Object.create(null); }
  _read() {
    if (typeof this._native.resume === "function") this._native.resume();
  }
  _destroy(err, cb) {
    if (!this.readableEnded || !this.complete) this.aborted = true;
    if (typeof this._native.destroy === "function") this._native.destroy();
    cb(err);
  }
  setTimeout(msecs, cb) {
    if (this.req) this.req.setTimeout(msecs, cb);
    return this;
  }
}
Object.defineProperty(ClientIncomingMessage, "name", { value: "IncomingMessage", configurable: true });

// ---- Server ---------------------------------------------------------
class IncomingMessage {}
// ServerResponse is Node's JS class, usable on its own: frameworks that
// fake requests (light-my-request) call ServerResponse.call(this, req) and
// hand it a socket of their own. The responses a listening Server gives to
// its 'request' listener are still native objects (buildServerResponse);
// this class is what they inherit from, and its methods only run for
// objects that have no native override.
class ServerResponse extends OutgoingMessage {
  constructor(req, options) {
    super(options);
    if (req && req.method === "HEAD") this._hasBody = false;
    this.req = req;
    this.sendDate = true;
    this._sent100 = false;
    this._expect_continue = false;
    if (req && (req.httpVersionMajor < 1 || req.httpVersionMinor < 1)) {
      this.useChunkedEncodingByDefault = /(?:^|\W)chunked(?:$|\W)/i.test(req.headers && req.headers.te);
      this.shouldKeepAlive = false;
    }
  }
  assignSocket(socket) {
    socket._httpMessage = this;
    this.socket = socket;
    this.emit("socket", socket);
    this._flushOutput();
  }
  detachSocket(socket) {
    if (socket._httpMessage === this) socket._httpMessage = null;
    this.socket = null;
  }
  _flushOutput() {
    const sock = this.socket;
    if (!sock || sock.destroyed) return;
    const queued = this.outputData;
    this.outputData = [];
    this.outputSize = 0;
    for (const chunk of queued) sock.write(chunk);
    if (this._finishPending) {
      this._finishPending = false;
      this._emitFinish();
    }
  }
  _emitFinish() {
    process.nextTick(() => {
      this.emit("prefinish");
      this.emit("finish");
    });
  }
  _writeRaw(data) {
    const sock = this.socket;
    if (sock && !sock.destroyed) return sock.write(data);
    this.outputData.push(data);
    this.outputSize += data.length;
    return false;
  }
  writeContinue(cb) {
    this._writeRaw("HTTP/1.1 100 Continue\r\n\r\n");
    this._sent100 = true;
    if (typeof cb === "function") process.nextTick(cb);
  }
  writeProcessing(cb) {
    this._writeRaw("HTTP/1.1 102 Processing\r\n\r\n");
    if (typeof cb === "function") process.nextTick(cb);
  }
  _implicitHeader() { this.writeHead(this.statusCode); }
  writeHead(statusCode, reason, obj) {
    if (this._header) throw headersSentError("write");
    const original = statusCode;
    statusCode |= 0;
    if (statusCode < 100 || statusCode > 999) throw new C.ERR_HTTP_INVALID_STATUS_CODE(original);
    if (typeof reason === "string") this.statusMessage = reason;
    else {
      this.statusMessage ||= STATUS_CODES[statusCode] || "unknown";
      obj ??= reason;
    }
    if (headerCharRegex.test(this.statusMessage)) throw new C.ERR_INVALID_CHAR("statusMessage");
    this.statusCode = statusCode;
    if (Array.isArray(obj)) {
      if (obj.length % 2 !== 0) throw new C.ERR_INVALID_ARG_VALUE("headers", obj);
      for (let n = 0; n < obj.length; n += 2) if (obj[n]) this.appendHeader(obj[n], obj[n + 1]);
    } else if (obj) {
      for (const k of Object.keys(obj)) if (k) this.setHeader(k, obj[k]);
    }
    if (statusCode === 204 || statusCode === 304 || (statusCode >= 100 && statusCode <= 199)) {
      this._hasBody = false;
    }
    this._storeHeader("HTTP/1.1 " + statusCode + " " + this.statusMessage + "\r\n");
    return this;
  }
  _storeHeader(statusLine) {
    let header = statusLine;
    const headers = this[kOutHeaders];
    let hasDate = false, hasConnection = false, hasLength = false, hasTE = false;
    if (headers) {
      for (const key of Object.keys(headers)) {
        const [name, value] = headers[key];
        if (key === "date") hasDate = true;
        else if (key === "connection") hasConnection = true;
        else if (key === "content-length") hasLength = true;
        else if (key === "transfer-encoding") hasTE = true;
        if (Array.isArray(value)) for (const v of value) header += name + ": " + v + "\r\n";
        else header += name + ": " + value + "\r\n";
      }
    }
    if (this.sendDate && !hasDate) header += "Date: " + new Date().toUTCString() + "\r\n";
    if (!hasConnection) header += this.shouldKeepAlive ? "Connection: keep-alive\r\n" : "Connection: close\r\n";
    if (!this._hasBody) {
      this._last = !this.shouldKeepAlive;
    } else if (!hasLength && !hasTE) {
      if (typeof this._contentLength === "number") {
        header += "Content-Length: " + this._contentLength + "\r\n";
      } else if (this.useChunkedEncodingByDefault) {
        header += "Transfer-Encoding: chunked\r\n";
        this.chunkedEncoding = true;
      } else {
        this._last = true;
      }
    } else if (hasTE) {
      this.chunkedEncoding = /(?:^|\W)chunked(?:$|\W)/i.test(String(headers["transfer-encoding"][1]));
    }
    this._header = header + "\r\n";
    this._headerSent = false;
  }
  _sendHeaderWith(data) {
    // The header goes out in front of the first body bytes.
    if (this._headerSent) return data === undefined ? true : this._writeRaw(data);
    this._headerSent = true;
    return this._writeRaw(data === undefined ? this._header : this._header + data);
  }
  _writeImpl(chunk, encoding, cb) {
    if (typeof encoding === "function") { cb = encoding; encoding = undefined; }
    if (this.finished) {
      const err = makeErr(Error, "ERR_STREAM_WRITE_AFTER_END", "write after end");
      process.nextTick(() => { if (cb) cb(err); this.emit("error", err); });
      return true;
    }
    validateChunk(chunk);
    if (!this._header) this._implicitHeader();
    if (!this._hasBody) {
      if (cb) process.nextTick(cb);
      return true;
    }
    const buf = typeof chunk === "string" ? Buffer.from(chunk, encoding || "utf8") : chunk;
    if (buf.length === 0) {
      if (cb) process.nextTick(cb);
      return true;
    }
    let ok;
    if (this.chunkedEncoding) {
      ok = this._sendHeaderWith(buf.length.toString(16) + "\r\n");
      this._writeRaw(buf);
      this._writeRaw("\r\n");
    } else {
      ok = this._sendHeaderWith();
      this._writeRaw(buf);
    }
    if (cb) process.nextTick(cb);
    return ok;
  }
  _endImpl(chunk, encoding, cb) {
    if (typeof chunk === "function") { cb = chunk; chunk = null; encoding = null; }
    else if (typeof encoding === "function") { cb = encoding; encoding = null; }
    if (this.finished) {
      if (cb) process.nextTick(cb);
      return this;
    }
    if (chunk !== null && chunk !== undefined) {
      validateChunk(chunk);
      this._writeImpl(chunk, encoding);
    }
    if (!this._header) {
      this._contentLength = 0;
      this._implicitHeader();
    }
    this._sendHeaderWith();
    if (this._hasBody && this.chunkedEncoding) this._writeRaw("0\r\n\r\n");
    this.finished = true;
    if (cb) this.once("finish", cb);
    if (this.socket && !this.socket.destroyed) this._emitFinish();
    else this._finishPending = true;
    return this;
  }
  _destroyImpl(err) {
    if (this.destroyed) return this;
    this.destroyed = true;
    const sock = this.socket;
    if (sock && !sock.destroyed) sock.destroy(err);
    else process.nextTick(() => {
      if (err) this.emit("error", err);
      this._closed = true;
      this.emit("close");
    });
    return this;
  }
}
ServerResponse.prototype.statusCode = 200;
ServerResponse.prototype.statusMessage = undefined;

class Server {
  constructor(options, requestListener) {
    if (typeof options === "function") {
      requestListener = options;
      options = {};
    } else if (options == null) {
      options = {};
    } else if (typeof options !== "object") {
      throw ERR_INVALID_ARG_TYPE("options", "object", options);
    }
    const srv = nativeCreateServer(requestListener, { ...options, secureContext: options.__secureContext, __diagnostics: serverDiagnostics });
    Object.setPrototypeOf(srv, new.target.prototype);
    // listen is the native server's own method; a cluster worker sees it
    // through the hook node:cluster installs (misc_modules.go).
    const nativeListen = srv.listen;
    srv.listen = function listen(...args) {
      if (typeof globalThis.__noderatiClusterListen === "function") globalThis.__noderatiClusterListen(this);
      return nativeListen.apply(this, args);
    };
    srv.timeout = 0;
    srv.keepAliveTimeout = options.keepAliveTimeout ?? 5000;
    srv.keepAliveTimeoutBuffer = 1000;
    srv.headersTimeout = options.headersTimeout ?? 60000;
    srv.requestTimeout = options.requestTimeout ?? 300000;
    srv.maxRequestsPerSocket = options.maxRequestsPerSocket ?? 0;
    srv.maxHeadersCount = null;
    srv.maxHeaderSize = options.maxHeaderSize;
    srv.httpAllowHalfOpen = false;
    // net.Server/http.Server configuration node keeps on the instance.
    srv.allowHalfOpen = true;
    srv.noDelay = Boolean(options.noDelay ?? true);
    srv.keepAlive = Boolean(options.keepAlive);
    srv.keepAliveInitialDelay = ~~(options.keepAliveInitialDelay / 1000);
    srv.highWaterMark = options.highWaterMark ?? 65536;
    srv.pauseOnConnect = !!options.pauseOnConnect;
    srv.connectionsCheckingInterval = options.connectionsCheckingInterval ?? 30000;
    srv.httpValidation = options.httpValidation;
    srv.insecureHTTPParser = options.insecureHTTPParser;
    srv.joinDuplicateHeaders = options.joinDuplicateHeaders;
    srv.rejectNonStandardBodyWrites = options.rejectNonStandardBodyWrites ?? false;
    srv.requireHostHeader = options.requireHostHeader ?? true;
    srv.shouldUpgradeCallback = options.shouldUpgradeCallback ?? function() {
      return this.listenerCount('upgrade') > 0;
    };
    return srv;
  }
  // The native server installs these as own methods; the prototype
  // copies only document the API surface.
  close(cb) { return net.Server.prototype.close.call(this, cb); }
  closeAllConnections() {}
  closeIdleConnections() {}
  setTimeout(msecs, cb) { return this; }
  [Symbol.asyncDispose]() {
    return new Promise((resolve, reject) => this.close((err) => (err ? reject(err) : resolve())));
  }
}
Object.setPrototypeOf(Server.prototype, net.Server.prototype);

function createServer(options, requestListener) {
  return new Server(options, requestListener);
}
// The Go transport already routes through HTTP(S)_PROXY/NO_PROXY from the
// process environment; this validates a proxy env the way node does but
// can't re-point the transport at a different one.
function setGlobalProxyFromEnv(env = process.env) {
  if (env === null || typeof env !== "object" || Array.isArray(env)) throw ERR_INVALID_ARG_TYPE("proxyEnv", "object", env);
  const httpProxy = env.http_proxy || env.HTTP_PROXY;
  const httpsProxy = env.https_proxy || env.HTTPS_PROXY;
  if (!httpProxy && !httpsProxy) return () => {};
  for (const p of [httpProxy, httpsProxy]) {
    if (!p) continue;
    try { new URL(p); } catch { throw makeErr(Error, "ERR_PROXY_INVALID_CONFIG", p); }
  }
  return function restore() {};
}
function _connectionListener(socket) {
  throw makeErr(Error, "ERR_METHOD_NOT_IMPLEMENTED", "http._connectionListener is not supported in noderati");
}

const WebSocket = globalThis.WebSocket;
const MessageEvent = globalThis.MessageEvent;
const CloseEvent = globalThis.CloseEvent;


// paserati: a subclass inherits its parent's name when the parent's name
// was set with defineProperty (EventEmitter's is) - pin our own names.
Object.defineProperty(OutgoingMessage, "name", { value: "OutgoingMessage", configurable: true });
Object.defineProperty(Agent, "name", { value: "Agent", configurable: true });
Object.defineProperty(ClientSocket, "name", { value: "ClientSocket", configurable: true });
Object.defineProperty(ClientRequest, "name", { value: "ClientRequest", configurable: true });
// A path set after construction is checked as Node does, so it cannot
// smuggle CR/LF into the request line.
Object.defineProperty(ClientRequest.prototype, "path", {
  get() { return this[kPath]; },
  set(value) {
    const path = String(value);
    if (INVALID_PATH_REGEX.test(path)) throw new C.ERR_UNESCAPED_CHARACTERS("Request path");
    this[kPath] = path;
  },
  configurable: true,
  enumerable: true,
});
Object.defineProperty(Server, "name", { value: "Server", configurable: true });
// Node's http constructors are functions: callable without new.
Agent = callableClass(Agent);
ClientRequest = callableClass(ClientRequest);
IncomingMessage = callableClass(IncomingMessage);
OutgoingMessage = callableClass(OutgoingMessage);
Server = callableClass(Server);
ServerResponse = callableClass(ServerResponse);

globalThis.__noderatiHTTPInternals = { ClientRequest, Agent, Server, urlToHttpOptions };
Object.defineProperty(globalThis, "__noderatiHTTPInternals", { enumerable: false });

export {
  Agent, ClientRequest, IncomingMessage, METHODS, OutgoingMessage, STATUS_CODES, Server, ServerResponse,
  _connectionListener, createServer, get, globalAgent, maxHeaderSize, request, setGlobalProxyFromEnv, setMaxIdleHTTPParsers,
  validateHeaderName, validateHeaderValue, WebSocket, MessageEvent, CloseEvent,
};
export default {
  Agent, ClientRequest, IncomingMessage, METHODS, OutgoingMessage, STATUS_CODES, Server, ServerResponse,
  _connectionListener, createServer, get, globalAgent, maxHeaderSize, request, setGlobalProxyFromEnv, setMaxIdleHTTPParsers,
  validateHeaderName, validateHeaderValue, WebSocket, MessageEvent, CloseEvent,
};
`

const httpsShim = `import http from "http";
import { callableClass } from "noderati-internal:legacy";
import tls from "tls";

const H = globalThis.__noderatiHTTPInternals;

class Agent extends http.Agent {
  constructor(options) {
    super(options);
    this.defaultPort = 443;
    this.protocol = "https:";
    this.maxCachedSessions = this.options.maxCachedSessions;
    if (this.maxCachedSessions === undefined) this.maxCachedSessions = 100;
    this._sessionCache = { map: {}, list: [] };
  }
  getName(options = {}) {
    let name = super.getName(options);
    name += ":";
    if (options.ca) name += options.ca;
    name += ":";
    if (options.cert) name += options.cert;
    name += ":";
    if (options.clientCertEngine) name += options.clientCertEngine;
    name += ":";
    if (options.ciphers) name += options.ciphers;
    name += ":";
    if (options.key) name += options.key;
    name += ":";
    if (options.pfx) name += options.pfx;
    name += ":";
    if (options.rejectUnauthorized !== undefined) name += options.rejectUnauthorized;
    name += ":";
    if (options.servername && options.servername !== options.host) name += options.servername;
    name += ":";
    if (options.minVersion) name += options.minVersion;
    name += ":";
    if (options.maxVersion) name += options.maxVersion;
    name += ":";
    if (options.secureProtocol) name += options.secureProtocol;
    name += ":";
    if (options.crl) name += options.crl;
    name += ":";
    if (options.honorCipherOrder !== undefined) name += options.honorCipherOrder;
    name += ":";
    if (options.ecdhCurve) name += options.ecdhCurve;
    name += ":";
    if (options.dhparam) name += options.dhparam;
    name += ":";
    if (options.secureOptions !== undefined) name += options.secureOptions;
    name += ":";
    if (options.sessionIdContext) name += options.sessionIdContext;
    name += ":";
    if (options.sigalgs) name += JSON.stringify(options.sigalgs);
    name += ":";
    if (options.privateKeyIdentifier) name += options.privateKeyIdentifier;
    name += ":";
    if (options.privateKeyEngine) name += options.privateKeyEngine;
    return name;
  }
}
const globalAgent = new Agent({ keepAlive: true, scheduling: "lifo", timeout: 5000 });

function request(...args) {
  let options = {};
  if (typeof args[0] === "string") {
    const urlStr = args.shift();
    options = H.urlToHttpOptions(new URL(urlStr));
  } else if (args[0] instanceof URL) {
    options = H.urlToHttpOptions(args.shift());
  }
  if (args[0] && typeof args[0] !== "function") Object.assign(options, args.shift());
  options._defaultAgent = globalAgent;
  args.unshift(options);
  return new H.ClientRequest(...args);
}
function get(input, options, cb) {
  const req = request(input, options, cb);
  req.end();
  return req;
}

class Server extends http.Server {
  constructor(options, requestListener) {
    if (typeof options === "function") {
      requestListener = options;
      options = {};
    } else if (options == null) {
      options = {};
    }
    const ctx = options.secureContext || tls.createSecureContext(options);
    super({ ...options, __secureContext: ctx.context }, requestListener);
  }
}
Object.setPrototypeOf(Server.prototype, tls.Server.prototype);

Object.defineProperty(Agent, "name", { value: "Agent", configurable: true });
Object.defineProperty(Server, "name", { value: "Server", configurable: true });
Agent = callableClass(Agent);
Server = callableClass(Server);

function createServer(options, requestListener) {
  return new Server(options, requestListener);
}

export { Agent, Server, createServer, get, globalAgent, request };
export default { Agent, Server, createServer, get, globalAgent, request };
`
