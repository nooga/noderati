// node:tls's JS half: Node's lib/tls.js, lib/internal/tls/common.js,
// secure-context.js and wrap.js (MIT, Node.js contributors) over noderati's
// own native half. A TLSSocket's handle is a TLS layer (tls_layer.go) on the
// handle of the socket it wraps, or of a socket it makes for itself.
import net from "net";
import { callableClass } from "noderati-internal:legacy";
import { Buffer } from "buffer";
import { createHash } from "crypto";
import { codes } from "noderati-internal:errors";
import { validateBoolean, validateBuffer, validateFunction, validateInt32, validateNumber, validateObject, validateString, validateUint32 } from "noderati-internal:validators";
import { SecureContext, cliOption, createSecureContext, isNativeContext, tlsDefaults } from "noderati-internal:tls-context";

const I = globalThis.__noderatiNetInternals;
const tb = globalThis.__noderatiTLSBinding;
const { makeErr, kOwner } = I;
const {
  ERR_INTERNAL_ASSERTION, ERR_INVALID_ARG_TYPE, ERR_INVALID_ARG_VALUE, ERR_OUT_OF_RANGE, ERR_TLS_ALPN_CALLBACK_WITH_PROTOCOLS,
  ERR_TLS_CERT_ALTNAME_FORMAT, ERR_TLS_HANDSHAKE_TIMEOUT, ERR_TLS_INVALID_CONTEXT, ERR_TLS_INVALID_STATE,
  ERR_TLS_RENEGOTIATION_DISABLED, ERR_TLS_REQUIRED_SERVER_NAME, ERR_TLS_SNI_FROM_SERVER,
} = codes;

tlsDefaults.DEFAULT_CIPHERS = "TLS_AES_256_GCM_SHA384:TLS_CHACHA20_POLY1305_SHA256:TLS_AES_128_GCM_SHA256:ECDHE-RSA-AES128-GCM-SHA256:ECDHE-ECDSA-AES128-GCM-SHA256:ECDHE-RSA-AES256-GCM-SHA384:ECDHE-ECDSA-AES256-GCM-SHA384:DHE-RSA-AES128-GCM-SHA256:ECDHE-RSA-AES128-SHA256:DHE-RSA-AES128-SHA256:ECDHE-RSA-AES256-SHA384:DHE-RSA-AES256-SHA384:ECDHE-RSA-AES256-SHA256:DHE-RSA-AES256-SHA256:HIGH:!aNULL:!eNULL:!EXPORT:!DES:!RC4:!MD5:!PSK:!SRP:!CAMELLIA";
tlsDefaults.DEFAULT_CIPHERS = cliOption("--tls-cipher-list", true) || tlsDefaults.DEFAULT_CIPHERS;
tlsDefaults.DEFAULT_MIN_VERSION = cliOption("--tls-min-v1.0") ? "TLSv1" :
  cliOption("--tls-min-v1.1") ? "TLSv1.1" :
  !cliOption("--tls-min-v1.2") && cliOption("--tls-min-v1.3") ? "TLSv1.3" : "TLSv1.2";
tlsDefaults.DEFAULT_MAX_VERSION = !cliOption("--tls-max-v1.3") && cliOption("--tls-max-v1.2") ? "TLSv1.2" : "TLSv1.3";
const CLIENT_RENEG_LIMIT = 3;
const CLIENT_RENEG_WINDOW = 600;

function getCiphers() { return tb.getCiphers(); }

const useOpenSSLCA = !!cliOption("--use-openssl-ca");
const useSystemCA = cliOption("--use-system-ca") ?? process.env.NODE_USE_SYSTEM_CA === "1";
tb.setRootSources(useSystemCA, useOpenSSLCA);

// The lists are frozen and always the same objects.
const lists = { __proto__: null };
const caLists = {
  __proto__: null,
  bundled: () => lists.bundled ??= Object.freeze(tb.bundledCerts()),
  extra: () => lists.extra ??= Object.freeze(tb.extraCerts()),
  system: () => lists.system ??= Object.freeze(tb.systemCerts()),
  default: () => lists.default ??= Object.freeze([
    ...(useOpenSSLCA ? [] : caLists.bundled()),
    ...(useSystemCA && !useOpenSSLCA ? caLists.system() : []),
    ...caLists.extra(),
  ]),
};
function getCACertificates(type = "default") {
  validateString(type, "type");
  if (!caLists[type]) throw new ERR_INVALID_ARG_VALUE("type", type);
  return caLists[type]();
}
function setDefaultCACertificates(certs) {
  if (!Array.isArray(certs)) throw new ERR_INVALID_ARG_TYPE("certs", "Array", certs);
  const list = certs.map((c, i) => {
    if (typeof c === "string") return c;
    if (ArrayBuffer.isView(c)) return Buffer.from(c.buffer, c.byteOffset, c.byteLength);
    throw new ERR_INVALID_ARG_TYPE(`certs[${i}]`, ["string", "ArrayBufferView"], c);
  });
  tb.setUserCerts(list);
  lists.default = undefined;
  caLists.default = () => lists.default ??= Object.freeze(tb.userCerts());
}

