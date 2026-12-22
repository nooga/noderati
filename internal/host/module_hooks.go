package host

import (
	"fmt"
	"slices"
	"strings"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/modules"
	"github.com/nooga/paserati/pkg/vm"
)

// module_hooks.go lets module customization hooks take part in import.
//
// While any hook is installed, HookResolver comes before every other
// resolver and asks the JS side (hookLoad in the node:module shim) where a
// specifier leads and what is there, instead of the ESMResolver's own
// resolve and load steps, which become the last link of the hook chains.
//
// module.registerHooks() hooks run on the calling thread. The ones from
// module.register() and --experimental-loader may be asynchronous, and an
// import has to be resolved before the importing module can be compiled, so
// they run on a thread of their own, as in Node, with the importing thread
// waiting for each answer.

func init() { registerJSShim(moduleHooksSpec, moduleHooksShim) }

const moduleHooksSpec = "noderati-internal:hooks"

// hookedSource is what a load hook returned for a module.
type hookedSource struct {
	format string
	text   string
}

func (l *cjsLoader) hooked() bool { return l.importHooks }

// HookResolver resolves imports through the hooks.
type HookResolver struct {
	l *cjsLoader
}

func NewHookResolver(p *driver.Paserati) *HookResolver { return &HookResolver{l: loaderFor(p)} }

func (r *HookResolver) Name() string         { return "NodeHooks" }
func (r *HookResolver) Priority() int        { return -1000 }
func (r *HookResolver) ConcurrentSafe() bool { return true }
func (r *HookResolver) CanResolve(specifier string) bool {
	return r.l.hooked() || isBuiltinSpecifier(specifier)
}

var errNotHooked = fmt.Errorf("not subject to hooks")

func (r *HookResolver) Resolve(specifier, fromPath string) (*modules.ResolvedModule, error) {
	return r.ResolveImport(modules.ImportRequest{Specifier: specifier, Referrer: fromPath})
}

// ResolveImport returns errNotHooked for what the hooks do not apply to; the
// engine then goes on to the next resolver.
func (r *HookResolver) ResolveImport(req modules.ImportRequest) (*modules.ResolvedModule, error) {
	l, specifier := r.l, req.Specifier
	if l.loadingNative || strings.HasPrefix(req.Referrer, "noderati-") || strings.HasPrefix(specifier, "noderati-") {
		return nil, errNotHooked
	}
	if req.Referrer == "." && isBuiltinSpecifier(specifier) {
		// Before running code that has no file, the engine loads the
		// native modules it imports; the import itself comes later.
		return nil, errNotHooked
	}
	if !l.hooked() {
		// Only here to note that the builtin is loaded, and to check what
		// the engine's resolver for native modules does not.
		url := "node:" + strings.TrimPrefix(specifier, "node:")
		if err := checkAttributes(url, "builtin", req.Attributes); err != nil {
			return nil, l.refuse(req, err)
		}
		l.rememberModule(url, "", &esmModule{key: "noderati-builtin:" + url})
		return nil, errNotHooked
	}
	mod, err := l.loadHooked(req)
	if err == errNotHooked {
		return nil, err
	}
	return l.resolved(r, req, mod, err)
}

// loadedKey is what a module is remembered by: JSON imported as such is not
// the module that the same URL is without the attribute.
func loadedKey(url, typ string) string {
	if typ != "" {
		url += "\x00" + typ
	}
	return url
}

// rememberModule notes that the module at url is loaded: it is not loaded
// again, so no load hook sees it.
func (l *cjsLoader) rememberModule(url, typ string, mod *esmModule) {
	if l.loaded == nil {
		l.loaded = map[string]*esmModule{}
	}
	l.loaded[loadedKey(url, typ)] = mod
}

