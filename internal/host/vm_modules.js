// The module classes of node:vm. The engine links and evaluates the modules
// (vm_module.go); here are their states and what they are linked to.
import * as native from "noderati-internal-vm";
import { promiseState } from "noderati-internal-cjs";
import { types } from "node:util";
import { codes } from "noderati-internal:errors";
import {
  validateArray, validateBoolean, validateFunction, validateInt32, validateObject, validateString, validateUint32,
} from "noderati-internal:validators";

const {
  ERR_INVALID_ARG_TYPE, ERR_INVALID_ARG_VALUE, ERR_INVALID_THIS, ERR_MODULE_LINK_MISMATCH, ERR_VM_MODULE_ALREADY_LINKED,
  ERR_VM_MODULE_CACHED_DATA_REJECTED, ERR_VM_MODULE_CANNOT_CREATE_CACHED_DATA, ERR_VM_MODULE_DIFFERENT_CONTEXT,
  ERR_VM_MODULE_LINK_FAILURE, ERR_VM_MODULE_NOT_MODULE, ERR_VM_MODULE_STATUS,
} = codes;

const inspectCustom = Symbol.for("nodejs.util.inspect.custom");

// What the classes know about each module:
//   number, key           the module's names in the engine
//   status, error
//   context, identifier
//   parsed                a source text module's parts (parseModule)
//   links                 the modules its requests stand for, once linked
//   exportNames, values, setters, evaluateCallback: of a synthetic module
//   namespace, preview    see namespaceOf
//   promise               of its evaluation
const states = new WeakMap();
let moduleCount = 0;

export const isModule = (value) => states.has(value);

function stateOf(module, className = "Module") {
  const state = states.get(module);
  if (state === undefined) throw new ERR_INVALID_THIS(className);
  return state;
}

function sourceStateOf(module) {
  const state = stateOf(module, "SourceTextModule");
  if (state.parsed === undefined) throw new ERR_INVALID_THIS("SourceTextModule");
  return state;
}

// Unnamed modules are numbered by context.
const mainContext = {};
const unnamedCounts = new WeakMap();

function nextIdentifier(context = mainContext) {
  const count = unnamedCounts.get(context) ?? 0;
  unnamedCounts.set(context, count + 1);
  return `vm:module(${count})`;
}

function checkCommon(options) {
  validateObject(options, "options");
  const { context, identifier } = options;
  if (identifier !== undefined) validateString(identifier, "options.identifier");
  if (context !== undefined && (context === null || typeof context !== "object" || !native.isContext(context))) {
    throw new ERR_INVALID_ARG_TYPE("options.context", "vm.Context", context);
  }
  return { context, identifier: identifier ?? nextIdentifier(context) };
}

// graphOf is module's state and those of all it is linked to, dependencies
// first.
function graphOf(state, seen = new Set()) {
  if (!seen.has(state)) {
    seen.add(state);
    for (const linked of state.links ?? []) graphOf(linked, seen);
  }
  return seen;
}

function exportNamesOf(state, seen = new Set()) {
  if (state.exportNames !== undefined) return new Set(state.exportNames);
  if (seen.has(state)) return new Set();
  seen.add(state);
  const names = new Set(state.parsed.exports);
  for (const index of state.parsed.stars) {
    for (const name of exportNamesOf(state.links[index], seen)) {
      if (name !== "default") names.add(name);
    }
  }
  return names;
}

// namespaceOf is the engine's namespace object once the module has been
// evaluated. The engine has none before that, so until then it is a proxy that
// has the right names, and passes everything on as soon as it can.
function namespaceOf(state) {
  if (state.namespace !== undefined) return state.namespace;
  if (state.preview !== undefined) return state.preview;
  const target = Object.create(null, { [Symbol.toStringTag]: { value: "Module" } });
  for (const name of [...exportNamesOf(state)].sort()) {
    Object.defineProperty(target, name, { value: undefined, writable: true, enumerable: true });
  }
  Object.preventExtensions(target);
  const get = (name) => {
    if (state.namespace !== undefined) return state.namespace[name];
    if (typeof name === "symbol" || !Object.hasOwn(target, name)) return target[name];
    if (state.values !== undefined) return state.values.get(name);
    throw new ReferenceError(`${name} is not defined`);
  };
  state.preview = new Proxy(target, {
    get: (_, name) => get(name),
    getOwnPropertyDescriptor(_, name) {
      const descriptor = Reflect.getOwnPropertyDescriptor(target, name);
      return descriptor && typeof name !== "symbol" ? { ...descriptor, value: get(name) } : descriptor;
    },
    set: () => false,
    defineProperty: () => false,
  });
  return state.preview;
}

