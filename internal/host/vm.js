// node:vm. The arguments are checked here; contexts and running code are Go
// (vm.go).
import * as native from "noderati-internal-vm";
import { codes } from "noderati-internal:errors";
import {
  validateArray, validateBoolean, validateFunction, validateInt32, validateObject, validateOneOf, validateString,
  validateStringArray, validateUint32, kValidateObjectAllowArray, kValidateObjectAllowObjects,
} from "noderati-internal:validators";

import { Module, SourceTextModule, SyntheticModule, makeImporter } from "noderati-internal:vm-modules";

const { ERR_INVALID_ARG_TYPE } = codes;

export const constants = Object.freeze({
  __proto__: null,
  USE_MAIN_CONTEXT_DEFAULT_LOADER: Symbol("vm_dynamic_import_main_context_default"),
  DONT_CONTEXTIFY: Symbol("vm_context_no_contextify"),
});

const optional = (validate, value, name) => {
  if (value !== undefined) validate(value, name);
};

// Options given as a string are a filename.
const withFilename = (options) => (typeof options === "string" ? { filename: options } : options);

export function isContext(object) {
  validateObject(object, "object", kValidateObjectAllowArray);
  return native.isContext(object);
}

function requireContext(value) {
  if (!isContext(value)) throw new ERR_INVALID_ARG_TYPE("contextifiedObject", "vm.Context", value);
}

// The contexts still alive, which measureMemory reports on.
const contexts = new Set();
let contextCount = 0;

export function createContext(contextObject = {}, options = {}) {
  const vanilla = contextObject === constants.DONT_CONTEXTIFY;
  if (!vanilla && isContext(contextObject)) return contextObject;
  validateObject(options, "options");
  const { name = `VM Context ${contextCount + 1}`, origin, codeGeneration, microtaskMode, importModuleDynamically } = options;
  validateString(name, "options.name");
  optional(validateString, origin, "options.origin");
  optional(validateObject, codeGeneration, "options.codeGeneration");
  const { strings = true, wasm = true } = codeGeneration ?? {};
  validateBoolean(strings, "options.codeGeneration.strings");
  validateBoolean(wasm, "options.codeGeneration.wasm");
  validateOneOf(microtaskMode, "options.microtaskMode", ["afterEvaluate", undefined]);
  checkImporter(importModuleDynamically);
  contextCount++;
  const context = native.makeContext(vanilla ? undefined : contextObject, microtaskMode === "afterEvaluate", strings, wasm);
  contexts.add(new WeakRef(context));
  return context;
}

// checkImporter checks an importModuleDynamically option.
function checkImporter(importer) {
  if (importer !== undefined && importer !== constants.USE_MAIN_CONTEXT_DEFAULT_LOADER) {
    validateFunction(importer, "options.importModuleDynamically");
  }
}

const modulesEnabled = native.modulesEnabled();
let warnedDefaultLoader = false;

// importing is what import() does in code compiled with an
// importModuleDynamically option: the module it is resolved against, or what
// is wrong with it, and the function it calls if there is one. referrer() is
// the option's second argument.
function importing(importer, filename, referrer) {
  if (importer === undefined) return ["noderati-vm:no-importer"];
  if (importer === constants.USE_MAIN_CONTEXT_DEFAULT_LOADER) {
    if (!warnedDefaultLoader) {
      warnedDefaultLoader = true;
      process.emitWarning("vm.USE_MAIN_CONTEXT_DEFAULT_LOADER is an experimental feature and might change at any time",
        "ExperimentalWarning");
    }
    const base = filename !== undefined && /^(\/|file:)/.test(filename) ? filename : process.cwd() + "/";
    // The main context's modules are to be had, so it has to do the import.
    const load = native.compileFunction("return import(specifier, options)", ["specifier", "options"], undefined, [],
      "node:vm", 0, 0, base);
    return [base, (specifier, options, resolve, reject) => { load(specifier, options).then(resolve, reject); }];
  }
  if (!modulesEnabled) return ["noderati-vm:no-flag"];
  return ["noderati-vm:no-importer", makeImporter(importer, referrer)];
}

function checkOrigin(options) {
  const { filename, lineOffset = 0, columnOffset = 0, cachedData, produceCachedData = false, importModuleDynamically } = options;
  optional(validateString, filename, "options.filename");
  validateInt32(lineOffset, "options.lineOffset");
  validateInt32(columnOffset, "options.columnOffset");
  if (cachedData !== undefined && !ArrayBuffer.isView(cachedData)) {
    throw new ERR_INVALID_ARG_TYPE("options.cachedData", ["Buffer", "TypedArray", "DataView"], cachedData);
  }
  validateBoolean(produceCachedData, "options.produceCachedData");
  checkImporter(importModuleDynamically);
  return { filename, lineOffset, columnOffset, cachedData, produceCachedData, importModuleDynamically };
}

// addCacheProperties reports on the options cachedData and produceCachedData.
function addCacheProperties(target, source, { cachedData, produceCachedData }) {
  if (cachedData !== undefined) {
    const bytes = Buffer.from(cachedData.buffer, cachedData.byteOffset, cachedData.byteLength);
    target.cachedDataRejected = !bytes.equals(native.codeCache(source));
  }
  if (produceCachedData) {
    target.cachedDataProduced = true;
    target.cachedData = native.codeCache(source);
  }
}