function convertALPNProtocols(protocols, out) {
  if (Array.isArray(protocols)) {
    const parts = [];
    protocols.forEach((p, i) => {
      const length = Buffer.byteLength(p);
      if (length > 255) {
        throw new ERR_OUT_OF_RANGE(`The byte length of the protocol at index ${i} exceeds the maximum length.`, "<= 255", length, true);
      }
      parts.push(Buffer.from([length]), Buffer.from(p));
    });
    out.ALPNProtocols = Buffer.concat(parts);
  } else if (ArrayBuffer.isView(protocols)) {
    out.ALPNProtocols = Buffer.from(Buffer.from(protocols.buffer, protocols.byteOffset, protocols.byteLength));
  }
}
// The native side wants plain string lists.
function alpnList(protocols) {
  if (!protocols) return undefined;
  const out = [];
  for (let i = 0; i < protocols.length; i += 1 + protocols[i]) out.push(protocols.toString("utf8", i + 1, i + 1 + protocols[i]));
  return out;
}

// ---- checkServerIdentity --------------------------------------------
function unfqdn(host) { return host.replace(/[.]$/, ""); }
function splitHost(host) { return unfqdn(host).toLowerCase().split("."); }
function check(hostParts, pattern, wildcards) {
  if (!pattern) return false;
  const patternParts = splitHost(pattern);
  if (hostParts.length !== patternParts.length) return false;
  if (patternParts.includes("")) return false;
  const isBad = (s) => /[^!-\u007F]/u.test(s);
  if (patternParts.some(isBad)) return false;
  for (let i = hostParts.length - 1; i > 0; i -= 1) {
    if (hostParts[i] !== patternParts[i]) return false;
  }
  const hostSubdomain = hostParts[0];
  const patternSubdomain = patternParts[0];
  const patternSubdomainParts = patternSubdomain.split("*", 3);
  if (patternSubdomainParts.length === 1 || patternSubdomain.includes("xn--")) return hostSubdomain === patternSubdomain;
  if (!wildcards) return false;
  if (patternSubdomainParts.length > 2) return false;
  if (patternParts.length <= 2) return false;
  const [prefix, suffix] = patternSubdomainParts;
  if (prefix.length + suffix.length > hostSubdomain.length) return false;
  if (!hostSubdomain.startsWith(prefix)) return false;
  if (!hostSubdomain.endsWith(suffix)) return false;
  return true;
}
function canonicalizeIP(ip) {
  if (net.isIPv4(ip)) return ip;
  if (!net.isIPv6(ip)) return ip;
  try {
    const sa = new net.SocketAddress({ address: ip, family: "ipv6" });
    let v = 0n;
    const s = sa.address.toLowerCase();
    const [a, b] = s.includes("::") ? s.split("::") : [s, null];
    const ha = a ? a.split(":") : [];
    const hb = b === null ? [] : (b ? b.split(":") : []);
    const parts = b === null ? ha : [...ha, ...new Array(8 - ha.length - hb.length).fill("0"), ...hb];
    const words = parts.map((p) => parseInt(p, 16));
    let bestStart = -1, bestLen = 0;
    for (let i = 0; i < 8;) {
      if (words[i] !== 0) { i++; continue; }
      let j = i;
      while (j < 8 && words[j] === 0) j++;
      if (j - i > bestLen && j - i > 1) { bestStart = i; bestLen = j - i; }
      i = j;
    }
    const hex = words.map((w) => w.toString(16));
    if (bestStart < 0) return hex.join(":");
    return hex.slice(0, bestStart).join(":") + "::" + hex.slice(bestStart + bestLen).join(":");
  } catch {
    return ip;
  }
}
function splitEscapedAltNames(altNames) {
  const result = [];
  let currentToken = "";
  let offset = 0;
  while (offset !== altNames.length) {
    const nextSep = altNames.indexOf(",", offset);
    const nextQuote = altNames.indexOf('"', offset);
    if (nextQuote !== -1 && (nextSep === -1 || nextQuote < nextSep)) {
      currentToken += altNames.substring(offset, nextQuote);
      const match = /^"((?:[^"\\]|\\.)*)"/.exec(altNames.substring(nextQuote));
      if (!match) throw new ERR_TLS_CERT_ALTNAME_FORMAT();
      currentToken += JSON.parse(match[0]);
      offset = nextQuote + match[0].length;
    } else if (nextSep !== -1) {
      currentToken += altNames.substring(offset, nextSep);
      result.push(currentToken);
      currentToken = "";
      offset = nextSep + 2;
    } else {
      currentToken += altNames.substring(offset);
      offset = altNames.length;
    }
  }
  result.push(currentToken);
  return result;
}
function checkServerIdentity(hostname, cert) {
  const subject = cert.subject;
  const altNames = cert.subjectaltname;
  const dnsNames = [];
  const ips = [];
  hostname = "" + hostname;
  if (altNames) {
    const splitAltNames = altNames.includes('"') ? splitEscapedAltNames(altNames) : altNames.split(", ");
    for (const name of splitAltNames) {
      if (name.startsWith("DNS:")) dnsNames.push(name.slice(4));
      else if (name.startsWith("IP Address:")) ips.push(canonicalizeIP(name.slice(11)));
    }
  }
  let valid = false;
  let reason = "Unknown reason";
  hostname = unfqdn(hostname);
  if (net.isIP(hostname)) {
    valid = ips.includes(canonicalizeIP(hostname));
    if (!valid) reason = "IP: " + hostname + " is not in the cert's list: " + ips.join(", ");
  } else if (dnsNames.length > 0 || (subject && subject.CN)) {
    const hostParts = splitHost(hostname);
    const wildcard = (pattern) => check(hostParts, pattern, true);
    if (dnsNames.length > 0) {
      valid = dnsNames.some(wildcard);
      if (!valid) reason = "Host: " + hostname + ". is not in the cert's altnames: " + altNames;
    } else {
      const cn = subject.CN;
      if (Array.isArray(cn)) valid = cn.some(wildcard);
      else if (cn) valid = wildcard(cn);
      if (!valid) reason = "Host: " + hostname + ". is not cert's CN: " + cn;
    }
  } else {
    reason = "Cert does not contain a DNS name";
  }
  if (!valid) {
    const err = makeErr(Error, "ERR_TLS_CERT_ALTNAME_INVALID", "Hostname/IP does not match certificate's altnames: " + reason);
    err.reason = reason;
    err.host = hostname;
    err.cert = cert;
    return err;
  }
}