function failed(state, error) {
  state.status = "errored";
  state.error = error;
}

// define tells the engine about a module. With guarded, its code can be
// stopped.
function define(state, guarded) {
  if (state.parsed === undefined) {
    native.defineSynthetic(state.key, state.identifier, state.exportNames, (setters) => {
      state.setters = new Map(state.exportNames.map((name, i) => [name, setters[i]]));
      for (const [name, set] of state.setters) set(state.values.get(name));
      state.status = "evaluating";
      const { module, evaluateCallback } = state;
      // The engine keeps this function: let it not keep the module alive.
      state.module = state.evaluateCallback = undefined;
      Reflect.apply(evaluateCallback, module, []);
      state.status = "evaluated";
    });
  } else {
    native.defineModule(state.parsed.handle, state.key, state.links.map((linked) => linked.key), guarded, state.importer,
      state.initializeMeta);
  }
}

// instantiate links the engine's modules for all of state's graph.
function instantiate(state) {
  const graph = [...graphOf(state)];
  for (const each of graph) {
    if (each.links === undefined) {
      const [request] = each.parsed.requests;
      if (request === undefined && each !== state) {
        each.links = [];
        continue;
      }
      throw new ERR_VM_MODULE_LINK_FAILURE(request === undefined
        ? `module '${each.identifier}' is not linked`
        : `request for '${request.specifier}' can not be resolved on module '${each.identifier}' that is not linked`);
    }
  }
  const fresh = graph.filter((each) => !each.loaded);
  for (const each of fresh) define(each, false);
  try {
    native.loadModules(fresh.map((each) => each.key));
  } catch (error) {
    failed(state, error);
    throw error;
  }
  for (const each of fresh) {
    each.loaded = true;
    if (each.status === "unlinked" || each.status === "linking") each.status = "linked";
  }
}

// setLinks checks and sets what the requests of a source text module stand for.
function setLinks(state, modules) {
  const { requests } = state.parsed;
  if (modules.length !== requests.length) {
    throw new ERR_MODULE_LINK_MISMATCH(`Expected ${requests.length} modules, got ${modules.length}`);
  }
  const links = modules.map(stateOf);
  const seen = new Map();
  requests.forEach(({ specifier, attributes }, i) => {
    const key = JSON.stringify([specifier, attributes]);
    if (seen.has(key) && seen.get(key) !== links[i]) {
      throw new ERR_MODULE_LINK_MISMATCH(`Module request '${specifier}' at index ${i} must be linked to the same module as before`);
    }
    seen.set(key, links[i]);
  });
  state.links = links;
}

function checkLinked(state, module, specifier) {
  if (!isModule(module)) throw new ERR_VM_MODULE_NOT_MODULE();
  const linked = states.get(module);
  if (linked.context !== state.context) throw new ERR_VM_MODULE_DIFFERENT_CONTEXT();
  if (linked.status === "errored") {
    throw new ERR_VM_MODULE_LINK_FAILURE(`request for '${specifier}' resolved to an errored module`, linked.error);
  }
  return linked;
}

// linkTree asks linker for what state imports, and what that imports.
// started are the modules this link() is already taking care of.
async function linkTree(state, linker, started) {
  started.add(state);
  state.status = "linking";
  const module = state.module.deref();
  const modules = await Promise.all(state.parsed.requests.map(async ({ specifier, attributes, phase }) => {
    const linked = await linker(specifier, module, { attributes, assert: attributes, phase });
    const linkedState = checkLinked(state, linked, specifier);
    if (linkedState.status === "unlinked") await linkTree(linkedState, linker, started);
    else if (linkedState.status === "linking" && !started.has(linkedState)) await linkedState.linking;
    return linked;
  }));
  setLinks(state, modules);
}

async function link(state, linker) {
  if (state.parsed === undefined) return;
  if (state.status === "linked") throw new ERR_VM_MODULE_ALREADY_LINKED();
  if (state.status !== "unlinked") throw new ERR_VM_MODULE_STATUS("must be unlinked");
  const started = new Set();
  const done = (async () => {
    try {
      await linkTree(state, linker, started);
      instantiate(state);
    } catch (error) {
      for (const each of started) {
        if (each.status === "linking") failed(each, error);
      }
      throw error;
    }
  })();
  state.linking = done.catch(() => {});
  await done;
}

