// The secure contexts of node:tls: Node's lib/internal/tls/common.js and
// secure-context.js (MIT, Node.js contributors) over tls_context.go. It is a
// module of its own because it is all checks of options.
import { codes } from "noderati-internal:errors";
import { validateBuffer, validateInt32, validateInteger, validateObject, validateString } from "noderati-internal:validators";
import { Buffer } from "buffer";

const tb = globalThis.__noderatiTLSBinding;
const {
  ERR_CRYPTO_CUSTOM_ENGINE_NOT_SUPPORTED, ERR_INVALID_ARG_TYPE, ERR_INVALID_ARG_VALUE,
  ERR_TLS_INVALID_PROTOCOL_METHOD, ERR_TLS_INVALID_PROTOCOL_VERSION, ERR_TLS_PROTOCOL_VERSION_CONFLICT,
} = codes;

// cliOption reads one of node's command line options; NODE_OPTIONS count as if
// they came first. A worker has a process.execArgv of its own.
export function cliOption(name, takesValue = false) {
  const no = "--no-" + name.slice(2);
  const args = [...tb.nodeOptions(), ...process.execArgv];
  let value;
  for (let i = 0; i < args.length; i++) {
    if (args[i] === name) value = takesValue ? args[++i] : true;
    else if (args[i] === no) value = false;
    else if (args[i].startsWith(name + "=")) value = args[i].slice(name.length + 1);
  }
  return value;
}

// tls's defaults can be assigned to, so they are looked up when needed.
export const tlsDefaults = {
  DEFAULT_CIPHERS: "",
  DEFAULT_ECDH_CURVE: "auto",
  DEFAULT_MIN_VERSION: "TLSv1.2",
  DEFAULT_MAX_VERSION: "TLSv1.3",
};

const versions = { "__proto__": null, "TLSv1": 0x301, "TLSv1.1": 0x302, "TLSv1.2": 0x303, "TLSv1.3": 0x304 };
const TLS1_2 = 0x303, TLS1_3 = 0x304;
const SSL_OP_CIPHER_SERVER_PREFERENCE = 0x400000;

function toVersion(which, v, def) {
  v ??= def;
  if (typeof v === "string" && versions[v]) return versions[v];
  throw new ERR_TLS_INVALID_PROTOCOL_VERSION(v, which);
}

// methodVersions gives the versions of an OpenSSL method name.
function methodVersions(method, min, max) {
  if (typeof method !== "string") return [min, max];
  if (/^SSLv[23]_(client_|server_)?method$/.test(method)) {
    throw new ERR_TLS_INVALID_PROTOCOL_METHOD(method.slice(0, 5) + " methods disabled");
  }
  switch (method.replace(/_(client|server)_method$/, "_method")) {
    case "SSLv23_method": return [min, TLS1_2];
    case "TLS_method": return [0, TLS1_3];
    case "TLSv1_method": return [0x301, 0x301];
    case "TLSv1_1_method": return [0x302, 0x302];
    case "TLSv1_2_method": return [TLS1_2, TLS1_2];
  }
  throw new ERR_TLS_INVALID_PROTOCOL_METHOD("Unknown method: " + method);
}

// The native side reads strings and Uint8Arrays.
function bytes(v) {
  return ArrayBuffer.isView(v) ? Buffer.from(v.buffer, v.byteOffset, v.byteLength) : v;
}