// ---- TLSSocket ------------------------------------------------------
const kConnectOptions = Symbol("connect-options");
const kErrorEmitted = Symbol("error-emitted");
const kHandshakeTimeout = Symbol("handshake-timeout");
const kPendingSession = Symbol("pending-session");
const kSessionReady = Symbol("session-ready");
const kSNICallback = Symbol("snicallback");
const kStarted = Symbol("started");
const kVerified = Symbol("verified");
const kWrap = Symbol("wrap");
const caHintCodes = new Set(["DEPTH_ZERO_SELF_SIGNED_CERT", "UNABLE_TO_VERIFY_LEAF_SIGNATURE"]);
const noop = () => {};

function verifyErrorFromInfo(info) {
  if (!info) return null;
  let msg = info.message;
  if (caHintCodes.has(info.code)) msg += "; if the root CA is installed locally, try running Node.js with --use-system-ca";
  const e = new Error(msg);
  e.code = info.code;
  return e;
}
function sslError(info) {
  const e = new Error(info.message);
  e.library = "SSL routines";
  e.reason = info.reason;
  e.code = info.code;
  return e;
}
function connResetException(msg) {
  const e = new Error(msg);
  e.code = "ECONNRESET";
  return e;
}

// wrapStream gives a stream that has no handle of its own one that TLS can
// run on (Node's JSStreamSocket; see js_stream_conn.go).
function wrapStream(stream, onerror) {
  const handle = tb.newStreamHandle();
  stream.pause();
  const ondata = (chunk) => {
    if (typeof chunk === "string" || stream.readableObjectMode === true) {
      stream.pause();
      stream.removeListener("data", ondata);
      onerror(makeErr(Error, "ERR_STREAM_WRAP", "Stream has StringDecoder set or is in objectMode"));
      return;
    }
    handle.feed(chunk);
  };
  stream.on("data", ondata);
  stream.once("end", () => handle.feedEnd());
  handle.onwrite = (buf, done) => {
    if (stream.destroyed) done(true);
    else stream.write(buf, done);
  };
  handle.onshutdown = (done) => {
    stream.end(() => done());
  };
  handle.onflow = (on) => {
    if (on) stream.resume();
    else stream.pause();
  };
  handle.onread = noop;
  stream.resume();
  return handle;
}

// Handle callbacks: this is the TLS handle.
function onhandshakedone() { this[kOwner]._finishInit(); }

// A ticket came. In TLS 1.2 that is before the handshake is over.
function onnewsession(session) {
  const owner = this[kOwner];
  if (owner[kSessionReady]) owner.emit("session", session);
  else owner[kPendingSession] = session;
}

function onhandshaketimeout() { this[kOwner]._handleTimeout(); }

function onerror(info) {
  const owner = this[kOwner];
  if (owner._hadError) return;
  owner._hadError = true;
  const err = sslError(info);
  if (!owner._secureEstablished) {
    owner._closeAfterHandlingError = true;
    owner.destroy(err);
    return;
  }
  // Node emits the error and waits for the peer, who has nothing more to
  // say, to hang up.
  owner.destroy(owner._tlsError(err));
}

function onclienthello(servername, done) {
  const owner = this[kOwner];
  if (!servername || !owner._SNICallback) return done();
  owner.servername = servername;
  let once = false;
  try {
    owner._SNICallback(servername, (err, context) => {
      if (once) return owner.destroy(makeErr(Error, "ERR_MULTIPLE_CALLBACK", "Callback called multiple times"));
      once = true;
      if (err) return owner.destroy(err);
      if (owner._handle === null) return owner.destroy(makeErr(Error, "ERR_SOCKET_CLOSED", "Socket is closed"));
      if (!context) return done();
      const native = context.context || context;
      if (!isNativeContext(native)) return owner.destroy(new TypeError("Invalid SNI context"));
      done(native);
    });
  } catch (err) {
    owner.destroy(err);
  }
}