function evaluate(state, options) {
  validateObject(options, "options");
  const { timeout, breakOnSigint = false } = options;
  if (timeout !== undefined) validateUint32(timeout, "options.timeout", true);
  validateBoolean(breakOnSigint, "options.breakOnSigint");
  switch (state.status) {
    case "linked":
      break;
    case "evaluated":
      return state.promise ?? Promise.resolve();
    case "errored":
      return Promise.reject(state.error);
    default:
      throw new ERR_VM_MODULE_STATUS("must be one of linked, evaluated, or errored");
  }
  if (!state.loaded) instantiate(state);
  const graph = [...graphOf(state)].filter((each) => each.status === "linked");
  if (timeout !== undefined || breakOnSigint) {
    for (const each of graph) each.key = native.moduleKey(each.number, true);
    for (const each of graph) define(each, true);
    native.loadModules(graph.map((each) => each.key));
  }
  for (const each of graph) each.status = "evaluating";
  const finish = (namespace) => {
    for (const each of graph) each.status = "evaluated";
    state.namespace = namespace;
  };
  const fail = (error) => {
    for (const each of graph) {
      if (each.parsed !== undefined) native.decorate(each.parsed.handle, error);
      if (each.status !== "errored") each.status = each === state ? "evaluating" : "linked";
    }
    failed(state, error);
  };
  const [promise, ...stopped] = native.evaluateModule(state.key, state.context, timeout, breakOnSigint);
  if (promise !== undefined) Promise.prototype.then.call(promise, undefined, () => {}); // it is not the program's
  if (stopped.length > 0) {
    fail(stopped[0]);
    return Promise.reject(stopped[0]);
  }
  const [outcome, value] = promiseState(promise);
  if (outcome === "fulfilled") {
    finish(value);
    return Promise.resolve();
  }
  if (outcome === "rejected") {
    fail(value);
    return Promise.reject(value);
  }
  for (const each of graph) each.status = "evaluated";
  state.promise = Promise.prototype.then.call(promise, (namespace) => {
    finish(namespace);
    state.promise = undefined;
  }, (error) => {
    fail(error);
    throw error;
  });
  return state.promise;
}

export class Module {
  constructor() {
    if (new.target === Module) throw new TypeError("Module is not a constructor");
  }

  get identifier() {
    return stateOf(this).identifier;
  }

  get context() {
    return stateOf(this).context;
  }

  get status() {
    return stateOf(this).status;
  }

  get namespace() {
    const state = stateOf(this);
    if (state.status === "unlinked" || state.status === "linking") {
      throw new ERR_VM_MODULE_STATUS("must not be unlinked or linking");
    }
    if (state.namespace === undefined && state.status === "evaluated" && state.promise === undefined) {
      // Evaluated as part of another's graph.
      const [outcome, value] = promiseState(native.evaluateModule(state.key, state.context)[0]);
      if (outcome === "fulfilled") state.namespace = value;
    }
    return namespaceOf(state);
  }

  get error() {
    const state = stateOf(this);
    if (state.status !== "errored") throw new ERR_VM_MODULE_STATUS("must be errored");
    return state.error;
  }

  async link(linker) {
    const state = stateOf(this);
    validateFunction(linker, "linker");
    await link(state, linker);
  }

  evaluate(options = {}) {
    try {
      return evaluate(stateOf(this), options);
    } catch (error) {
      return Promise.reject(error);
    }
  }

  [inspectCustom](depth, options, inspect) {
    const state = stateOf(this);
    const name = this.constructor?.name || "Module";
    if (typeof depth === "number" && depth < 0) return `[${name}]`;
    const { status, identifier, context } = state;
    const Shown = Object.defineProperty(class {}, "name", { value: name });
    return inspect(Object.assign(new Shown(), { status, identifier, context }), options);
  }
}

// makeImporter is what import() calls (importerFunction in vm_module.go): it
// settles the import with what the program's function gives for it.
export function makeImporter(importModuleDynamically, referrer) {
  return (specifier, options, resolve, reject) => {
    const load = async () => {
      const attributes = { __proto__: null, ...options?.with };
      const result = await importModuleDynamically(`${specifier}`, referrer(), attributes, "evaluation");
      if (types.isModuleNamespaceObject(result)) return result;
      if (!isModule(result)) throw new ERR_VM_MODULE_NOT_MODULE();
      const state = states.get(result);
      if (state.status === "errored") throw state.error;
      return result.namespace;
    };
    load().then(resolve, reject);
  };
}