// NativeContext is what a SecureContext's context is. Its methods take what
// Node's do.
class NativeContext {
  static create(min, max) { return Object.setPrototypeOf(tb.newSecureContext(min, max), NativeContext.prototype); }
  setOptions(options) { tb.contextSetOptions(this, options); }
  setKey(key, passphrase) { tb.contextSetKey(this, bytes(key), passphrase); }
  setCert(cert) { tb.contextSetCert(this, bytes(cert)); }
  loadPKCS12(pfx, passphrase) {
    if (typeof pfx === "string") pfx = Buffer.from(pfx);
    if (!ArrayBuffer.isView(pfx)) {
      throw Object.assign(new Error("Unable to load PFX certificate"), { code: "ERR_CRYPTO_OPERATION_FAILED" });
    }
    if (typeof passphrase === "string") passphrase = Buffer.from(passphrase);
    if (passphrase !== undefined && !ArrayBuffer.isView(passphrase)) {
      throw Object.assign(new TypeError("Pass phrase must be a buffer"), { code: "ERR_INVALID_ARG_TYPE" });
    }
    tb.contextLoadPKCS12(this, bytes(pfx), passphrase && bytes(passphrase));
  }
  addCACert(ca) { tb.contextAddCA(this, bytes(ca)); }
  addRootCerts() { tb.contextAddRoots(this); }
  addCRL(crl) { tb.contextAddCRL(this, bytes(crl)); }
  setAllowPartialTrustChain() { tb.contextAllowPartialChain(this); }
  setCiphers(list) { tb.contextSetCiphers(this, list); }
  setCipherSuites(list) { tb.contextSetCipherSuites(this, list); }
  setECDHCurve(list) { tb.contextSetCurves(this, list); }
  setDHParam(param) { return param === true ? undefined : tb.contextCheckDHParam(this, bytes(param)); }
  setSessionIdContext(id) { tb.contextSetSessionIdContext(this, id); }
  setSessionTimeout(seconds) { tb.contextSetSessionTimeout(this, seconds); }
  getTicketKeys() { return tb.contextGetTicketKeys(this); }
  setTicketKeys(keys) { tb.contextSetTicketKeys(this, bytes(keys)); }
  getMinProto() { return tb.contextVersions(this)[0]; }
  getMaxProto() { return tb.contextVersions(this)[1]; }
  setMinProto(v) { tb.contextSetVersions(this, v, this.getMaxProto()); }
  setMaxProto(v) { tb.contextSetVersions(this, this.getMinProto(), v); }
  get _external() {
    tb.contextCheck(this);
    return Object.create(null);
  }
}

export function isNativeContext(v) { return v instanceof NativeContext; }

function validateKeyOrCert(name, value) {
  if (typeof value !== "string" && !ArrayBuffer.isView(value)) {
    throw new ERR_INVALID_ARG_TYPE(name, ["string", "Buffer", "TypedArray", "DataView"], value);
  }
}

function each(value, f) {
  if (Array.isArray(value)) value.forEach((v) => f(v));
  else f(value);
}

function setKey(context, key, passphrase, name) {
  validateKeyOrCert(`${name}.key`, key);
  if (passphrase != null) validateString(passphrase, `${name}.passphrase`);
  context.setKey(key, passphrase);
}

function setCiphers(context, ciphers, name) {
  if (ciphers != null) validateString(ciphers, name);
  const list = (ciphers || tlsDefaults.DEFAULT_CIPHERS).split(":");
  const isSuite = (c) => c.startsWith("TLS_") || c.startsWith("!TLS_");
  // TLS 1.3 has suites and a list of its own.
  const suites = list.filter((c) => c !== "" && isSuite(c)).join(":");
  const older = list.filter((c) => c !== "" && !isSuite(c)).join(":");
  if (suites === "" && older === "") throw new ERR_INVALID_ARG_VALUE(name, list);
  if (suites !== "") context.setCipherSuites(suites);
  context.setCiphers(older);
  if (older === "" && context.getMinProto() < TLS1_3 && context.getMaxProto() > TLS1_2) context.setMinProto(TLS1_3);
}

function setEngineKey(context, options, name) {
  const { key, privateKeyIdentifier, privateKeyEngine } = options;
  if (privateKeyIdentifier == null) return;
  if (privateKeyEngine == null) throw new ERR_INVALID_ARG_VALUE(`${name}.privateKeyEngine`, privateKeyEngine);
  if (key) throw new ERR_INVALID_ARG_VALUE(`${name}.privateKeyIdentifier`, privateKeyIdentifier);
  for (const [n, v] of [["privateKeyIdentifier", privateKeyIdentifier], ["privateKeyEngine", privateKeyEngine]]) {
    if (typeof v !== "string") throw new ERR_INVALID_ARG_TYPE(`${name}.${n}`, ["string", "null", "undefined"], v);
  }
  throw new ERR_CRYPTO_CUSTOM_ENGINE_NOT_SUPPORTED();
}