// onverify is asked before a client that is to refuse a bad server answers
// it; done(true) refuses.
function onverify(done) {
  const owner = this[kOwner];
  const err = verifyPeer(owner);
  if (err) refusePeer(owner, err);
  done(!!err);
}

function closeTLSHandle(cb) {
  const owner = this[kOwner];
  if (owner && owner.ssl === this) owner.ssl = null;
  const wrap = this._parentWrap;
  if (!wrap) {
    this._stop();
    this._parent.close(cb);
  } else if (wrap instanceof net.Socket && wrap._handle && !wrap.destroyed) {
    this._stop();
    if (cb) wrap.once("close", () => cb());
    wrap.destroy();
  } else {
    this._stop(cb);
    if (!wrap.destroyed) wrap.destroy();
  }
}

class TLSSocket extends net.Socket {
  constructor(socket, opts) {
    const tlsOptions = { ...opts };
    if (tlsOptions.enableTrace != null) validateBoolean(tlsOptions.enableTrace, "options.enableTrace");
    if (tlsOptions.ALPNProtocols) convertALPNProtocols(tlsOptions.ALPNProtocols, tlsOptions);
    if (!tlsOptions.secureContext) tlsOptions.secureContext = createSecureContext(tlsOptions);
    else if (!(tlsOptions.secureContext instanceof SecureContext)) throw new ERR_TLS_INVALID_CONTEXT("context");
    const handle = tb.newTLSHandle(!!tlsOptions.isServer);
    handle.onhandshakedone = onhandshakedone;
    handle.onerror = onerror;
    handle.onclienthello = onclienthello;
    handle.onverify = onverify;
    handle.onnewsession = onnewsession;
    handle.onhandshaketimeout = onhandshaketimeout;
    handle._stop = handle.close;
    Object.defineProperty(handle, "writeQueueSize", { get() { return this.queuedBytes(); }, configurable: true, enumerable: true });
    Object.defineProperty(handle, "fd", { get() { return this.fileno(); }, configurable: true, enumerable: true });
    handle.close = closeTLSHandle;
    super({
      handle,
      allowHalfOpen: socket ? socket.allowHalfOpen : tlsOptions.allowHalfOpen,
      pauseOnCreate: tlsOptions.pauseOnConnect,
      manualStart: true,
      highWaterMark: tlsOptions.highWaterMark,
      signal: tlsOptions.signal,
      noDelay: tlsOptions.noDelay,
      keepAlive: tlsOptions.keepAlive,
      keepAliveInitialDelay: tlsOptions.keepAliveInitialDelay,
    });
    this._tlsOptions = tlsOptions;
    this._secureEstablished = false;
    this._securePending = false;
    this._newSessionPending = false;
    this._controlReleased = false;
    this.secureConnecting = true;
    this._SNICallback = null;
    this.servername = null;
    this.alpnProtocol = null;
    this.authorized = false;
    this.authorizationError = null;
    this.encrypted = true;
    this[kStarted] = false;
    this[kVerified] = undefined;
    this[kWrap] = socket || null;
    this.ssl = handle;
    this.on("error", this._tlsError);
    this._init(socket || null, handle);
    // Read on the next tick so the caller can set up listeners.
    process.nextTick(initRead, this, socket);
  }

  _init(socket, handle) {
    const options = this._tlsOptions;
    this.server = options.server;
    const requestCert = !!options.requestCert || !options.isServer;
    this._requestCert = requestCert;
    this._rejectUnauthorized = !!options.rejectUnauthorized;
    if (options.isServer && options.SNICallback &&
        (options.SNICallback !== SNICallback || (options.server && options.server._contexts.length))) {
      validateFunction(options.SNICallback, "options.SNICallback");
      this._SNICallback = options.SNICallback;
    }
    if (options.ALPNProtocols && !Buffer.isBuffer(options.ALPNProtocols)) throw new TypeError("Must give a Buffer as first argument");
    // Without pre-shared keys in crypto/tls the callback is never called.
    if (options.pskCallback) validateFunction(options.pskCallback, "pskCallback");
    if (options.session) setSession(handle, options.session);
    if (!options.isServer) this.on("newListener", onNewListener);
    if (options.handshakeTimeout > 0) handle.setHandshakeTimeout(options.handshakeTimeout);

    handle._parentWrap = socket;
    if (!socket) {
      handle._parent = I.newHandle();
      handle.setParent(handle._parent);
      this.connecting = true;
      return;
    }
    if (socket instanceof net.Socket) {
      this._parent = socket;
      if (socket._handle && !socket.connecting) {
        handle._parent = socket._handle;
        handle.setParent(socket._handle);
      } else {
        // Its handle may still change (a second address is tried).
        this.connecting = true;
        socket.once("connect", () => {
          if (this.destroyed) return;
          handle._parent = socket._handle;
          handle.setParent(socket._handle);
          this.connecting = false;
          this.emit("connect");
        });
      }
      socket.on("close", () => this.destroy());
    } else {
      handle._parent = wrapStream(socket, (err) => this._emitTLSError(err));
      handle.setParent(handle._parent);
      // Unlike in Node what the stream has read is still being decrypted
      // when the stream closes, so that has to finish first.
      let closed = false;
      let inputEnded = false;
      handle.oninputend = () => {
        inputEnded = true;
        if (closed) this.destroy();
      };
      socket.once("close", () => {
        closed = true;
        if (inputEnded || socket.errored || !this[kStarted]) {
          this.destroy();
        } else {
          handle._parent.feedEnd();
          handle.readStart();
        }
      });
    }
    socket.on("error", (err) => this._emitTLSError(err));
  }