export class SourceTextModule extends Module {
  constructor(source, options = {}) {
    super();
    validateString(source, "code");
    const { context, identifier } = checkCommon(options);
    const { lineOffset = 0, columnOffset = 0, initializeImportMeta, importModuleDynamically, cachedData } = options;
    validateInt32(lineOffset, "options.lineOffset");
    validateInt32(columnOffset, "options.columnOffset");
    if (initializeImportMeta !== undefined) validateFunction(initializeImportMeta, "options.initializeImportMeta");
    if (importModuleDynamically !== undefined) {
      validateFunction(importModuleDynamically, "options.importModuleDynamically");
    }
    if (cachedData !== undefined) {
      if (!ArrayBuffer.isView(cachedData)) {
        throw new ERR_INVALID_ARG_TYPE("options.cachedData", ["Buffer", "TypedArray", "DataView"], cachedData);
      }
      const bytes = Buffer.from(cachedData.buffer, cachedData.byteOffset, cachedData.byteLength);
      if (!bytes.equals(native.codeCache(source))) throw new ERR_VM_MODULE_CACHED_DATA_REJECTED();
    }
    const parsed = native.parseModule(source, identifier, lineOffset, columnOffset, "");
    for (const request of parsed.requests) {
      Object.freeze(request.attributes);
      Object.freeze(request);
    }
    Object.freeze(parsed.requests);
    const number = ++moduleCount;
    const module = new WeakRef(this);
    states.set(this, {
      number, key: native.moduleKey(number), status: "unlinked", context, identifier, parsed, source, module,
      importer: importModuleDynamically && makeImporter(importModuleDynamically, () => this),
      initializeMeta: initializeImportMeta && ((meta) => { initializeImportMeta(meta, this); }),
    });
  }

  get moduleRequests() {
    return sourceStateOf(this).parsed.requests;
  }

  get dependencySpecifiers() {
    const state = sourceStateOf(this);
    return state.specifiers ??= Object.freeze(state.parsed.requests.map((request) => request.specifier));
  }

  linkRequests(modules) {
    const state = sourceStateOf(this);
    if (state.status !== "unlinked") throw new ERR_VM_MODULE_STATUS("must be unlinked");
    validateArray(modules, "modules");
    for (const module of modules) checkLinked(state, module, "");
    setLinks(state, modules);
  }

  instantiate() {
    const state = sourceStateOf(this);
    if (state.status !== "unlinked") throw new ERR_VM_MODULE_STATUS("must be unlinked");
    instantiate(state);
  }

  hasTopLevelAwait() {
    return sourceStateOf(this).parsed.awaits;
  }

  hasAsyncGraph() {
    const state = sourceStateOf(this);
    if (state.status === "unlinked" || state.status === "linking") {
      throw new ERR_VM_MODULE_STATUS("must be instantiated");
    }
    return [...graphOf(state)].some((each) => each.parsed?.awaits);
  }

  createCachedData() {
    const state = sourceStateOf(this);
    if (["evaluating", "evaluated", "errored"].includes(state.status)) throw new ERR_VM_MODULE_CANNOT_CREATE_CACHED_DATA();
    return native.codeCache(state.source);
  }
}

export class SyntheticModule extends Module {
  constructor(exportNames, evaluateCallback, options = {}) {
    super();
    if (!Array.isArray(exportNames) || exportNames.some((name) => typeof name !== "string")) {
      throw new ERR_INVALID_ARG_TYPE("exportNames", "Array of unique strings", exportNames);
    }
    exportNames.forEach((name, i) => {
      if (exportNames.indexOf(name) < i) throw new ERR_INVALID_ARG_VALUE(`exportNames.${name}`, name, "is duplicated");
    });
    validateFunction(evaluateCallback, "evaluateCallback");
    const { context, identifier } = checkCommon(options);
    const number = ++moduleCount;
    states.set(this, {
      number, key: native.moduleKey(number), status: "linked", context, identifier, links: [], evaluateCallback,
      exportNames: [...exportNames], values: new Map(exportNames.map((name) => [name, undefined])),
      module: this,
    });
  }

  setExport(name, value) {
    const state = stateOf(this, "SyntheticModule");
    if (state.values === undefined) throw new ERR_INVALID_THIS("SyntheticModule");
    validateString(name, "name");
    if (!state.values.has(name)) throw new ReferenceError(`Export '${name}' is not defined in module`);
    state.values.set(name, value);
    state.setters?.get(name)(value);
  }
}