function sourceMapURL(source) {
  let url;
  for (const match of source.matchAll(/^[ \t]*\/\/[#@][ \t]sourceMappingURL=[ \t]*([^\s'"]*)[ \t]*$/gm)) url = match[1];
  return url || undefined;
}

function checkRunOptions(options) {
  validateObject(options, "options");
  const { timeout, displayErrors = true, breakOnSigint = false } = options;
  if (timeout !== undefined) validateUint32(timeout, "options.timeout", true);
  validateBoolean(displayErrors, "options.displayErrors");
  validateBoolean(breakOnSigint, "options.breakOnSigint");
  return [displayErrors, timeout, breakOnSigint];
}

// The options of runInNewContext that are createContext's.
function newContextOptions(options) {
  const { contextName, contextOrigin, contextCodeGeneration, microtaskMode, importModuleDynamically } = options;
  optional(validateString, contextName, "options.contextName");
  optional(validateString, contextOrigin, "options.contextOrigin");
  if (contextCodeGeneration !== undefined) {
    validateObject(contextCodeGeneration, "options.contextCodeGeneration");
    optional(validateBoolean, contextCodeGeneration.strings, "options.contextCodeGeneration.strings");
    optional(validateBoolean, contextCodeGeneration.wasm, "options.contextCodeGeneration.wasm");
  }
  return {
    name: contextName, origin: contextOrigin, codeGeneration: contextCodeGeneration, microtaskMode, importModuleDynamically,
  };
}

export class Script {
  #handle;
  #source;

  constructor(code, options = {}) {
    const source = `${code}`;
    options = withFilename(options);
    validateObject(options, "options");
    const checked = checkOrigin(options);
    const { filename = "evalmachine.<anonymous>", lineOffset, columnOffset } = checked;
    this.#source = source;
    this.#handle = native.compileScript(source, filename, lineOffset, columnOffset,
      ...importing(checked.importModuleDynamically, checked.filename, () => this));
    addCacheProperties(this, source, checked);
    this.sourceMapURL = sourceMapURL(source);
  }

  createCachedData() {
    return native.codeCache(this.#source);
  }

  runInThisContext(options = {}) {
    return native.runScript(this.#handle, undefined, ...checkRunOptions(options));
  }

  runInContext(contextifiedObject, options = {}) {
    requireContext(contextifiedObject);
    return native.runScript(this.#handle, contextifiedObject, ...checkRunOptions(options));
  }

  runInNewContext(contextObject, options = {}) {
    validateObject(options, "options");
    return this.runInContext(createContext(contextObject, newContextOptions(options)), options);
  }
}

export function createScript(code, options) {
  return new Script(code, options);
}

export function runInThisContext(code, options = {}) {
  options = withFilename(options);
  return new Script(code, options).runInThisContext(options);
}

export function runInContext(code, contextifiedObject, options = {}) {
  requireContext(contextifiedObject);
  options = withFilename(options);
  return new Script(code, options).runInContext(contextifiedObject, options);
}

export function runInNewContext(code, contextObject, options = {}) {
  options = withFilename(options);
  validateObject(options, "options");
  const context = createContext(contextObject, newContextOptions(options));
  return runInContext(code, context, options);
}

export function compileFunction(code, params = [], options = {}) {
  validateString(code, "code");
  validateStringArray(params, "params");
  validateObject(options, "options");
  const checked = checkOrigin(options);
  const { filename = "<anonymous>", lineOffset, columnOffset } = checked;
  const { parsingContext, contextExtensions = [] } = options;
  if (parsingContext !== undefined && (parsingContext === null || typeof parsingContext !== "object" || !isContext(parsingContext))) {
    throw new ERR_INVALID_ARG_TYPE("options.parsingContext", "Context", parsingContext);
  }
  validateArray(contextExtensions, "options.contextExtensions");
  contextExtensions.forEach((extension, i) => {
    validateObject(extension, `options.contextExtensions[${i}]`, kValidateObjectAllowObjects);
  });
  const fn = native.compileFunction(code, params, parsingContext, contextExtensions, filename, lineOffset, columnOffset,
    ...importing(checked.importModuleDynamically, checked.filename, () => fn));
  addCacheProperties(fn, code, checked);
  const url = sourceMapURL(code);
  if (url !== undefined) fn.sourceMapURL = url;
  return fn;
}

let warnedMeasureMemory = false;

// Go's heap is not divided by context, so each is given an equal share.
export function measureMemory(options = {}) {
  if (!warnedMeasureMemory) {
    warnedMeasureMemory = true;
    process.emitWarning("vm.measureMemory is an experimental feature and might change at any time", "ExperimentalWarning");
  }
  validateObject(options, "options");
  const { mode = "summary", execution = "default" } = options;
  validateOneOf(mode, "options.mode", ["summary", "detailed"]);
  validateOneOf(execution, "options.execution", ["default", "eager"]);
  for (const ref of contexts) {
    if (ref.deref() === undefined) contexts.delete(ref);
  }
  const { heapUsed, heapTotal } = process.memoryUsage();
  const estimate = (share) => ({
    jsMemoryEstimate: Math.floor(heapUsed / share), jsMemoryRange: [Math.floor(heapUsed / share), Math.floor(heapTotal / share)],
  });
  const result = { total: estimate(1) };
  if (mode === "detailed") {
    result.current = estimate(contexts.size + 1);
    result.other = Array.from(contexts, () => estimate(contexts.size + 1));
  }
  return Promise.resolve(result);
}

// The module classes are only there with --experimental-vm-modules.
const moduleClasses = modulesEnabled ? { Module, SourceTextModule, SyntheticModule } : {};

export default {
  ...moduleClasses, Script, compileFunction, constants, createContext, createScript, isContext, measureMemory, runInContext, runInNewContext,
  runInThisContext,
};