  // Another address is tried: the TLS layer moves to a new handle.
  [I.kReinitializeHandle](handle) {
    const layer = this._handle;
    layer._parent = handle;
    layer.setParent(handle);
  }

  _handleTimeout() {
    this._emitTLSError(new ERR_TLS_HANDSHAKE_TIMEOUT());
    this.destroy();
  }
  _emitTLSError(err) {
    const e = this._tlsError(err);
    if (e) this.emit("error", e);
  }
  _tlsError(err) {
    this.emit("_tlsError", err);
    return this._controlReleased ? err : null;
  }
  _releaseControl() {
    if (this._controlReleased) return false;
    this._controlReleased = true;
    this.removeListener("error", this._tlsError);
    return true;
  }

  _finishInit() {
    if (!this._handle) return;
    this.alpnProtocol = this._handle.getALPNNegotiatedProtocol();
    if (this.servername === null) this.servername = this._handle.getServername();
    this._secureEstablished = true;
    if (this._tlsOptions.handshakeTimeout > 0) this._handle.setHandshakeTimeout(0);
    this.emit("secure");
  }

  _start() {
    if (this.connecting) {
      this.once("connect", this._start);
      return;
    }
    if (!this._handle || this[kStarted]) return;
    this[kStarted] = true;
    const wrap = this[kWrap];
    if (wrap && wrap.writableLength > 0) {
      // What its previous owner wrote goes first.
      wrap.write("", (err) => {
        if (err) this.destroy(err);
        else this._startHandshake();
      });
      return;
    }
    this._startHandshake();
  }

  // A client that tls.connect did not make starts its handshake when it has
  // something to say.
  _writeGeneric(writev, data, encoding, cb) {
    if (!this[kStarted] && !this.connecting) this._start();
    return super._writeGeneric(writev, data, encoding, cb);
  }
  _final(cb) {
    if (this[kStarted] || this.connecting || !this._handle) return super._final(cb);
    this._handle._parent.shutdown(() => cb());
  }

  _destroySSL() { this.ssl = null; }

  _startHandshake() {
    if (!this._handle) return;
    const o = this._tlsOptions;
    const ctx = o.secureContext;
    const start = {
      secureContext: ctx && ctx.context,
      requestCert: this._requestCert,
      rejectUnauthorized: this._rejectUnauthorized,
      ALPNProtocols: alpnList(o.ALPNProtocols),
      hello: this._SNICallback !== null,
      refuse: !!o.isServer && !!this.server && this._requestCert && this._rejectUnauthorized,
    };
    // What the wrapped socket has read belongs to the TLS stream.
    const wrap = this[kWrap];
    if (wrap instanceof net.Socket && wrap.readableLength) {
      const parts = [];
      let chunk;
      while ((chunk = wrap.read()) !== null) parts.push(typeof chunk === "string" ? Buffer.from(chunk, wrap.readableEncoding) : chunk);
      start.prefix = Buffer.concat(parts);
    }
    if (!o.isServer) {
      const co = this[kConnectOptions];
      start.servername = this._servername;
      start.rejectUnauthorized = !!(co && co.rejectUnauthorized);
      if (co && co.checkServerIdentity === checkServerIdentity) start.checkHost = connectHost(co);
      else start.gate = !!co;
    }
    this._handle.start(start);
  }

  resetAndDestroy() {
    if (this._handle) throw makeErr(TypeError, "ERR_INVALID_HANDLE_TYPE", "This handle type cannot be sent");
    return super.resetAndDestroy();
  }