func (l *cjsLoader) loadHooked(req modules.ImportRequest) (*esmModule, error) {
	specifier, fromPath := req.Specifier, req.Referrer
	vmInst := l.p.GetVM()
	parent := vm.Undefined // the entry point has none
	if fromPath != "" && fromPath != "." {
		parent = vm.NewString(moduleURL(fromPath))
	}
	attributes := vm.NewObject(vm.Null).AsPlainObject()
	for name, value := range req.Attributes {
		attributes.SetOwn(name, vm.NewString(value))
	}
	previous := l.fromTypeScript
	l.fromTypeScript = tsImporter(moduleURL(fromPath))
	result, err := l.callInternal("hookLoad", vm.NewString(specifier), parent, vm.NewValueFromPlainObject(attributes))
	l.fromTypeScript = previous
	if err != nil {
		return nil, err
	}
	get := func(name string) string {
		if v, err := vmInst.GetProperty(result, name); err == nil && v.IsString() {
			return v.ToString()
		}
		return ""
	}
	url, format := get("url"), get("format")
	known := l.loaded[loadedKey(url, get("type"))]
	if format == "builtin" || known != nil && strings.HasPrefix(known.key, "noderati-builtin:") {
		if name := strings.TrimPrefix(specifier, "node:"); url == "node:"+name {
			l.rememberModule(url, "", &esmModule{key: "noderati-builtin:" + url})
			return nil, errNotHooked
		}
		return l.loadURL(url, req)
	}
	if known != nil {
		return known, nil
	}
	source := get("source")
	if format == "commonjs" {
		if v, err := vmInst.GetProperty(result, "source"); err == nil && !v.IsString() {
			// The file itself, read the way require() reads it.
			_, source, err = l.readURL(url)
			if err != nil {
				return nil, err
			}
		} else {
			if l.hookSources == nil {
				l.hookSources = map[string]hookedSource{}
			}
			l.hookSources[cjsFilename(url)] = hookedSource{format, source}
		}
	}
	l.evalSources[moduleKey(url)] = source
	mod, err := l.moduleFrom(url, format, source)
	if err == nil {
		l.rememberModule(url, get("type"), mod)
	}
	return mod, err
}

// cjsFilename is the filename a CommonJS module has: its path, or for one
// that a hook made up, its URL.
func cjsFilename(url string) string {
	if path := modulePathOf(url); path != "" {
		return path
	}
	return url
}

// declareHookNatives adds the default resolve and load steps to
// noderati-internal-cjs.
func declareHookNatives(m *driver.ModuleBuilder, l *cjsLoader) {
	vmInst := l.p.GetVM()
	str := func(args []vm.Value, i int) string {
		if v := argAt(args, i); v.IsString() {
			return v.ToString()
		}
		return ""
	}
	fn := func(name string, arity int, f func(args []vm.Value) (vm.Value, error)) {
		m.Const(name, vm.NewNativeFunction(arity, false, name, f))
	}
	fn("setImportHooks", 1, func(args []vm.Value) (vm.Value, error) {
		l.importHooks = argAt(args, 0).IsTruthy()
		return vm.Undefined, nil
	})
	fn("moduleLoaded", 2, func(args []vm.Value) (vm.Value, error) {
		return vm.BooleanValue(l.loaded[loadedKey(str(args, 0), str(args, 1))] != nil), nil
	})
	fn("importConditions", 0, func([]vm.Value) (vm.Value, error) {
		return stringArray(l.conditionNames(true)), nil
	})
	// esmResolve(specifier, parentURL, conditions) -> url
	fn("esmResolve", 3, func(args []vm.Value) (vm.Value, error) {
		parent := str(args, 1)
		base := importerName(parent)
		if parent == "" {
			parent = moduleURL("")
		}
		if names := stringItems(argAt(args, 2)); names != nil {
			previous := l.hookConditions
			l.hookConditions = names
			defer func() { l.hookConditions = previous }()
		}
		url, err := l.resolveESMURL(str(args, 0), parent, base)
		if err != nil {
			return vm.Undefined, jsModuleError(vmInst, l.addCommonJSHint(err, str(args, 0), parent))
		}
		return vm.NewString(url), nil
	})
	// esmFormat(url) -> format, undefined when it cannot be told
	fn("esmFormat", 1, func(args []vm.Value) (vm.Value, error) {
		url := str(args, 0)
		switch {
		case strings.HasPrefix(url, "node:"):
			return vm.NewString("builtin"), nil
		case strings.HasPrefix(url, "data:"):
			if format, _, err := readDataURL(url); err == nil {
				return vm.NewString(format), nil
			}
		case strings.HasPrefix(url, "file:"):
			if format, err := l.fileFormat(modulePathOf(url)); err == nil {
				return vm.NewString(format), nil
			}
		}
		return vm.Undefined, nil
	})
	// esmLoad(url, format, [name, value, ...]) -> [format, source]; a given
	// format is taken as it is, and a builtin or CommonJS module has no
	// source. The last argument is the import attributes.
	fn("esmLoad", 3, func(args []vm.Value) (vm.Value, error) {
		url, want := str(args, 0), str(args, 1)
		attributes := map[string]string{}
		for pairs := stringItems(argAt(args, 2)); len(pairs) > 1; pairs = pairs[2:] {
			attributes[pairs[0]] = pairs[1]
		}
		if strings.HasPrefix(url, "node:") {
			if err := checkAttributes(url, "builtin", attributes); err != nil {
				return vm.Undefined, jsModuleError(vmInst, err)
			}
			return vm.NewArrayWithArgs([]vm.Value{vm.NewString("builtin"), vm.Null}), nil
		}
		if err := checkURLScheme(url); err != nil {
			return vm.Undefined, jsModuleError(vmInst, err)
		}
		format, source, err := l.readURL(url)
		if me, ok := err.(*moduleError); ok && want != "" && me.code == "ERR_UNKNOWN_FILE_EXTENSION" {
			format = want
			source, err = readModuleFile(modulePathOf(url))
		}
		if err != nil {
			return vm.Undefined, jsModuleError(vmInst, err)
		}
		if want != "" {
			format = want
		}
		if err := checkAttributes(url, format, attributes); err != nil && !(l.fromTypeScript && format == "json" && len(attributes) == 0) {
			return vm.Undefined, jsModuleError(vmInst, err)
		}
		if format == "commonjs" {
			return vm.NewArrayWithArgs([]vm.Value{vm.NewString(format), vm.Undefined}), nil
		}
		return vm.NewArrayWithArgs([]vm.Value{vm.NewString(format), wrapBuffer(vmInst, []byte(source))}), nil
	})
	// hookSource(filename) -> the CommonJS source a load hook gave
	fn("hookSource", 1, func(args []vm.Value) (vm.Value, error) {
		if s, ok := l.hookSources[str(args, 0)]; ok {
			return vm.NewString(s.text), nil
		}
		return vm.Undefined, nil
	})
	fn("internals", 0, func([]vm.Value) (vm.Value, error) { return l.jsInternals() })
	fn("preloadRequires", 0, func([]vm.Value) (vm.Value, error) { return stringArray(l.requires), nil })
	fn("isMainFile", 1, func(args []vm.Value) (vm.Value, error) {
		return vm.BooleanValue(l.mainURL != "" && cjsFilename(l.mainURL) == str(args, 0)), nil
	})
	// drainMicrotasks runs ticks and microtasks, reporting whether any ran.
	fn("drainMicrotasks", 0, func([]vm.Value) (vm.Value, error) {
		rt := vmInst.GetAsyncRuntime()
		return vm.BooleanValue(slices.Contains([]bool{rt.RunNextTicks(), rt.RunUntilIdle()}, true)), nil
	})
}

