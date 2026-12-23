package host

// moduleShim is node:module, and with it the whole CommonJS loader:
// Module, Module._load/_resolveFilename/_extensions/_cache, require(),
// require.main, module.children/parent/loaded, require(esm) and
// registerHooks. It is written in JS, the way Node's own loader is, so
// that the pieces real packages patch (Module.prototype.require,
// Module._resolveFilename, Module._extensions['.js'], Module.wrap,
// require.cache) are the ones the loader actually goes through. The Go
// half (resolution, file reading, compiling the wrapper, builtins) is
// noderati-internal-cjs, in cjs.go.
const moduleShim = `import { dirname, resolve as pathResolve, join as pathJoin, isAbsolute, basename } from "path";
import { fileURLToPath, pathToFileURL } from "url";
import { inspect } from "util";
import * as native from "noderati-internal-cjs";
import {
  HooksThread, defaultLoad, defaultResolve, loadOnThisThread, onHooksThread, registerOnThisThread,
  resolveOnThisThread, sourceText,
} from "noderati-internal:hooks";

const kParent = new WeakMap();
const kFormat = Symbol("kFormat");
const kForceCJS = Symbol("kForceCJS");
const kIsESM = Symbol("kIsESM");

function nodeError(Ctor, code, message) {
  const err = new Ctor(message);
  Object.defineProperty(err, "code", { value: code, enumerable: true, writable: true, configurable: true });
  return err;
}

function received(value) {
  if (value == null) return " Received " + value;
  if (typeof value === "function") return " Received function " + value.name;
  if (typeof value === "object") {
    const ctor = value.constructor;
    if (ctor && ctor.name) return " Received an instance of " + ctor.name;
    return " Received " + String(value);
  }
  let shown = typeof value === "string" ? value : typeof value === "bigint" ? value + "n" : String(value);
  if (shown.length > 28) shown = shown.slice(0, 25) + "...";
  if (typeof value === "string") shown = "'" + shown + "'";
  return " Received type " + typeof value + " (" + shown + ")";
}

function validateString(value, name) {
  if (typeof value !== "string") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
      'The "' + name + '" argument must be of type string.' + received(value));
  }
}

function setOwn(obj, key, value) {
  Object.defineProperty(obj, key, { value, writable: true, enumerable: true, configurable: true });
}

function updateChildren(parent, child, scan) {
  const children = parent && parent.children;
  if (children && !(scan && children.includes(child))) children.push(child);
}

export function Module(id = "", parent) {
  this.id = id;
  this.path = dirname(id);
  setOwn(this, "exports", {});
  kParent.set(this, parent);
  updateChildren(parent, this, false);
  this.filename = null;
  this.loaded = false;
  this.children = [];
}

// As Node's pendingDeprecate: DEP0144, once, only with
// --pending-deprecation (or NODE_PENDING_DEPRECATION=1).
let warnedParent = false;
function warnModuleParent() {
  if (warnedParent) return;
  const pending = process.execArgv.includes("--pending-deprecation") || process.env.NODE_PENDING_DEPRECATION === "1";
  if (!pending) return;
  warnedParent = true;
  process.emitWarning("module.parent is deprecated due to accuracy issues. Please use " +
    "require.main to find program entry point instead.", "DeprecationWarning", "DEP0144");
}
Object.defineProperty(Module.prototype, "parent", {
  get() { warnModuleParent(); return kParent.get(this); },
  set(value) { warnModuleParent(); kParent.set(this, value); },
  enumerable: false,
  configurable: true,
});
Object.defineProperty(Module.prototype, "isPreloading", {
  get() { return false; },
  enumerable: false,
  configurable: true,
});

Module.Module = Module;
Module._cache = Object.create(null);
Module._pathCache = Object.create(null);
Module._extensions = Object.create(null);
Module.globalPaths = [];
Module.builtinModules = Object.freeze(native.builtinModules.slice());

const defaultWrapper = [
  "(function (exports, require, module, __filename, __dirname) { ",
  "\n});",
];
Module.wrapper = defaultWrapper.slice();
const defaultWrap = function wrap(script) {
  return Module.wrapper[0] + script + Module.wrapper[1];
};
Module.wrap = defaultWrap;

function isRelativeRequest(request) {
  return request === "." || request === ".." || request.startsWith("./") ||
    request.startsWith("../") || isAbsolute(request);
}

function moduleNotFound(request, parent) {
  return withRequireStack("Cannot find module '" + request + "'", parent);
}

function withRequireStack(message, parent) {
  const requireStack = [];
  for (let cursor = parent; cursor; cursor = kParent.get(cursor)) {
    requireStack.push(cursor.filename || cursor.id);
  }
  if (requireStack.length > 0) {
    message = message + "\nRequire stack:\n- " + requireStack.join("\n- ");
  }
  const err = new Error(message);
  err.code = "MODULE_NOT_FOUND";
  err.requireStack = requireStack;
  return err;
}

// resolveFrom is the native resolver with the extensions registered now.
// A miss it can explain (an exports target that does not exist, a broken
// "main") gets the require stack here, where the parents are known.
function resolveFrom(request, from, parent) {
  try {
    return native.resolve(request, from, Object.keys(Module._extensions));
  } catch (err) {
    if (err.code !== "MODULE_NOT_FOUND") throw err;
    const found = withRequireStack(err.message, parent);
    if (err.path) {
      found.path = err.path;
      found.requestPath = request;
    }
    throw found;
  }
}

function unknownBuiltin(request) {
  return nodeError(Error, "ERR_UNKNOWN_BUILTIN_MODULE", "No such built-in module: " + request);
}

function parentPath(parent) {
  if (!parent) return "";
  if (parent.filename) return parent.filename;
  if (parent.id && parent.id !== "." && parent.id !== "<repl>" && parent.id !== "internal/preload") {
    return parent.id;
  }
  return "";
}

Module._resolveFilename = function _resolveFilename(request, parent, isMain, options) {
  if (native.builtinKind(request) === 1) return request;
  if (request.startsWith("node:")) {
    if (native.isBuiltin(request)) return request;
    throw unknownBuiltin(request);
  }
  let filename = "";
  if (options && options.paths) {
    if (!Array.isArray(options.paths)) {
      throw nodeError(TypeError, "ERR_INVALID_ARG_VALUE",
        "The property 'options.paths' is invalid." + received(options.paths));
    }
    for (const dir of options.paths) {
      filename = resolveFrom(request, pathJoin(pathResolve(dir), "_"), parent);
      if (filename) break;
    }
  } else {
    filename = resolveFrom(request, parentPath(parent), parent);
  }
  if (!filename && !isRelativeRequest(request) && !request.startsWith("#")) {
    for (const dir of Module.globalPaths) {
      filename = resolveFrom(pathJoin(dir, request), "", parent);
      if (filename) break;
    }
  }
  if (!filename) throw moduleNotFound(request, parent);
  return filename;
};

Module._resolveLookupPaths = function _resolveLookupPaths(request, parent) {
  if (native.isBuiltin(request) && (request.startsWith("node:") || native.builtinKind(request) === 1)) {
    return null;
  }
  if (!isRelativeRequest(request) || isAbsolute(request)) {
    if (isAbsolute(request)) return [dirname(request)];
    let paths = Module.globalPaths.slice();
    if (parent && parent.paths && parent.paths.length) paths = parent.paths.concat(paths);
    return paths.length > 0 ? paths : null;
  }
  const from = parentPath(parent);
  if (!from) return ["."];
  return [dirname(from)];
};

Module._findPath = function _findPath(request, paths, isMain) {
  const absolute = isAbsolute(request);
  const dirs = absolute ? [""] : (paths || []);
  for (const dir of dirs) {
    const candidate = absolute ? request : pathResolve(dir, request);
    const filename = resolveFrom(candidate, "");
    if (filename) return filename;
  }
  return false;
};

Module._nodeModulePaths = function _nodeModulePaths(from) {
  return native.nodeModulePaths(String(from));
};

Module._initPaths = function _initPaths() {
  const env = process.env;
  const homeDir = env.HOME;
  const nodePath = env.NODE_PATH;
  const prefixDir = pathResolve(process.execPath, "..", "..");
  let paths = [pathResolve(prefixDir, "lib", "node")];
  if (homeDir) {
    paths.unshift(pathResolve(homeDir, ".node_libraries"));
    paths.unshift(pathResolve(homeDir, ".node_modules"));
  }
  if (nodePath) {
    paths = nodePath.split(":").filter(Boolean).concat(paths);
  }
  Module.globalPaths = paths.slice();
};

Module._preloadModules = function _preloadModules(requests) {
  if (!Array.isArray(requests)) return;
  const parent = new Module("internal/preload", null);
  try {
    parent.paths = Module._nodeModulePaths(process.cwd());
  } catch {}
  for (const request of requests) parent.require(request);
};

function loadBuiltin(id) {
  const exports = native.loadBuiltin(id);
  return exports;
}

function setMain(module) {
  setOwn(process, "mainModule", module);
  module.id = ".";
}

// Per-parent-directory resolution cache, as in Node: a second require() of
// the same request from the same directory skips resolution entirely.
const relativeResolveCache = Object.create(null);

Module._load = function _load(request, parent, isMain) {
  let relResolveCacheIdentifier;
  if (parent) {
    relResolveCacheIdentifier = parent.path + "\x00" + request;
    const filename = relativeResolveCache[relResolveCacheIdentifier];
    if (filename !== undefined) {
      const cachedModule = Module._cache[filename];
      if (cachedModule !== undefined) return cachedExports(cachedModule, parent);
      delete relativeResolveCache[relResolveCacheIdentifier];
    }
  }
  if (request.startsWith("node:")) {
    if (!native.isBuiltin(request)) throw unknownBuiltin(request);
    return loadBuiltin(request.slice(5));
  }
  if (hooks.length > 0) return loadWithHooks(request, parent, isMain, relResolveCacheIdentifier);
  const filename = Module._resolveFilename(request, parent, isMain);
  const cached = Module._cache[filename];
  if (cached !== undefined) return cachedExports(cached, parent);
  if (native.isBuiltin(filename) && !isAbsolute(filename)) return loadBuiltin(filename.replace(/^node:/, ""));
  if (relResolveCacheIdentifier !== undefined) relativeResolveCache[relResolveCacheIdentifier] = filename;
  return loadNew(filename, parent, isMain, undefined);
};

// cachedExports is require() of a module already in the cache. A CommonJS
// module still running shares what it has exported so far; an ES module's
// exports do not exist yet.
function cachedExports(cached, parent) {
  updateChildren(parent, cached, true);
  if (cached.loaded === false && cached[kIsESM]) {
    native.requireCycleError(cached.filename, parentPath(kParent.get(cached)));
  }
  return cached.exports;
}

function loadNew(filename, parent, isMain, prepare) {
  const module = new Module(filename, parent);
  if (isMain) setMain(module);
  Module._cache[filename] = module;
  let threw = true;
  try {
    if (prepare) prepare(module);
    else module.load(filename);
    threw = false;
  } finally {
    if (threw) {
      delete Module._cache[filename];
      const children = parent && parent.children;
      if (children) {
        const index = children.indexOf(module);
        if (index !== -1) children.splice(index, 1);
      }
    }
  }
  return module.exports;
}

function findLongestRegisteredExtension(filename) {
  const name = basename(filename);
  let index = 0;
  let startIndex = 0;
  while ((index = name.indexOf(".", startIndex)) !== -1) {
    startIndex = index + 1;
    if (index === 0) continue;
    const ext = name.slice(index);
    if (Module._extensions[ext]) return ext;
  }
  return ".js";
}

Module.prototype.load = function load(filename) {
  this.filename = filename;
  this.paths = Module._nodeModulePaths(dirname(filename));
  const extension = findLongestRegisteredExtension(filename);
  Module._extensions[extension](this, filename);
  this.loaded = true;
};

Module.prototype.require = function require(id) {
  validateString(id, "id");
  if (id === "") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_VALUE",
      "The argument 'id' must be a non-empty string. Received ''");
  }
  return Module._load(id, this, false);
};

function useCustomWrapper() {
  return Module.wrap !== defaultWrap ||
    Module.wrapper[0] !== defaultWrapper[0] || Module.wrapper[1] !== defaultWrapper[1];
}

Module.prototype._compile = function _compile(content, filename, format) {
  if (format === "module") {
    this.exports = requireESM(filename, kParent.get(this), this);
    return;
  }
  let compiled;
  if (useCustomWrapper()) {
    let source = String(content);
    if (source.startsWith("#!")) {
      const nl = source.indexOf("\n");
      source = nl === -1 ? "" : source.slice(nl);
    }
    compiled = native.compile(source, filename, Module.wrap(source));
  } else {
    compiled = native.compile(String(content), filename);
  }
  const require = makeRequireFunction(this);
  const exports = this.exports;
  return Reflect.apply(compiled, exports, [exports, require, this, filename, dirname(filename)]);
};

function stripBOM(content) {
  return content.charCodeAt(0) === 0xFEFF ? content.slice(1) : content;
}

Module._extensions[".js"] = function (module, filename) {
  const content = native.readFile(filename);
  const format = module[kForceCJS] ? "commonjs" : native.format(filename, content);
  if (format === "module") {
    module.exports = requireESM(filename, kParent.get(module), module);
    return;
  }
  module._compile(content, filename, "commonjs");
};

Module._extensions[".json"] = function (module, filename) {
  const content = native.readFile(filename);
  try {
    setOwn(module, "exports", JSON.parse(stripBOM(content)));
  } catch (err) {
    err.message = filename + ": " + err.message;
    throw err;
  }
};

Module._extensions[".node"] = function (module, filename) {
  throw nodeError(Error, "ERR_DLOPEN_FAILED",
    "Cannot load native addon " + filename + ": noderati does not support Node-API addons");
};

function makeRequireFunction(mod) {
  const require = function require(path) {
    return mod.require(path);
  };
  function resolve(request, options) {
    validateString(request, "request");
    return Module._resolveFilename(request, mod, false, options);
  }
  require.resolve = resolve;
  function paths(request) {
    validateString(request, "request");
    return Module._resolveLookupPaths(request, mod);
  }
  resolve.paths = paths;
  setOwn(require, "main", process.mainModule);
  require.extensions = Module._extensions;
  require.cache = Module._cache;
  return require;
}

// importNow imports a module graph known to evaluate synchronously, at once:
// its namespace, or what it threw.
function importNow(url, filename, parent) {
  const promise = native.importNow(url);
  const settled = native.promiseState(promise);
  if (settled[0] === "fulfilled") return settled[1];
  promise.then(undefined, () => {});
  if (settled[0] === "pending") native.asyncModuleError(filename, parentPath(parent));
  native.explainESMScope(settled[1], filename);
  throw settled[1];
}

// requireESM evaluates the ES module in filename for require(), on behalf
// of module, its entry in the CommonJS cache.
function requireESM(filename, parent, module) {
  const from = parentPath(parent);
  module[kIsESM] = true;
  const running = [];
  for (const key of Object.keys(Module._cache)) {
    const m = Module._cache[key];
    if (m && m.loaded === false && !m[kIsESM]) running.push(m.filename);
  }
  // The caller is an ES module, still evaluating, when it got its require
  // from createRequire and its body is on the stack.
  const inBody = from && new Error().stack.includes("<script> (" + from + ":");
  native.checkRequire(filename, from, running, inBody ? [from] : []);
  warnRequireESM(filename, from);
  const url = native.pathToFileHref(filename);
  const namespace = importNow(url, filename, parent);
  if ("module.exports" in namespace) return namespace["module.exports"];
  if (!("default" in namespace) || "__esModule" in namespace) return namespace;
  return importNow("noderati-required:" + url, filename, parent);
}

// --trace-require-module: say, once, which require() loaded an ES module.
let warnedRequireESM = false;
function warnRequireESM(filename, from) {
  if (warnedRequireESM) return;
  const mode = native.traceRequireModule();
  if (!mode || (mode === "no-node-modules" && /[\\/]node_modules[\\/]/.test(from))) return;
  warnedRequireESM = true;
  process.emitWarning((from ? "CommonJS module " + from : "") + " is loading ES Module " + filename +
    " using require().\nSupport for loading ES Module in require() is an experimental feature " +
    "and might change at any time", "ExperimentalWarning");
}

// registerHooks({ resolve, load }): synchronous customization hooks, for
// require() (loadWithHooks) and import (hookLoad).
const hooks = [];
// The thread that runs the hooks of register() and --experimental-loader,
// once there are any. They apply to import only.
let hooksThread;
const importsResolved = new Map();

function updateImportHooks() {
  native.setImportHooks(hooks.length > 0 || hooksThread !== undefined || onHooksThread());
}

function resolveForImport(specifier, context) {
  if (onHooksThread()) return resolveOnThisThread(specifier, context);
  const resolved = runChain("resolve", specifier, context, (value, ctx) =>
    hooksThread ? hooksThread.call("resolve", [value, ctx]) : defaultResolve(value, ctx));
  if (typeof resolved.url !== "string") throw badResolvedURL(resolved.url);
  return resolved;
}

function badResolvedURL(url) {
  return nodeError(TypeError, "ERR_INVALID_RETURN_PROPERTY_VALUE",
    "Expected a URL string to be returned for the \"url\" from the \"resolve\" hook but got " + typeof url + ".");
}

// hookLoad is the resolve and load steps of an import while hooks are
// installed: { url, format, source }.
function hookLoad(specifier, parentURL, importAttributes) {
  const conditions = native.importConditions();
  // A module resolves a specifier once, however often it is imported.
  const key = JSON.stringify([parentURL, specifier, importAttributes]);
  let resolved = importsResolved.get(key);
  if (resolved === undefined) {
    resolved = resolveForImport(specifier, { conditions, importAttributes, parentURL });
    importsResolved.set(key, resolved);
  }
  const url = resolved.url;
  const attributes = resolved.importAttributes ?? importAttributes;
  if (native.moduleLoaded(url, attributes.type)) return { url, type: attributes.type };
  const context = { format: resolved.format, importAttributes: attributes };
  const loaded = onHooksThread()
    ? loadOnThisThread(url, context, parentURL)
    : runChain("load", url, { conditions, ...context }, (value, ctx) => {
      const { format, importAttributes } = ctx;
      return hooksThread
        ? hooksThread.call("load", [value, { format, importAttributes }])
        : defaultLoad(value, ctx);
    });
  const format = loaded.format ?? native.esmFormat(url);
  return { url, format, type: attributes.type, source: sourceText(loaded.source, format) };
}

// addAsyncHooks installs a hooks module on the hooks thread, starting the
// thread for the first one.
function addAsyncHooks(specifier, parentURL, data, transferList) {
  if (onHooksThread()) {
    registerOnThisThread(specifier, parentURL, data);
    return;
  }
  if (!hooksThread) {
    const thread = new HooksThread(importNow("noderati-internal:worker"));
    const requires = native.preloadRequires();
    if (requires.length > 0) thread.call("preload", [requires]);
    hooksThread = thread;
  }
  hooksThread.call("register", [specifier, parentURL, data], transferList);
  updateImportHooks();
}

// --experimental-loader
function addLoaders(specifiers) {
  const quoted = specifiers.map((s) => 'register(' + JSON.stringify(s) + ', pathToFileURL("./"));');
  process.emitWarning("` + "`--experimental-loader` may be removed in the future; instead use `register()`" + `:\n" +
    "--import 'data:text/javascript,import { register } from \"node:module\"; " +
    "import { pathToFileURL } from \"node:url\"; " + quoted.join(" ") + "'", "ExperimentalWarning");
  const base = pathToFileURL(process.cwd() + "/").href;
  for (const specifier of specifiers) addAsyncHooks(specifier, base);
}

export function registerHooks(options) {
  if (options == null || typeof options !== "object") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
      'The "options" argument must be of type object.' + received(options));
  }
  const { resolve, load } = options;
  if (resolve !== undefined && typeof resolve !== "function") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
      'The "options.resolve" property must be of type function.' + received(resolve));
  }
  if (load !== undefined && typeof load !== "function") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
      'The "options.load" property must be of type function.' + received(load));
  }
  const entry = { resolve, load };
  hooks.push(entry);
  updateImportHooks();
  return {
    deregister() {
      const index = hooks.indexOf(entry);
      if (index !== -1) hooks.splice(index, 1);
      updateImportHooks();
    },
  };
}

function runChain(kind, first, context, last) {
  const list = hooks.map((h) => h[kind]).filter((fn) => typeof fn === "function");
  function step(index) {
    return function next(value, ctx) {
      const merged = ctx === undefined ? context : Object.assign({}, context, ctx);
      if (index < 0) return last(value, merged);
      const result = list[index](value, merged, step(index - 1));
      if (result == null || typeof result !== "object") {
        throw nodeError(TypeError, "ERR_INVALID_RETURN_VALUE",
          "Expected an object to be returned from the \"" + kind + "\" hook but got " +
          (result === null ? "null" : typeof result) + ".");
      }
      return result;
    };
  }
  return step(list.length - 1)(first, undefined);
}

function urlToFilename(url) {
  return url.startsWith("file:") ? fileURLToPath(url) : url;
}

function loadWithHooks(request, parent, isMain, relResolveCacheIdentifier) {
  const from = parentPath(parent);
  const resolved = runChain("resolve", request, {
    conditions: ["require", "node", "node-addons"],
    importAttributes: {},
    parentURL: from ? pathToFileURL(from).href : undefined,
  }, (specifier, ctx) => {
    const filename = Module._resolveFilename(specifier, parent, isMain);
    if (native.isBuiltin(filename) && !isAbsolute(filename)) {
      return { url: filename.startsWith("node:") ? filename : "node:" + filename, format: "builtin" };
    }
    return { url: pathToFileURL(filename).href };
  });
  if (typeof resolved.url !== "string") throw badResolvedURL(resolved.url);
  const url = resolved.url;
  const loaded = runChain("load", url, {
    format: resolved.format,
    conditions: ["require", "node", "node-addons"],
    importAttributes: resolved.importAttributes || {},
  }, (target, ctx) => {
    if (target.startsWith("node:")) return { format: "builtin", source: null };
    const filename = urlToFilename(target);
    const source = native.readFile(filename);
    return { format: ctx.format || native.format(filename, source), source };
  });
  if (loaded.format === "builtin" || url.startsWith("node:")) {
    const id = url.startsWith("node:") ? url.slice(5) : url;
    if (!native.isBuiltin("node:" + id)) throw unknownBuiltin(url);
    return loadBuiltin(id);
  }
  const filename = urlToFilename(url);
  const cached = Module._cache[filename];
  if (cached !== undefined) return cachedExports(cached, parent);
  if (relResolveCacheIdentifier !== undefined) relativeResolveCache[relResolveCacheIdentifier] = filename;
  return loadNew(filename, parent, isMain, (module) => {
    module.filename = filename;
    module.paths = Module._nodeModulePaths(dirname(filename));
    const source = loaded.source == null ? native.readFile(filename) : String(loaded.source);
    const format = loaded.format || native.format(filename, source);
    if (format === "json") {
      setOwn(module, "exports", JSON.parse(stripBOM(source)));
    } else if (format === "module") {
      module.exports = requireESM(filename, parent, module);
    } else {
      module._compile(source, filename, "commonjs");
    }
    module.loaded = true;
  });
}

// register(specifier[, parentURL][, options]): install the possibly
// asynchronous hooks that the module at specifier exports.
let warnedRegister = false;
export function register(specifier, parentURL, options) {
  if (!warnedRegister) {
    warnedRegister = true;
    process.emitWarning("` + "`module.register()` is deprecated. Use `module.registerHooks()` instead." + `",
      "DeprecationWarning", "DEP0205");
  }
  if (parentURL != null && typeof parentURL === "object" && typeof parentURL.href !== "string") {
    options = parentURL;
    parentURL = options.parentURL;
  }
  addAsyncHooks(String(specifier), parentURL == null ? "data:" : String(parentURL),
    options?.data, options?.transferList);
}

export function createRequire(filename) {
  let filepath;
  if (filename != null && typeof filename === "object" && typeof filename.href === "string") {
    filepath = fileURLToPath(filename);
  } else if (typeof filename === "string" && filename.startsWith("file:")) {
    filepath = fileURLToPath(filename);
  } else if (typeof filename === "string" && isAbsolute(filename)) {
    filepath = filename;
  } else if (typeof filename === "string" && filename !== "" && !filename.includes("/")) {
    // Node rejects a relative path here; a bare module name (what
    // import.meta.url is for code run without a file) is taken as
    // relative to the working directory instead.
    filepath = pathResolve(filename);
  } else {
    throw nodeError(TypeError, "ERR_INVALID_ARG_VALUE",
      "The argument 'filename' must be a file URL object, file URL string, or absolute path string." +
      received(filename));
  }
  const trailingSlash = filepath.endsWith("/");
  const proxyPath = trailingSlash ? pathJoin(filepath, "noop.js") : filepath;
  const m = new Module(proxyPath);
  m.filename = proxyPath;
  m.paths = Module._nodeModulePaths(m.path);
  return makeRequireFunction(m);
}

export function _nodeModulePaths(from) {
  return Module._nodeModulePaths(from);
}

export function isBuiltin(moduleName) {
  return typeof moduleName === "string" && native.isBuiltin(moduleName);
}

export function runMain(main = process.argv[1]) {
  const filename = Module._findPath(pathResolve(main), null, true) || pathResolve(main);
  const format = native.format(filename, native.exists(filename) ? native.readFile(filename) : "");
  if (format === "module") {
    import(native.pathToFileHref(filename));
    return;
  }
  Module._load(filename, null, true);
}

export function wrap(script) {
  return Module.wrap(script);
}

// findPackageJSON(specifier[, base]): the package.json governing a
// specifier, resolved the way an import would resolve it.
export function findPackageJSON(specifier, base = "data:") {
  if (specifier != null && typeof specifier === "object" && typeof specifier.href === "string") {
    specifier = specifier.href;
  }
  if (typeof specifier !== "string") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
      'The "specifier" argument must be of type string or an instance of URL.' + received(specifier));
  }
  if (base != null && typeof base === "object" && typeof base.href === "string") base = base.href;
  let basePath = null;
  if (typeof base === "string" && base.startsWith("file:")) basePath = fileURLToPath(base);
  else if (typeof base === "string" && isAbsolute(base)) basePath = base;
  else if (base !== "data:") throw nodeError(TypeError, "ERR_INVALID_URL", "Invalid URL");
  const unsupported = () => nodeError(TypeError, "ERR_UNSUPPORTED_RESOLVE_REQUEST",
    'Failed to resolve module specifier "' + specifier + '" from "' + base +
    '": Invalid relative URL or base scheme is not hierarchical.');
  const importedFrom = basePath ? " imported from " + basePath : "";
  let target;
  if (specifier.startsWith("file:")) {
    target = fileURLToPath(specifier);
  } else if (isRelativeRequest(specifier)) {
    if (!basePath) throw unsupported();
    target = pathResolve(basePath.endsWith("/") ? basePath : dirname(basePath), specifier);
    if (specifier.endsWith("/")) target += "/";
  } else if (/^[a-zA-Z][a-zA-Z0-9+.-]*:/.test(specifier)) {
    throw nodeError(TypeError, "ERR_INVALID_URL_SCHEME", "The URL must be of scheme file");
  } else {
    if (!basePath) throw unsupported();
    const root = native.packageRoot(specifier, basePath.endsWith("/") ? pathJoin(basePath, "_") : basePath);
    if (!root) {
      throw nodeError(Error, "ERR_MODULE_NOT_FOUND",
        "Cannot find package '" + specifier + "'" + importedFrom);
    }
    return pathJoin(root, "package.json");
  }
  const isDir = target.endsWith("/");
  if (!isDir && !native.exists(target)) {
    throw nodeError(Error, "ERR_MODULE_NOT_FOUND",
      "Cannot find module '" + target + "'" + importedFrom);
  }
  return native.findPackageJSON(isDir ? target.slice(0, -1) || "/" : target, isDir);
}

// Source maps.
let sourceMapsSupport = { enabled: false, nodeModules: false, generatedCode: false };

export function getSourceMapsSupport() {
  const enabled = !!process.sourceMapsEnabled;
  return Object.assign(Object.create(null), {
    enabled,
    nodeModules: enabled && sourceMapsSupport.nodeModules,
    generatedCode: enabled && sourceMapsSupport.generatedCode,
  });
}

export function setSourceMapsSupport(enabled, options = {}) {
  if (typeof enabled !== "boolean") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
      'The "enabled" argument must be of type boolean.' + received(enabled));
  }
  sourceMapsSupport = {
    enabled,
    nodeModules: enabled && !!(options && options.nodeModules),
    generatedCode: enabled && !!(options && options.generatedCode),
  };
  if (typeof process.setSourceMapsEnabled === "function") process.setSourceMapsEnabled(enabled);
}

export function findSourceMap(path) {
  return undefined;
}

const base64Digits = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/";

function decodeMappings(mappings) {
  const entries = [];
  let generatedLine = 0, generatedColumn = 0, sourceIndex = 0;
  let originalLine = 0, originalColumn = 0, nameIndex = 0;
  let i = 0;
  const readVLQ = () => {
    let result = 0, shift = 0, digit;
    do {
      digit = base64Digits.indexOf(mappings.charAt(i++));
      if (digit < 0) throw new Error("Invalid source map VLQ");
      result += (digit & 31) << shift;
      shift += 5;
    } while (digit & 32);
    const negative = result & 1;
    result >>>= 1;
    return negative ? -result : result;
  };
  while (i < mappings.length) {
    const ch = mappings.charAt(i);
    if (ch === ";") { generatedLine++; generatedColumn = 0; i++; continue; }
    if (ch === ",") { i++; continue; }
    generatedColumn += readVLQ();
    const entry = [generatedLine, generatedColumn];
    const more = () => i < mappings.length && mappings.charAt(i) !== "," && mappings.charAt(i) !== ";";
    if (more()) {
      sourceIndex += readVLQ();
      originalLine += readVLQ();
      originalColumn += readVLQ();
      entry.push(sourceIndex, originalLine, originalColumn);
      if (more()) {
        nameIndex += readVLQ();
        entry.push(nameIndex);
      }
    }
    entries.push(entry);
  }
  return entries;
}

export class SourceMap {
  #payload;
  #lineLengths;
  #entries;
  constructor(payload, { lineLengths } = {}) {
    if (payload === null || typeof payload !== "object") {
      throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
        'The "payload" argument must be of type object.' + received(payload));
    }
    this.#payload = Object.assign({}, payload);
    this.#lineLengths = lineLengths;
    const sections = Array.isArray(payload.sections) ? payload.sections : null;
    this.#entries = [];
    if (sections) {
      for (const section of sections) {
        const offset = section.offset || { line: 0, column: 0 };
        const map = section.map || {};
        for (const e of decodeMappings(map.mappings || "")) {
          const copy = e.slice();
          if (copy[0] === 0) copy[1] += offset.column;
          copy[0] += offset.line;
          copy.map = map;
          this.#entries.push(copy);
        }
      }
    } else {
      for (const e of decodeMappings(payload.mappings || "")) {
        e.map = payload;
        this.#entries.push(e);
      }
    }
    this.#entries.sort((a, b) => a[0] - b[0] || a[1] - b[1]);
  }
  get payload() { return this.#payload; }
  get lineLengths() { return this.#lineLengths; }
  findEntry(lineOffset, columnOffset) {
    const entries = this.#entries;
    let lo = 0, hi = entries.length;
    while (lo < hi) {
      const mid = (lo + hi) >>> 1;
      const e = entries[mid];
      if (e[0] < lineOffset || (e[0] === lineOffset && e[1] <= columnOffset)) lo = mid + 1;
      else hi = mid;
    }
    const found = entries[lo - 1];
    if (!found || found.length < 5) return {};
    const map = found.map;
    const sourceRoot = map.sourceRoot || "";
    const src = (map.sources || [])[found[2]];
    return {
      generatedLine: found[0],
      generatedColumn: found[1],
      originalSource: src === undefined ? undefined : sourceRoot + src,
      originalLine: found[3],
      originalColumn: found[4],
      name: found.length > 5 ? (map.names || [])[found[5]] : undefined,
    };
  }
  findOrigin(lineNumber, columnNumber) {
    const entry = this.findEntry(lineNumber - 1, columnNumber - 1);
    if (entry.originalSource === undefined) return {};
    return {
      name: entry.name,
      fileName: entry.originalSource,
      lineNumber: entry.originalLine + 1 + (lineNumber - 1 - entry.generatedLine),
      columnNumber: entry.originalColumn + 1 + (columnNumber - 1 - entry.generatedColumn),
    };
  }
}

// The compile cache: noderati has no bytecode cache to persist, so these
// keep Node's shapes and bookkeeping without writing anything.
const compileCacheStatus = Object.freeze(Object.assign(Object.create(null),
  { FAILED: 0, ENABLED: 1, ALREADY_ENABLED: 2, DISABLED: 3 }));
export const constants = Object.freeze(Object.assign(Object.create(null), { compileCacheStatus }));
let compileCacheDir;

export function enableCompileCache(options) {
  let directory = typeof options === "string" ? options :
    (options && typeof options === "object" ? options.directory : undefined);
  if (compileCacheDir !== undefined) {
    return { status: compileCacheStatus.ALREADY_ENABLED, directory: compileCacheDir };
  }
  if (directory === undefined) directory = process.env.NODE_COMPILE_CACHE;
  if (directory === undefined) directory = pathJoin(native.tmpdir(), "node-compile-cache");
  compileCacheDir = pathResolve(directory);
  return { status: compileCacheStatus.ENABLED, directory: compileCacheDir };
}

export function flushCompileCache() {}

export function getCompileCacheDir() {
  return compileCacheDir;
}

export function syncBuiltinESMExports() {
  native.syncBuiltinESMExports();
}

let stripTypesWarned = false;

// Node formats the "Received" part of ERR_INVALID_ARG_VALUE with
// util.inspect.
function receivedValue(value) {
  let shown = inspect(value);
  if (shown.length > 128) shown = shown.slice(0, 128) + "...";
  return " Received " + shown;
}

// stripTypeScriptTypes(code[, { mode, sourceMap, sourceUrl }]): Node 26
// only has the 'strip' mode, which cannot produce a source map.
export function stripTypeScriptTypes(code, options = {}) {
  if (!stripTypesWarned) {
    stripTypesWarned = true;
    process.emitWarning("stripTypeScriptTypes is an experimental feature and might change at any time",
      "ExperimentalWarning");
  }
  validateString(code, "code");
  if (options === null || typeof options !== "object" || Array.isArray(options)) {
    throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
      'The "options" argument must be of type object.' + received(options));
  }
  const { mode = "strip", sourceMap = false, sourceUrl = "" } = options;
  if (mode !== "strip") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_VALUE",
      "The property 'options.mode' must be one of: 'strip'." + receivedValue(mode));
  }
  if (typeof sourceUrl !== "string") {
    throw nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
      'The "options.sourceUrl" property must be of type string.' + received(sourceUrl));
  }
  if (sourceMap !== false) {
    throw nodeError(TypeError, "ERR_INVALID_ARG_VALUE",
      "The property 'options.sourceMap' must be one of: false, undefined." + receivedValue(sourceMap));
  }
  let out = native.stripTypes(code);
  if (typeof out !== "string") {
    throw nodeError(SyntaxError, out[0], out[1]);
  }
  if (sourceUrl) out += "\n\n//# sourceURL=" + sourceUrl;
  return out;
}

Module.isBuiltin = isBuiltin;
Module.createRequire = createRequire;
Module.runMain = runMain;
Module.register = register;
Module.registerHooks = registerHooks;
Module.findPackageJSON = findPackageJSON;
Module.SourceMap = SourceMap;
Module.findSourceMap = findSourceMap;
Module.getSourceMapsSupport = getSourceMapsSupport;
Module.setSourceMapsSupport = setSourceMapsSupport;
Module.constants = constants;
Module.enableCompileCache = enableCompileCache;
Module.flushCompileCache = flushCompileCache;
Module.getCompileCacheDir = getCompileCacheDir;
Module.syncBuiltinESMExports = syncBuiltinESMExports;
Module.stripTypeScriptTypes = stripTypeScriptTypes;

Module._initPaths();

// Loader entry points for Go (cjs.go).
native.register({
  runMain(filename, source) {
    const module = new Module(filename, null);
    setMain(module);
    Module._cache[filename] = module;
    module.filename = filename;
    module.paths = Module._nodeModulePaths(dirname(filename));
    try {
      module._compile(source, filename, "commonjs");
    } catch (err) {
      delete Module._cache[filename];
      throw err;
    }
    module.loaded = true;
    return module.exports;
  },
  loadForESM(filename) {
    const cached = Module._cache[filename];
    if (cached !== undefined) return cached.exports;
    const source = native.hookSource(filename);
    return loadNew(filename, undefined, native.isMainFile(filename), (module) => {
      if (source !== undefined) {
        module.filename = filename;
        module.paths = Module._nodeModulePaths(isAbsolute(filename) ? dirname(filename) : process.cwd());
        module._compile(source, filename, "commonjs");
        module.loaded = true;
        return;
      }
      module[kForceCJS] = true;
      module.load(filename);
    });
  },
  hookLoad,
  hookResolve(specifier, parentURL) {
    const context = { conditions: native.importConditions(), importAttributes: {}, parentURL };
    try {
      return resolveForImport(specifier, context).url;
    } catch (err) {
      // import.meta.resolve does not mind that there is nothing there.
      if (typeof err?.url === "string" &&
          (err.code === "ERR_MODULE_NOT_FOUND" || err.code === "ERR_UNSUPPORTED_DIR_IMPORT")) return err.url;
      throw err;
    }
  },
  addLoaders,
  createRequire,
  preload: Module._preloadModules,
  // node -e / -p: the code runs as a script with require, module,
  // exports, __filename and __dirname as globals.
  prepareEval(name) {
    const cwd = process.cwd();
    const module = new Module(name);
    module.filename = pathJoin(cwd, name);
    module.paths = Module._nodeModulePaths(cwd);
    const require = makeRequireFunction(module);
    const define = (name, value) => Object.defineProperty(globalThis, name,
      { value, writable: true, configurable: true, enumerable: false });
    define("module", module);
    define("exports", module.exports);
    define("require", require);
    define("__filename", name);
    define("__dirname", ".");
    // Here crypto is the module, not the web's object.
    Object.defineProperty(globalThis, "crypto", {
      get: () => require("crypto"), set(v) { define("crypto", v); }, configurable: true, enumerable: true });
  },
});

export const builtinModules = Module.builtinModules;
export const _cache = Module._cache;
export const _pathCache = Module._pathCache;
export const _extensions = Module._extensions;
export const globalPaths = Module.globalPaths;
export const wrapper = Module.wrapper;
export const _load = Module._load;
export const _resolveFilename = Module._resolveFilename;
export const _resolveLookupPaths = Module._resolveLookupPaths;
export const _findPath = Module._findPath;
export const _initPaths = Module._initPaths;
export const _preloadModules = Module._preloadModules;

export default Module;
`

func declareModule() {
	registerJSShim("module", moduleShim)
}