  setServername(name) {
    validateString(name, "name");
    if (this._tlsOptions.isServer) throw new ERR_TLS_SNI_FROM_SERVER();
    this._servername = name;
  }
  setSession(session) {
    setSession(this._handle, typeof session === "string" ? Buffer.from(session, "latin1") : session);
  }
  getPeerCertificate(detailed) {
    if (this._handle) return this._handle.getPeerCertificate(!!detailed) || {};
    return null;
  }
  getCertificate() {
    if (this._handle) return this._handle.getCertificate() || {};
    return null;
  }
  getPeerX509Certificate() {
    const raw = this._handle && this._handle.getPeerX509();
    if (!raw) return undefined;
    try {
      const { X509Certificate } = globalThis.__noderatiCryptoX509 || {};
      return X509Certificate ? new X509Certificate(raw) : undefined;
    } catch { return undefined; }
  }
  getX509Certificate() { return undefined; }
  getProtocol() { return this._handle ? this._handle.getProtocol() : null; }
  getCipher() { return this._handle ? this._handle.getCipher() : null; }
  getSession() { return this._handle ? this._handle.getSession() : null; }
  getTLSTicket() { return this._handle ? this._handle.getTLSTicket() : null; }
  isSessionReused() { return this._handle ? this._handle.isSessionReused() : null; }
  getFinished() { return this._handle ? undefined : null; }
  getPeerFinished() { return this._handle ? undefined : null; }
  getEphemeralKeyInfo() {
    if (!this._handle) return null;
    return this._tlsOptions.isServer ? null : {};
  }
  getSharedSigalgs() { return this._handle ? [] : null; }
  exportKeyingMaterial(length, label, context) {
    validateUint32(length, "length", true);
    validateString(label, "label");
    if (context !== undefined) validateBuffer(context, "context");
    if (!this._secureEstablished) throw new ERR_TLS_INVALID_STATE();
    return this._handle.exportKeyingMaterial(length, label, context);
  }
  // crypto/tls sizes its records itself; the answer is about the argument.
  setMaxSendFragment(size) {
    validateInt32(size, "size");
    return size >= 512 && size <= 16384;
  }
  // crypto/tls does not renegotiate, whoever asks.
  renegotiate(options, callback) {
    validateObject(options, "options");
    if (callback !== undefined) validateFunction(callback, "callback");
    if (this.destroyed) return undefined;
    if (callback) process.nextTick(callback, new ERR_TLS_RENEGOTIATION_DISABLED());
    return false;
  }
  disableRenegotiation() { this._disableRenegotiation = true; }
  enableTrace() {}
  get _connecting() { return this.connecting; }
}

// initRead starts the data flowing. Reading does not wait for a consumer: it
// is what sees that the peer hung up.
function initRead(tlsSocket, socket) {
  if (!tlsSocket._handle) return;
  if (socket && (tlsSocket._tlsOptions.isServer || tlsSocket[kConnectOptions])) tlsSocket._start();
  tlsSocket.read(0);
}

function setSession(handle, session) {
  if (!ArrayBuffer.isView(session)) throw makeErr(TypeError, "ERR_INVALID_ARG_TYPE", "Session must be a buffer");
  handle?.setSession(session);
}

function onNewListener(event) {
  if (event !== "session" || !this._handle) return;
  this._handle.enableSessionCallbacks();
  this.removeListener("newListener", onNewListener);
}

function connectHost(options) {
  return options.servername || options.host || (options.socket && options.socket._host) || "localhost";
}

// verifyPeer is the client's verdict on the server, given once.
function verifyPeer(socket) {
  if (socket[kVerified] !== undefined) return socket[kVerified];
  const options = socket[kConnectOptions];
  let err = verifyErrorFromInfo(socket._handle.verifyError());
  // The name was checked when the session that is resumed was made.
  if (!err && !socket.isSessionReused()) {
    err = options.checkServerIdentity(connectHost(options), socket.getPeerCertificate(true));
  }
  return socket[kVerified] = err || null;
}
function refusePeer(socket, err) {
  socket.authorized = false;
  socket.authorizationError = err.code || err.message;
  socket.destroy(err);
}

function onConnectEnd() {
  if (this._hadError) return;
  const options = this[kConnectOptions];
  this._hadError = true;
  const error = connResetException("Client network socket disconnected before secure TLS connection was established");
  error.path = options.path;
  error.host = options.host;
  error.port = options.port;
  error.localAddress = options.localAddress;
  this.destroy(error);
}

function onConnectSecure() {
  const options = this[kConnectOptions];
  const err = verifyPeer(this);
  if (err) {
    if (options.rejectUnauthorized !== false) {
      refusePeer(this, err);
      return;
    }
    this.authorized = false;
    this.authorizationError = err.code || err.message;
  } else {
    this.authorized = true;
  }
  this.secureConnecting = false;
  this.emit("secureConnect");
  this[kSessionReady] = true;
  const session = this[kPendingSession];
  this[kPendingSession] = null;
  if (session) this.emit("session", session);
  this.removeListener("end", onConnectEnd);
}

function normalizeConnectArgs(listArgs) {
  const args = net._normalizeArgs(listArgs);
  const options = args[0];
  const cb = args[1];
  if (listArgs[1] !== null && typeof listArgs[1] === "object") Object.assign(options, listArgs[1]);
  else Object.assign(options, listArgs[2]);
  return cb ? [options, cb] : [options];
}

let warnedUnauthorized = false;
function unauthorizedAllowed() {
  const allowed = process.env.NODE_TLS_REJECT_UNAUTHORIZED === "0";
  if (allowed && !warnedUnauthorized) {
    warnedUnauthorized = true;
    process.emitWarning("Setting the NODE_TLS_REJECT_UNAUTHORIZED environment variable to '0' makes TLS connections " +
      "and HTTPS requests insecure by disabling certificate verification.");
  }
  return allowed;
}