const moduleHooksShim = `import * as native from "noderati-internal-cjs";

function nodeError(Ctor, code, message) {
  const err = new Ctor(message);
  err.stack = err.stack.replace(err.name, err.name + " [" + code + "]");
  err.code = code;
  return err;
}

function got(value) {
  if (value == null) return "got " + value;
  if (typeof value === "function") return "got function " + value.name;
  if (typeof value === "object") {
    const name = value.constructor && value.constructor.name;
    return name ? "got an instance of " + name : "got " + String(value);
  }
  return "got type " + typeof value + " (" + (typeof value === "string" ? "'" + value + "'" : String(value)) + ")";
}

function badArgument(what, expected, value) {
  return nodeError(TypeError, "ERR_INVALID_ARG_TYPE",
    "The \"" + what + "\" argument must be of type " + expected + ". " + got(value).replace("got", "Received"));
}

function badProperty(expected, name, hook, value) {
  return nodeError(TypeError, "ERR_INVALID_RETURN_PROPERTY_VALUE",
    "Expected " + expected + " to be returned for the \"" + name + "\" from the \"" + hook + "\" hook but " +
    got(value) + ".");
}

function isURL(value) {
  try {
    new URL(value);
    return true;
  } catch {
    return false;
  }
}

function checkResolved(result, hook) {
  const { url, format, importAttributes } = result;
  if (typeof url !== "string" || !isURL(url)) throw badProperty("a URL string", "url", hook, url);
  if (importAttributes != null && typeof importAttributes !== "object") {
    throw badProperty("an object", "importAttributes", hook, importAttributes);
  }
  if (format != null && format !== "" && typeof format !== "string") {
    throw badProperty("a string", "format", hook, format);
  }
}

function checkLoaded(result, hook) {
  const { format, source } = result;
  if (format != null && typeof format !== "string") throw badProperty("a string", "format", hook, format);
  if (source != null && typeof source !== "string" && !ArrayBuffer.isView(source) &&
      !(source instanceof ArrayBuffer) && !(source instanceof SharedArrayBuffer)) {
    throw badProperty("a string, an ArrayBuffer, or a TypedArray", "source", hook, source);
  }
}

// The two chains differ in what is passed along and how it is checked.
const kinds = {
  resolve: {
    next: "nextResolve",
    subject: "specifier",
    last: "node:internal/modules/esm/resolve",
    checkSubject(value, name) {
      if (typeof value !== "string") throw badArgument(name, "string", value);
    },
    check: checkResolved,
  },
  load: {
    next: "nextLoad",
    subject: "url",
    last: "node:internal/modules/esm/load",
    checkSubject(value, name) {
      if (typeof value !== "string") throw badArgument(name, "string", value);
      if (!isURL(value)) {
        throw nodeError(TypeError, "ERR_INVALID_ARG_VALUE",
          "The argument '" + name + "' should be a URL string. Received '" + value + "'");
      }
    },
    check: checkLoaded,
  },
};

// runAsyncChain runs hooks, last registered first, on value. Each gets the
// next one to call, down to the default step.
async function runAsyncChain(kindName, hooks, value, context, defaultStep) {
  const kind = kinds[kindName];
  const links = [{ fn: defaultStep, url: kind.last }];
  for (const h of hooks) if (h[kindName]) links.push({ fn: h[kindName], url: h.url });
  let invoked; // the hook called most recently, which errors point at
  let complete = false;
  let shortCircuited = false;
  function link(index) {
    const { fn, url } = links[index];
    const id = url + " '" + kindName + "'";
    const step = async (subject, given) => {
      kind.checkSubject(subject, id + " hook's " + kind.next + "() " + kind.subject);
      invoked = id;
      if (given != null && (typeof given !== "object" || Array.isArray(given))) {
        throw badArgument(id + " hook's " + kind.next + "() context", "object", given);
      }
      const merged = { ...context, ...given };
      if (index === 0) complete = true;
      const result = await (index === 0 ? fn(subject, merged) : fn(subject, merged, link(index - 1)));
      if (result === null || typeof result !== "object") {
        throw nodeError(TypeError, "ERR_INVALID_RETURN_VALUE",
          "Expected an object to be returned from the \"" + id + " hook's " + kind.next + "()\" function but " +
          got(result) + ".");
      }
      if (result.shortCircuit) shortCircuited = true;
      return result;
    };
    // Hooks may ask for the name or show the function.
    return kindName === "resolve"
      ? async function nextResolve(specifier, given) { return step(specifier, given); }
      : async function nextLoad(url, given) { return step(url, given); };
  }
  const result = await link(links.length - 1)(value, context);
  if (!complete && !shortCircuited) {
    throw nodeError(Error, "ERR_LOADER_CHAIN_INCOMPLETE",
      "\"" + invoked + "\" did not call the next hook in its chain and did not explicitly signal a short circuit. " +
      "If this is intentional, include ` + "`shortCircuit: true`" + ` in the hook's return.");
  }
  kind.check(result, invoked);
  return result;
}

export function defaultResolve(specifier, context) {
  const url = native.esmResolve(specifier, context.parentURL, context.conditions);
  return { __proto__: null, url, format: native.esmFormat(url) };
}

export function defaultLoad(url, context) {
  const [format, source] = native.esmLoad(url, context.format, Object.entries(context.importAttributes ?? {}).flat());
  return { __proto__: null, format, responseURL: url, source };
}

// sourceText is what a load hook returned as source, as a string. Only a
// CommonJS module or a builtin can do without one.
export function sourceText(source, format) {
  if (source == null && format !== "commonjs" && format !== "builtin") {
    throw badProperty("a string, an ArrayBuffer, or a TypedArray", "source", "load", source);
  }
  if (source == null || typeof source === "string") return source;
  return ArrayBuffer.isView(source)
    ? Buffer.from(source.buffer, source.byteOffset, source.byteLength).toString()
    : Buffer.from(source).toString();
}

// --- the hooks thread ---

// Errors cross threads by value; an Error keeps its class, stack and own
// properties, which a structured clone would drop.
function packError(err) {
  if (!(err instanceof Error)) return { thrown: err };
  const props = {};
  for (const key of Object.keys(err)) {
    try {
      props[key] = structuredClone(err[key]);
    } catch {}
  }
  return { name: err.constructor.name, message: err.message, stack: err.stack, props };
}

function unpackError(packed) {
  if ("thrown" in packed) return packed.thrown;
  const Ctor = typeof globalThis[packed.name] === "function" ? globalThis[packed.name] : Error;
  const err = new Ctor(packed.message);
  Object.defineProperty(err, "stack", { value: packed.stack, writable: true, configurable: true });
  return Object.assign(err, packed.props);
}

// HooksThread is the importing thread's side.
export class HooksThread {
  // threads is noderati-internal:worker, which only this needs.
  constructor(threads) {
    this.threads = threads;
    this.worker = threads.startHooksThread();
  }
  call(op, args, transferList) {
    this.worker.postMessage({ op, args }, transferList);
    const [kind, value] = this.threads.receiveSync(this.worker);
    if (kind === "error") throw value;
    // The thread ended instead of answering: a hook called process.exit(),
    // or awaits something that will never come.
    if (kind === "exit") process.reallyExit(value);
    if (value.error) throw unpackError(value.error);
    return value.result;
  }
}

// Everything below runs on the hooks thread.

// Shared memory cannot be posted to another thread here.
function copyShared(source) {
  return source instanceof SharedArrayBuffer ? new Uint8Array(source).slice() : source;
}

const registered = [];
// How many of the registered hooks apply to what a module imports: a hooks
// module, and whatever it loads, is subject to those registered before it.
const limits = new Map();

function hooksFor(parentURL) {
  const limit = limits.get(parentURL);
  return limit === undefined ? registered : registered.slice(0, limit);
}

async function registerHere(specifier, parentURL, data) {
  const context = { conditions: native.importConditions(), importAttributes: {}, parentURL };
  const { url } = await runAsyncChain("resolve", registered, specifier, context, defaultResolve);
  if (!limits.has(url)) limits.set(url, registered.length);
  const { initialize, resolve, load } = await import(url);
  if (initialize) await initialize(data);
  registered.push({ url, resolve, load });
  native.setImportHooks(true);
}

const operations = {
  preload(requests) { native.internals().preload(requests); },
  register: registerHere,
  resolve(specifier, context) {
    return runAsyncChain("resolve", registered, specifier, context, defaultResolve);
  },
  load(url, context) {
    return runAsyncChain("load", registered, url, context, defaultLoad);
  },
};

export function serve() {
  const { parentPort } = process.getBuiltinModule("worker_threads");
  parentPort.on("message", async ({ op, args }) => {
    // With nothing else to do the thread ends here if the hook never
    // settles, and Node's status for that is 13.
    parentPort.unref();
    process.exitCode = 13;
    let reply;
    try {
      const result = await operations[op](...args);
      if (result && op !== "register") {
        const { url, format, source, importAttributes, responseURL, shortCircuit } = result;
        reply = op === "resolve"
          ? { result: { url, format, importAttributes, shortCircuit } }
          : { result: { format, source: copyShared(source), responseURL, shortCircuit } };
      } else {
        reply = { result: undefined };
      }
    } catch (err) {
      reply = { error: packError(err) };
    }
    process.exitCode = undefined;
    parentPort.ref();
    parentPort.postMessage(reply);
  });
  serving = true;
}

let serving = false;
export function onHooksThread() { return serving; }

// settle waits for a promise that needs no more than microtasks.
function settle(promise) {
  promise.catch(() => {});
  for (;;) {
    const [state, value] = native.promiseState(promise);
    if (state === "fulfilled") return value;
    if (state === "rejected") throw value;
    if (!native.drainMicrotasks()) {
      throw nodeError(Error, "ERR_INTERNAL_ASSERTION",
        "A module imported by a hooks module needs hooks that wait for I/O, which noderati does not support");
    }
  }
}

export function registerOnThisThread(specifier, parentURL, data) {
  settle(registerHere(specifier, parentURL, data));
}

export function resolveOnThisThread(specifier, context) {
  return settle(runAsyncChain("resolve", hooksFor(context.parentURL), specifier, context, defaultResolve));
}

export function loadOnThisThread(url, context, parentURL) {
  const hooks = hooksFor(parentURL);
  if (hooks !== registered && !limits.has(url)) limits.set(url, hooks.length);
  return settle(runAsyncChain("load", hooks, url, context, defaultLoad));
}
`
