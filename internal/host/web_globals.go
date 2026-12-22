package host

import (
	"fmt"
	"os"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// webGlobalsShim holds the browser-compatible globals Node exposes that
// noderati builds in JS: navigator/Navigator (with a LockManager),
// Storage with sessionStorage and the --localstorage-file localStorage,
// QuotaExceededError, ErrorEvent, CloseEvent, BroadcastChannel and
// URLPattern. installWebGlobals defines them lazily on globalThis.
const webGlobalsShim = `import os from "node:os";
import fs from "node:fs";
import { URLPattern } from "noderati-internal:urlpattern";

function illegalConstructor(Ctor = TypeError) {
  const e = new Ctor("Illegal constructor");
  e.code = "ERR_ILLEGAL_CONSTRUCTOR";
  return e;
}
const kToken = Symbol("kToken");

// LockManager: in-process Web Locks (exclusive and shared modes).
class Lock {
  constructor(token, name, mode) {
    if (token !== kToken) throw illegalConstructor();
    this.name = name;
    this.mode = mode;
  }
}
class LockManager {
  constructor(token) {
    if (token !== kToken) throw illegalConstructor();
    this._held = [];
    this._pending = [];
  }
  _grantable(req) {
    const held = this._held.filter((h) => h.name === req.name);
    if (req.mode === "exclusive") return held.length === 0 && !this._pending.some((p) => p !== req && p.name === req.name && this._pending.indexOf(p) < this._pending.indexOf(req));
    return held.every((h) => h.mode === "shared") && !this._pending.some((p) => p.name === req.name && p.mode === "exclusive" && this._pending.indexOf(p) < this._pending.indexOf(req));
  }
  _pump() {
    for (const req of this._pending.slice()) {
      if (!this._grantable(req)) continue;
      this._pending.splice(this._pending.indexOf(req), 1);
      this._grant(req);
    }
  }
  _grant(req) {
    const lock = new Lock(kToken, req.name, req.mode);
    const entry = { name: req.name, mode: req.mode, lock };
    this._held.push(entry);
    let result;
    try {
      result = Promise.resolve(req.callback(lock));
    } catch (err) {
      result = Promise.reject(err);
    }
    result.then(req.resolve, req.reject).finally(() => {
      this._held.splice(this._held.indexOf(entry), 1);
      this._pump();
    });
  }
  request(name, options, callback) {
    if (typeof options === "function") {
      callback = options;
      options = {};
    }
    options = options || {};
    const mode = options.mode === "shared" ? "shared" : "exclusive";
    return new Promise((resolve, reject) => {
      const req = { name: String(name), mode, callback, resolve, reject };
      if (options.steal) {
        this._held = this._held.filter((h) => h.name !== req.name);
        this._grant(req);
        return;
      }
      this._pending.push(req);
      if (options.ifAvailable && !this._grantable(req)) {
        this._pending.splice(this._pending.indexOf(req), 1);
        Promise.resolve(callback(null)).then(resolve, reject);
        return;
      }
      this._pump();
    });
  }
  query() {
    const info = (x) => ({ name: x.name, mode: x.mode, clientId: String(process.pid) });
    return Promise.resolve({ held: this._held.map(info), pending: this._pending.map(info) });
  }
}

class Navigator {
  constructor(token) {
    if (token !== kToken) throw illegalConstructor();
  }
  get hardwareConcurrency() { return os.availableParallelism ? os.availableParallelism() : os.cpus().length; }
  get language() { return languageTag(); }
  get languages() { return [languageTag()]; }
  get platform() {
    switch (process.platform) {
      case "darwin": return "MacIntel";
      case "win32": return "Win32";
      case "linux": return process.arch === "x64" ? "Linux x86_64" : process.arch === "arm64" ? "Linux aarch64" : "Linux " + process.arch;
      default: return process.platform;
    }
  }
  get userAgent() { return "Node.js/" + process.version.slice(1).split(".")[0]; }
  get locks() {
    if (!this._locks) Object.defineProperty(this, "_locks", { value: new LockManager(kToken) });
    return this._locks;
  }
}
function languageTag() {
  try {
    return new Intl.DateTimeFormat().resolvedOptions().locale || "en-US";
  } catch {
    return "en-US";
  }
}
const navigator = new Navigator(kToken);

// Storage: string-keyed items; the instance is a Proxy so items also show
// up as properties, as on the web.
const kItems = Symbol("kItems");
const kPersist = Symbol("kPersist");
class Storage {
  constructor(token) {
    if (token !== kToken) throw illegalConstructor(Error);
  }
  get length() { return this[kItems].size; }
  key(index) {
    const keys = Array.from(this[kItems].keys());
    return index >= 0 && index < keys.length ? keys[index] : null;
  }
  getItem(key) {
    const v = this[kItems].get(String(key));
    return v === undefined ? null : v;
  }
  setItem(key, value) {
    this[kItems].set(String(key), String(value));
    this[kPersist]();
  }
  removeItem(key) {
    this[kItems].delete(String(key));
    this[kPersist]();
  }
  clear() {
    this[kItems].clear();
    this[kPersist]();
  }
}
function makeStorage(file) {
  const target = new Storage(kToken);
  const items = new Map();
  if (file) {
    try {
      const data = JSON.parse(fs.readFileSync(file, "utf8"));
      for (const k of Object.keys(data)) items.set(k, String(data[k]));
    } catch {}
  }
  // Configurable, so the proxy's ownKeys may leave them out: a proxy must
  // report every non-configurable own key of its target.
  Object.defineProperty(target, kItems, { value: items, configurable: true });
  Object.defineProperty(target, kPersist, {
    value: file ? () => fs.writeFileSync(file, JSON.stringify(Object.fromEntries(items))) : () => {},
    configurable: true,
  });
  const isItem = (prop) => typeof prop === "string" && !(prop in Storage.prototype);
  return new Proxy(target, {
    get(t, prop) {
      if (isItem(prop) && items.has(prop)) return items.get(prop);
      const v = Reflect.get(t, prop, t);
      return typeof v === "function" ? v.bind(t) : v;
    },
    set(t, prop, value) {
      if (isItem(prop)) {
        t.setItem(prop, value);
        return true;
      }
      return Reflect.set(t, prop, value, t);
    },
    has(t, prop) { return (isItem(prop) && items.has(prop)) || prop in t; },
    deleteProperty(t, prop) {
      if (isItem(prop) && items.has(prop)) t.removeItem(prop);
      return true;
    },
    ownKeys() { return Array.from(items.keys()); },
    getOwnPropertyDescriptor(t, prop) {
      if (isItem(prop) && items.has(prop)) return { value: items.get(prop), writable: true, enumerable: true, configurable: true };
      return undefined;
    },
    getPrototypeOf() { return Storage.prototype; },
  });
}
let session;
function sessionStorage() {
  if (!session) session = makeStorage(null);
  return session;
}
let local;
let localWarned = false;
function localStorageFile() {
  const argv = process.execArgv;
  for (let i = 0; i < argv.length; i++) {
    const a = argv[i];
    if (a.startsWith("--localstorage-file=")) return a.slice("--localstorage-file=".length);
    if (a === "--localstorage-file" && i + 1 < argv.length) return argv[i + 1];
  }
  return undefined;
}
function localStorage() {
  if (local) return local;
  const file = localStorageFile();
  if (!file) {
    if (!localWarned) {
      localWarned = true;
      process.emitWarning("localStorage is not available because --localstorage-file was not provided.", "ExperimentalWarning");
    }
    return undefined;
  }
  local = makeStorage(file);
  return local;
}

class QuotaExceededError extends DOMException {
  constructor(message = "", options = {}) {
    super(message, "QuotaExceededError");
    this._quota = options && options.quota !== undefined ? Number(options.quota) : null;
    this._requested = options && options.requested !== undefined ? Number(options.requested) : null;
    Object.defineProperty(this, "_quota", { enumerable: false });
    Object.defineProperty(this, "_requested", { enumerable: false });
  }
  get quota() { return this._quota; }
  get requested() { return this._requested; }
}

class ErrorEvent extends Event {
  constructor(type, init = {}) {
    super(type, init);
    init = init || {};
    this._init = {
      message: init.message === undefined ? "" : String(init.message),
      filename: init.filename === undefined ? "" : String(init.filename),
      lineno: init.lineno === undefined ? 0 : Number(init.lineno) >>> 0,
      colno: init.colno === undefined ? 0 : Number(init.colno) >>> 0,
      error: init.error,
    };
    Object.defineProperty(this, "_init", { enumerable: false });
  }
  get message() { return this._init.message; }
  get filename() { return this._init.filename; }
  get lineno() { return this._init.lineno; }
  get colno() { return this._init.colno; }
  get error() { return this._init.error; }
}

class CloseEvent extends Event {
  constructor(type, init = {}) {
    super(type, init);
    init = init || {};
    this._init = {
      wasClean: !!init.wasClean,
      code: init.code === undefined ? 0 : Number(init.code) & 0xffff,
      reason: init.reason === undefined ? "" : String(init.reason),
    };
    Object.defineProperty(this, "_init", { enumerable: false });
  }
  get wasClean() { return this._init.wasClean; }
  get code() { return this._init.code; }
  get reason() { return this._init.reason; }
}

// BroadcastChannel: delivers to every other open channel of the same name
// in this process.
const channels = new Map();
class BroadcastChannel extends EventTarget {
  constructor(name) {
    if (arguments.length === 0) {
      const e = new TypeError('The "name" argument must be specified');
      e.code = "ERR_MISSING_ARGS";
      throw e;
    }
    super();
    this._name = String(name);
    this._closed = false;
    this._onmessage = null;
    this._onmessageerror = null;
    this._refed = true;
    Object.defineProperty(this, "_name", { enumerable: false });
    let set = channels.get(this._name);
    if (!set) channels.set(this._name, (set = new Set()));
    set.add(this);
  }
  get name() { return this._name; }
  get onmessage() { return this._onmessage; }
  set onmessage(fn) {
    if (this._onmessage) this.removeEventListener("message", this._onmessage);
    this._onmessage = typeof fn === "function" ? fn : null;
    if (this._onmessage) this.addEventListener("message", this._onmessage);
  }
  get onmessageerror() { return this._onmessageerror; }
  set onmessageerror(fn) {
    if (this._onmessageerror) this.removeEventListener("messageerror", this._onmessageerror);
    this._onmessageerror = typeof fn === "function" ? fn : null;
    if (this._onmessageerror) this.addEventListener("messageerror", this._onmessageerror);
  }
  postMessage(message) {
    if (this._closed) {
      throw new DOMException("BroadcastChannel is closed.", "InvalidStateError");
    }
    const set = channels.get(this._name);
    for (const other of set) {
      if (other === this) continue;
      const data = structuredClone(message);
      const deliver = () => {
        if (other._closed) return;
        other.dispatchEvent(new MessageEvent("message", { data }));
      };
      if (other._refed) setTimeout(deliver, 0);
      else setTimeout(deliver, 0).unref();
    }
  }
  close() {
    if (this._closed) return;
    this._closed = true;
    const set = channels.get(this._name);
    if (set) {
      set.delete(this);
      if (set.size === 0) channels.delete(this._name);
    }
  }
  ref() { this._refed = true; return this; }
  unref() { this._refed = false; return this; }
}

export { navigator, Navigator, Storage, sessionStorage, localStorage, QuotaExceededError, ErrorEvent, CloseEvent,
  BroadcastChannel, URLPattern, LockManager, Lock };
`

// webGlobalNames are defined on globalThis as lazy accessors; the first
// access loads webGlobalsShim. Getter-backed ones stay getters (as in
// Node); the rest turn into ordinary non-enumerable data properties.
var webGlobalNames = []struct {
	name   string
	getter bool
}{
	{"navigator", true}, {"Navigator", false}, {"localStorage", true}, {"sessionStorage", true},
	{"Storage", false}, {"QuotaExceededError", false}, {"ErrorEvent", false}, {"CloseEvent", false},
	{"BroadcastChannel", false}, {"URLPattern", false},
}

func installWebGlobals(p *driver.Paserati) {
	global := p.GetVM().GlobalObject
	for _, g := range webGlobalNames {
		if _, exists := global.GetOwn(g.name); exists {
			continue
		}
		// --no-experimental-websocket removes WebSocket and CloseEvent,
		// as in Node.
		if g.name == "CloseEvent" && hasExecArg(p.GetVM(), "--no-experimental-websocket") {
			continue
		}
		defineLazyGlobal(p, "noderati-internal:webglobals", g.name, g.getter, g.getter && g.name != "navigator")
	}
}

// installWHATWGURL replaces the engine's URL/URLSearchParams globals with
// the spec-complete ones in whatwg_url.go. Engine globals live in indexed
// realm slots that bare identifiers compile to, so this has to happen
// eagerly rather than through a lazy accessor.
func installWHATWGURL(p *driver.Paserati) {
	vmInst := p.GetVM()
	// Host shims are plain JS; New's caller picks the type-check mode for
	// user code afterwards (a fresh session starts with checking on).
	p.SetSkipTypeCheck(true)
	ns, err := loaderFor(p).importNamespace("noderati-internal:whatwg-url")
	p.SetSkipTypeCheck(false)
	if err != nil {
		fmt.Fprintf(os.Stderr, "noderati: URL global: %v\n", err)
		return
	}
	realm := vmInst.CurrentRealm()
	t, f := true, false
	for _, name := range []string{"URL", "URLSearchParams"} {
		v, err := vmInst.GetProperty(ns, name)
		if err != nil || !v.IsCallable() {
			continue
		}
		realm.SetGlobal(name, v)
		vmInst.GlobalObject.DeleteOwn(name)
		vmInst.GlobalObject.DefineOwnProperty(name, v, &t, &f, &t)
	}
}

// defineLazyGlobal defines globalThis[name] as an accessor that loads the
// export of the same name from shim on first use. A getter global stays
// an accessor (call: the export is a function returning the value);
// otherwise the first read replaces it with a non-enumerable data
// property. Assignment always replaces it with a data property.
func defineLazyGlobal(p *driver.Paserati, shim, name string, isGetter, call bool) {
	vmInst := p.GetVM()
	global := vmInst.GlobalObject
	t, f := true, false
	load := func() (vm.Value, error) {
		ns, err := loaderFor(p).importNamespace(shim)
		if err != nil {
			return vm.Undefined, err
		}
		v, err := vmInst.GetProperty(ns, name)
		if err != nil {
			return vm.Undefined, err
		}
		if call && v.IsCallable() {
			return vmInst.Call(v, vm.Undefined, nil)
		}
		return v, nil
	}
	redefine := func(v vm.Value) {
		global.DeleteOwn(name)
		global.DefineOwnProperty(name, v, &t, &f, &t)
	}
	getter := vm.NewNativeFunction(0, false, "get "+name, func(args []vm.Value) (vm.Value, error) {
		v, err := load()
		if err != nil {
			return vm.Undefined, err
		}
		if !isGetter {
			redefine(v)
		}
		return v, nil
	})
	setter := vm.NewNativeFunction(1, false, "set "+name, func(args []vm.Value) (vm.Value, error) {
		redefine(argAt(args, 0))
		return vm.Undefined, nil
	})
	enumerable := isGetter && name != "localStorage"
	global.DefineAccessorProperty(name, getter, true, setter, true, &enumerable, &t)
}

func declareWebGlobals() {
	registerJSShim("noderati-internal:webglobals", webGlobalsShim)
}