function connect(...args) {
  args = normalizeConnectArgs(args);
  let options = args[0];
  const cb = args[1];
  const allowUnauthorized = unauthorizedAllowed();
  options = {
    rejectUnauthorized: !allowUnauthorized,
    ciphers: tlsDefaults.DEFAULT_CIPHERS,
    checkServerIdentity,
    minDHSize: 1024,
    ...options,
  };
  if (!options.keepAlive) options.singleUse = true;
  validateFunction(options.checkServerIdentity, "options.checkServerIdentity");
  validateNumber(options.minDHSize, "options.minDHSize", 1);
  const context = options.secureContext || tlsModule.createSecureContext(options);
  if (options.servername && net.isIP(options.servername)) {
    throw new ERR_INVALID_ARG_VALUE("options.servername", options.servername, "Setting the TLS ServerName to an IP address is not permitted.");
  }
  const tlssock = new TLSSocket(options.socket, {
    allowHalfOpen: options.allowHalfOpen,
    pipe: !!options.path,
    secureContext: context,
    isServer: false,
    requestCert: true,
    rejectUnauthorized: options.rejectUnauthorized !== false,
    session: options.session,
    ALPNProtocols: options.ALPNProtocols,
    requestOCSP: options.requestOCSP,
    enableTrace: options.enableTrace,
    pskCallback: options.pskCallback,
    highWaterMark: options.highWaterMark,
    signal: options.signal,
    noDelay: options.noDelay,
    keepAlive: options.keepAlive,
    keepAliveInitialDelay: options.keepAliveInitialDelay,
  });
  // An explicit undefined means true as well.
  options.rejectUnauthorized = options.rejectUnauthorized !== false;
  tlssock[kConnectOptions] = options;
  if (cb) tlssock.once("secureConnect", cb);
  if (!options.socket) {
    if (options.timeout) tlssock.setTimeout(options.timeout);
    tlssock.connect(options, tlssock._start);
  }
  tlssock._releaseControl();
  if (options.session) tlssock.setSession(options.session);
  if (options.servername) tlssock.setServername(options.servername);
  tlssock.on("secure", onConnectSecure);
  tlssock.prependListener("end", onConnectEnd);
  return tlssock;
}

// ---- Server ---------------------------------------------------------
function SNICallback(servername, callback) {
  const contexts = this.server._contexts;
  for (let i = contexts.length - 1; i >= 0; --i) {
    const elem = contexts[i];
    if (elem[0].test(servername)) {
      callback(null, elem[1]);
      return;
    }
  }
  callback(null, undefined);
}

function onServerSocketSecure() {
  if (this._requestCert) {
    const verifyError = verifyErrorFromInfo(this._handle.verifyError());
    if (verifyError) {
      this.authorizationError = verifyError.code;
      if (this._rejectUnauthorized) this.destroy();
    } else {
      this.authorized = true;
    }
  }
  if (!this.destroyed && this._releaseControl()) {
    this.secureConnecting = false;
    this._tlsOptions.server.emit("secureConnection", this);
  }
}

function onSocketTLSError(err) {
  if (!this._controlReleased && !this[kErrorEmitted]) {
    this[kErrorEmitted] = true;
    this._tlsOptions.server.emit("tlsClientError", err, this);
  }
}

function onSocketClose(err) {
  // Closed because of an error: no need to emit it twice.
  if (err) return;
  if (!this._controlReleased && !this[kErrorEmitted]) {
    this[kErrorEmitted] = true;
    this._tlsOptions.server.emit("tlsClientError", connResetException("socket hang up"), this);
  }
}

function tlsConnectionListener(rawSocket) {
  const socket = new TLSSocket(rawSocket, {
    secureContext: this._sharedCreds,
    isServer: true,
    server: this,
    requestCert: this.requestCert,
    rejectUnauthorized: this.rejectUnauthorized,
    handshakeTimeout: this[kHandshakeTimeout],
    ALPNProtocols: this.ALPNProtocols,
    SNICallback: this[kSNICallback] || SNICallback,
    pauseOnConnect: this.pauseOnConnect,
  });
  socket.on("secure", onServerSocketSecure);
  socket[kErrorEmitted] = false;
  socket.on("close", onSocketClose);
  socket.on("_tlsError", onSocketTLSError);
  socket.on("error", onSocketTLSError);
}