// The order matters: @SECLEVEL in the cipher list decides which keys will
// do, and a key has to match the certificate set before it.
function configure(context, options, name) {
  validateObject(options, name);
  const { ca, cert, key, passphrase, sigalgs, dhparam, sessionIdContext, clientCertEngine, crl, ticketKeys, sessionTimeout } = options;
  const { ciphers = tlsDefaults.DEFAULT_CIPHERS, ecdhCurve = tlsDefaults.DEFAULT_ECDH_CURVE || "auto" } = options;
  setCiphers(context, ciphers, `${name}.ciphers`);

  if (ca) {
    each(ca, (v) => {
      validateKeyOrCert(`${name}.ca`, v);
      context.addCACert(v);
    });
  } else {
    context.addRootCerts();
  }
  if (options.allowPartialTrustChain) context.setAllowPartialTrustChain();
  if (cert) {
    each(cert, (v) => {
      validateKeyOrCert(`${name}.cert`, v);
      context.setCert(v);
    });
  }
  if (Array.isArray(key)) {
    for (const v of key) {
      setKey(context, v?.pem !== undefined ? v.pem : v, v?.passphrase !== undefined ? v.passphrase : passphrase, name);
    }
  } else if (key) {
    setKey(context, key, passphrase, name);
  }

  if (sigalgs != null) {
    validateString(sigalgs, `${name}.sigalgs`);
    if (sigalgs === "") throw new ERR_INVALID_ARG_VALUE(`${name}.sigalgs`, sigalgs);
  }
  setEngineKey(context, options, name);
  validateString(ecdhCurve, `${name}.ecdhCurve`);
  context.setECDHCurve(ecdhCurve);
  if (dhparam != null) {
    validateKeyOrCert(`${name}.dhparam`, dhparam);
    const warning = context.setDHParam(dhparam === "auto" || dhparam);
    if (warning) process.emitWarning(warning, "SecurityWarning");
  }
  if (crl != null) {
    each(crl, (v) => {
      validateKeyOrCert(`${name}.crl`, v);
      context.addCRL(v);
    });
  }
  if (sessionIdContext != null) {
    validateString(sessionIdContext, `${name}.sessionIdContext`);
    context.setSessionIdContext(sessionIdContext);
  }
  if (options.pfx != null) {
    for (const v of Array.isArray(options.pfx) ? options.pfx : [{ buf: options.pfx }]) {
      context.loadPKCS12(v.buf || v, v.passphrase || passphrase || undefined);
    }
  }
  if (typeof clientCertEngine === "string") throw new ERR_CRYPTO_CUSTOM_ENGINE_NOT_SUPPORTED();
  if (clientCertEngine != null) {
    throw new ERR_INVALID_ARG_TYPE(`${name}.clientCertEngine`, ["string", "null", "undefined"], clientCertEngine);
  }
  if (ticketKeys != null) {
    validateBuffer(ticketKeys, `${name}.ticketKeys`);
    if (ticketKeys.byteLength !== 48) {
      throw new ERR_INVALID_ARG_VALUE(`${name}.ticketKeys`, ticketKeys.byteLength, "must be exactly 48 bytes");
    }
    context.setTicketKeys(ticketKeys);
  }
  if (sessionTimeout != null) {
    validateInt32(sessionTimeout, `${name}.sessionTimeout`, 0);
    context.setSessionTimeout(sessionTimeout);
  }
}

export function SecureContext(secureProtocol, secureOptions, minVersion, maxVersion) {
  if (!(this instanceof SecureContext)) return new SecureContext(secureProtocol, secureOptions, minVersion, maxVersion);
  if (secureProtocol) {
    if (minVersion != null) throw new ERR_TLS_PROTOCOL_VERSION_CONFLICT(minVersion, secureProtocol);
    if (maxVersion != null) throw new ERR_TLS_PROTOCOL_VERSION_CONFLICT(maxVersion, secureProtocol);
  }
  const min = toVersion("minimum", minVersion, tlsDefaults.DEFAULT_MIN_VERSION);
  const max = toVersion("maximum", maxVersion, tlsDefaults.DEFAULT_MAX_VERSION);
  this.context = NativeContext.create(...methodVersions(secureProtocol, min, max));
  if (secureOptions) {
    validateInteger(secureOptions, "secureOptions");
    this.context.setOptions(secureOptions);
  }
}

export function createSecureContext(options) {
  options ||= {};
  let { secureOptions } = options;
  if (options.honorCipherOrder) secureOptions |= SSL_OP_CIPHER_SERVER_PREFERENCE;
  const c = new SecureContext(options.secureProtocol, secureOptions, options.minVersion, options.maxVersion);
  configure(c.context, options, "options");
  return c;
}