class Server extends net.Server {
  constructor(options, listener) {
    if (typeof options === "function") {
      listener = options;
      options = {};
    } else if (options == null || typeof options === "object") {
      options ??= {};
    } else {
      throw new ERR_INVALID_ARG_TYPE("options", "Object", options);
    }
    super(options, tlsConnectionListener);
    this._manualStart = true;
    Object.defineProperty(this, "_manualStart", { enumerable: false });
    this._contexts = [];
    this.requestCert = options.requestCert === true;
    this.rejectUnauthorized = options.rejectUnauthorized !== false;
    this.ALPNCallback = options.ALPNCallback;
    if (this.ALPNCallback && options.ALPNProtocols) throw new ERR_TLS_ALPN_CALLBACK_WITH_PROTOCOLS();
    if (options.sessionTimeout) this.sessionTimeout = options.sessionTimeout;
    if (options.ticketKeys) this.ticketKeys = options.ticketKeys;
    if (options.ALPNProtocols) convertALPNProtocols(options.ALPNProtocols, this);
    this.setSecureContext(options);
    this[kHandshakeTimeout] = options.handshakeTimeout || 120000;
    this[kSNICallback] = options.SNICallback;
    validateNumber(this[kHandshakeTimeout], "options.handshakeTimeout");
    if (options.SNICallback) validateFunction(options.SNICallback, "options.SNICallback");
    if (options.pskCallback) validateFunction(options.pskCallback, "options.pskCallback");
    if (options.pskIdentityHint) validateString(options.pskIdentityHint, "options.pskIdentityHint");
    if (listener) this.on("secureConnection", listener);
  }
  setSecureContext(options) {
    validateObject(options, "options");
    for (const name of ["pfx", "key", "passphrase", "cert", "clientCertEngine", "ca", "minVersion", "maxVersion",
      "secureProtocol", "crl", "ciphers", "dhparam", "secureOptions"]) {
      this[name] = options[name] || undefined;
    }
    for (const name of ["sigalgs", "ecdhCurve", "privateKeyIdentifier", "privateKeyEngine"]) this[name] = options[name];
    this.honorCipherOrder = options.honorCipherOrder !== undefined ? !!options.honorCipherOrder : true;
    this.sessionIdContext = options.sessionIdContext ||
      createHash("sha1").update(process.argv.join(" ")).digest("hex").slice(0, 32);
    if (options.sessionTimeout) this.sessionTimeout = options.sessionTimeout;
    if (options.ticketKeys) this.ticketKeys = options.ticketKeys;
    this._sharedCreds = createSecureContext(this);
  }
  _getServerData() { return { ticketKeys: this.getTicketKeys().toString("hex") }; }
  _setServerData(data) { this.setTicketKeys(Buffer.from(data.ticketKeys, "hex")); }
  addContext(servername, context) {
    if (!servername) throw new ERR_TLS_REQUIRED_SERVER_NAME();
    const re = new RegExp("^" + servername.replace(/([.^$+?\-\\[\]{}])/g, "\\$1").replaceAll("*", "[^.]*") + "$");
    const secureContext = context instanceof SecureContext ? context : createSecureContext(context);
    this._contexts.push([re, secureContext.context]);
  }
  getTicketKeys() { return this._sharedCreds.context.getTicketKeys(); }
  setTicketKeys(keys) {
    validateBuffer(keys);
    if (keys.byteLength !== 48) throw new ERR_INTERNAL_ASSERTION("Session ticket keys must be a 48-byte buffer");
    this._sharedCreds.context.setTicketKeys(keys);
  }
  [Symbol.for("nodejs.rejection")](err, event, sock) {
    if (event === "secureConnection") {
      sock.destroy(err);
      return;
    }
    const base = net.Server.prototype[Symbol.for("nodejs.rejection")];
    if (base) base.call(this, err, event, sock);
    else this.emit("error", err);
  }
}

function createServer(options, listener) {
  return new Server(options, listener);
}


// paserati: a subclass inherits its parent's name when the parent's name
// was set with defineProperty (EventEmitter's is) - pin our own names.
Object.defineProperty(TLSSocket, "name", { value: "TLSSocket", configurable: true });
Object.defineProperty(Server, "name", { value: "Server", configurable: true });
// Node's tls constructors are functions: callable without new.
TLSSocket = callableClass(TLSSocket);
Server = callableClass(Server);

const tlsModule = {
  CLIENT_RENEG_LIMIT, CLIENT_RENEG_WINDOW,
  SecureContext, Server, TLSSocket, checkServerIdentity, connect, convertALPNProtocols,
  createSecureContext, createServer, getCACertificates, getCiphers, setDefaultCACertificates,
};
for (const k of Object.keys(tlsDefaults)) {
  Object.defineProperty(tlsModule, k, {
    enumerable: true, configurable: true,
    get() { return tlsDefaults[k]; },
    set(v) { tlsDefaults[k] = v; },
  });
}
Object.defineProperty(tlsModule, "rootCertificates", { enumerable: true, configurable: false, get: caLists.bundled });
globalThis.__noderatiTLSInternals = { TLSSocket, createSecureContext, checkServerIdentity };
Object.defineProperty(globalThis, "__noderatiTLSInternals", { enumerable: false });

export {
  CLIENT_RENEG_LIMIT, CLIENT_RENEG_WINDOW, SecureContext, Server, TLSSocket, checkServerIdentity, connect,
  convertALPNProtocols, createSecureContext, createServer, getCACertificates, getCiphers, setDefaultCACertificates,
};
export const DEFAULT_CIPHERS = tlsDefaults.DEFAULT_CIPHERS;
export const DEFAULT_ECDH_CURVE = tlsDefaults.DEFAULT_ECDH_CURVE;
export const DEFAULT_MIN_VERSION = tlsDefaults.DEFAULT_MIN_VERSION;
export const DEFAULT_MAX_VERSION = tlsDefaults.DEFAULT_MAX_VERSION;
export const rootCertificates = caLists.bundled();
export default tlsModule;
