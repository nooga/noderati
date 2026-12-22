// node:repl: a REPLServer over readline.Interface.
//
// Code is evaluated by indirect eval in the main realm. A REPL with
// useGlobal false has its own context object, whose properties are lent to
// the global scope while code runs, and the globals that code creates are
// hidden from enumeration and mirrored onto the context. Errors thrown
// later by callbacks the code scheduled are found by async context.
import { Interface } from "node:readline";
import { AsyncLocalStorage } from "node:async_hooks";
import util from "node:util";
import fs from "node:fs";
import path from "node:path";
import vm from "node:vm";
import { Console } from "node:console";
import nodeModule from "node:module";
import * as native from "noderati-internal-cjs";
import completion from "noderati-internal:repl-completion";

const REPL_MODE_SLOPPY = Symbol("repl-sloppy");
const REPL_MODE_STRICT = Symbol("repl-strict");
const indirectEval = eval;

const kBuffered = Symbol("bufferedCommand");
const kOnLine = Symbol("onLine");
const kFinish = Symbol("finish");
const kOwned = Symbol("globals created by this REPL");
const kQueue = Symbol("lines waiting for an await");
const kSawSigint = Symbol("sawSigint");

const store = new AsyncLocalStorage();
let replCounter = 0;

const writer = (obj) => util.inspect(obj, writer.options);
writer.options = { ...util.inspect.defaultOptions, showProxy: true };

function coloredWriter() {
  const colored = (obj) => util.inspect(obj, colored.options);
  colored.options = { ...writer.options, colors: true };
  return colored;
}

Object.defineProperty(util.inspect, "replDefaults", {
  get: () => writer.options,
  set: (options) => { Object.assign(writer.options, options); },
  configurable: true,
  enumerable: false,
});

class Recoverable extends SyntaxError {
  constructor(err) {
    super();
    this.err = err;
  }
}

function codedError(Ctor, code, message) {
  const err = new Ctor(message);
  err.code = code;
  err.stack = `${Ctor.name} [${code}]: ${message}`;
  return err;
}

const isValidSyntax = (input) => native.syntaxCheck(String(input)) === undefined;

// Top-level lexical declarations become var ones, so they outlive the eval
// that made them.
function persistDeclarations(code) {
  return code
    .replace(/^(\s*)(?:let|const)(\s+)/, "$1var$2")
    .replace(/^(\s*)class\s+([A-Za-z_$][\w$]*)/, "$1var $2 = class $2");
}

function compileError(check, code) {
  const err = new SyntaxError(check.message);
  // A backslash at the end of a line carries a string onto the next one.
  if (check.recoverable || (/unterminated/i.test(check.message) && /\\\r?\n$/.test(code))) return new Recoverable(err);
  err.stack = "SyntaxError: " + check.message;
  return err;
}

function defaultEval(code, context, file, cb) {
  if (code === "\n") return cb(null);
  let source = code;
  if (/^\s*\{/.test(source) && !/;\s*$/.test(source) && isValidSyntax("(" + source + ")")) {
    source = "(" + source.trim() + ")";
  }
  const check = native.syntaxCheck(source);
  let isAsync = false;
  // syntaxCheck reads a module, where await needs no function around it.
  if (check !== undefined || (/\bawait\b/.test(source) && !isScript(source))) {
    if (!/\bawait\b/.test(source)) return cb(compileError(check, code));
    let wrapped = "(async () => (" + source.trim().replace(/;$/, "") + "\n))()";
    // A declared name has to outlive the function that awaits its value.
    const declared = /^\s*(?:const|let|var)\s+([A-Za-z_$][\w$]*)\s*=\s*([\s\S]*?);?\s*$/.exec(source);
    if (declared) wrapped = `var ${declared[1]}; (async () => { void (${declared[1]} = ${declared[2]}\n) })()`;
    if (!isValidSyntax(wrapped)) {
      wrapped = "(async () => {" + persistDeclarations(source) + "\n})()";
      const inner = native.syntaxCheck(wrapped);
      if (inner !== undefined) return cb(compileError(inner, code));
    }
    source = wrapped;
    isAsync = true;
  }
  // `let _` declares a name of the user's own, which is not an assignment.
  if (this && /^\s*(?:let|const)\s+_\b/.test(code)) this.underscoreAssigned = true;
  if (this && /^\s*(?:let|const)\s+_error\b/.test(code)) this.underscoreErrAssigned = true;
  let result;
  try {
    const strict = this?.replMode === REPL_MODE_STRICT;
    // void 0 keeps the directive from becoming a declaration's value.
    const text = (strict ? "'use strict'; void 0; " : "") +(isAsync ? source : persistDeclarations(source));
    result = this?.runInContext ? this.runInContext(() => indirectEval(text)) : indirectEval(text);
  } catch (e) {
    return fail(this, e, cb);
  }
  if (!isAsync) return cb(null, result);
  result.then((v) => cb(null, v), (e) => fail(this, e, cb));
}

function isScript(source) {
  try {
    new Function(source);
    return true;
  } catch {
    return false;
  }
}

// A thrown value need not be truthy, so cb(err) cannot carry all of them.
class Thrown {
  constructor(value) {
    this.value = value;
  }
}

function fail(repl, err, cb) {
  cb(err || !repl?._onError ? err : new Thrown(err));
}

// for...in lists hidden globals too (paserati#787), so those a REPL made go
// before anyone else's exit handlers look.
const hidden = new Set();
let cleanupInstalled = false;
function hideUntilExit(name) {
  hidden.add(name);
  if (cleanupInstalled) return;
  cleanupInstalled = true;
  process.prependListener("exit", () => {
    for (const global of hidden) delete globalThis[global];
  });
}

// Builtin modules are globals in a REPL, loaded when first read.
let builtinGlobalsInstalled = false;
function installGlobals() {
  if (builtinGlobalsInstalled) return;
  builtinGlobalsInstalled = true;
  const require = nodeModule.createRequire(path.join(process.cwd(), "repl"));
  const define = (name, value) => {
    if (name in globalThis) return;
    Object.defineProperty(globalThis, name, { value, writable: true, configurable: true, enumerable: false });
  };
  const module = new nodeModule.Module("<repl>");
  define("module", module);
  define("exports", module.exports);
  define("require", require);
  for (const name of nodeModule.builtinModules) {
    if (name.startsWith("_") || name.includes("/") || name.includes(":") || name in globalThis) continue;
    Object.defineProperty(globalThis, name, {
      get: () => require(name),
      set(value) {
        Object.defineProperty(globalThis, name, { value, writable: true, configurable: true, enumerable: false });
      },
      configurable: true,
      enumerable: false,
    });
  }
}

// An error nothing caught, thrown by a callback REPL code scheduled.
let capturing = false;
function captureErrors() {
  if (capturing) return;
  capturing = true;
  process.addUncaughtExceptionCaptureCallback((err) => {
    const repl = store.getStore();
    // Still the REPL's to report after it closed: input may simply have ended.
    if (!repl) return false;
    return repl._onError(err, true);
  });
  // A REPL run by a program must not take over its error handling.
  // process does not emit 'newListener', so its adding methods are guarded.
  for (const method of ["on", "addListener", "once", "prependListener", "prependOnceListener"]) {
    const add = process[method];
    process[method] = function (event, listener) {
      const repl = store.getStore();
      if (event === "uncaughtException" && repl && !repl.standalone) {
        throw codedError(TypeError, "ERR_INVALID_REPL_INPUT",
          "Listeners for `uncaughtException` cannot be used in the REPL");
      }
      return add.call(this, event, listener);
    };
  }
}

class REPLServer extends Interface {
  constructor(prompt, stream, evalFn, useGlobal, ignoreUndefined, replMode) {
    let options;
    if (prompt !== null && typeof prompt === "object") {
      options = { ...prompt };
      stream = options.stream || options.socket;
      evalFn = options.eval;
      useGlobal = options.useGlobal;
      ignoreUndefined = options.ignoreUndefined;
      prompt = options.prompt;
      replMode = options.replMode;
    } else {
      options = {};
    }
    if (options.breakEvalOnSigint && evalFn) {
      throw codedError(TypeError, "ERR_INVALID_REPL_EVAL_CONFIG",
        'Cannot specify both "breakEvalOnSigint" and "eval" for REPL');
    }
    const input = options.input || stream || process.stdin;
    const output = options.output || stream || process.stdout;
    const terminal = options.terminal === undefined ? !!output?.isTTY : !!options.terminal;
    super({
      input, output, terminal,
      prompt: prompt === undefined ? "> " : prompt,
      historySize: options.historySize,
      history: options.history,
      removeHistoryDuplicates: options.removeHistoryDuplicates,
    });
    this._initialPrompt = this._prompt;
    this.useColors = options.useColors === undefined ? terminal && !!output.isTTY : !!options.useColors;
    this.useGlobal = !!useGlobal;
    this.ignoreUndefined = !!ignoreUndefined;
    this.replMode = replMode || REPL_MODE_SLOPPY;
    this.breakEvalOnSigint = !!options.breakEvalOnSigint;
    this.handleError = options.handleError;
    this.standalone = module_._standalone === true;
    this.editorMode = false;
    this.writer = options.writer || (this.useColors ? coloredWriter() : writer);
    this.historyManager = { isFlushing: false };
    this.eval = evalFn || defaultEval;
    this.last = undefined;
    this.lastError = undefined;
    this[kBuffered] = "";
    this[kOwned] = new Set();
    this[kQueue] = null;
    this[kSawSigint] = false;
    const custom = options.completer;
    this.completer = custom
      ? (custom.length < 2 ? (line, cb) => cb(null, custom(line)) : custom)
      : (line, cb) => completion(this, line, cb);
    this.commands = Object.create(null);
    defineDefaultCommands(this);
    installGlobals();
    captureErrors();
    this.resetContext();

    // Input arriving more than a character at a time was not typed.
    if (terminal) input.prependListener?.("data", (data) => { this.pasting = data.length > 1; });
    this.on("line", (line) => this[kOnLine](line));
    // Input that ends during an await still gets the rest of its lines run.
    this.on("close", () => {
      this.releaseGlobals();
      if (!this[kQueue]) process.nextTick(() => this.emit("exit"));
    });
    this.on("SIGINT", () => this.onSigint());
    this.displayPrompt();
  }

  get bufferedCommand() { return this[kBuffered]; }
  get inputStream() {
    deprecate("DEP0141", "repl.inputStream and repl.outputStream are deprecated. Use repl.input and repl.output instead");
    return this.input;
  }
  get outputStream() {
    deprecate("DEP0141", "repl.inputStream and repl.outputStream are deprecated. Use repl.input and repl.output instead");
    return this.output;
  }

  complete(line, cb) {
    this.completer(line, cb);
  }

  // A closed REPL's globals move to its context, out of the next one's way.
  releaseGlobals() {
    for (const name of this[kOwned]) {
      if (!(name in globalThis)) continue;
      Object.defineProperty(this.context, name, {
        value: globalThis[name], writable: true, configurable: true, enumerable: true,
      });
      delete globalThis[name];
    }
    this[kOwned].clear();
  }

  createContext() {
    if (this.useGlobal) return globalThis;
    const context = vm.createContext({});
    for (const name of Object.keys(globalThis)) {
      if (name !== "global" && name !== "console") context[name] = globalThis[name];
    }
    context.global = context;
    Object.defineProperty(context, "console", {
      value: new Console(this.output), writable: true, configurable: true, enumerable: false,
    });
    return context;
  }

  resetContext() {
    for (const name of this[kOwned]) delete globalThis[name];
    this[kOwned].clear();
    this.context = this.createContext();
    this.underscoreAssigned = false;
    this.underscoreErrAssigned = false;
    this.lines = [];
    this.lines.level = [];
    if (!this.useGlobal) this.defineUnderscores(this.context);
    else this.publishUnderscores();
    this.emit("reset", this.context);
  }

  // _ and _error on a context of the REPL's own.
  defineUnderscores(context) {
    for (const name of ["_", "_error"]) {
      Object.defineProperty(context, name, {
        get: () => (name === "_" ? this.last : this.lastError),
        set: (value) => this.assign(name, value),
        configurable: true,
        enumerable: false,
      });
    }
  }

  // Code that assigns _ or _error takes it over from the REPL.
  assign(name, value) {
    const [field, flag] = name === "_" ? ["last", "underscoreAssigned"] : ["lastError", "underscoreErrAssigned"];
    this[field] = value;
    if (!this[flag]) {
      this[flag] = true;
      this.output.write(`Expression assignment to ${name} now disabled.\n`);
    }
  }

  // In the global scope _ and _error are plain properties, compared after the
  // code ran to find assignments: assigning an identifier skips a setter
  // defined this way (paserati#786).
  publishUnderscores() {
    for (const [name, value] of [["_", this.last], ["_error", this.lastError]]) {
      const existing = Object.getOwnPropertyDescriptor(globalThis, name);
      if (existing && !existing.configurable) continue;
      // Redefining a var-declared global keeps the old value (paserati#788).
      delete globalThis[name];
      Object.defineProperty(globalThis, name, { value,writable: true, configurable: true, enumerable: false });
      hideUntilExit(name);
    }
  }

  noteAssignments() {
    if (!Object.is(globalThis._, this.last)) this.assign("_", globalThis._);
    if (!Object.is(globalThis._error, this.lastError)) this.assign("_error", globalThis._error);
  }

  // runInContext runs fn, a piece of REPL code, with this REPL's context in
  // scope.
  runInContext(fn) {
    return store.run(this, () => {
      this.publishUnderscores();
      if (this.useGlobal) {
        try {
          return fn();
        } finally {
          this.noteAssignments();
        }
      }
      const context = this.context;
      const lent = [];
      for (const name of Object.keys(context)) {
        if (name in globalThis) continue;
        Object.defineProperty(globalThis, name, {
          value: context[name], writable: true, configurable: true, enumerable: false,
        });
        lent.push(name);
      }
      const before = new Set(Object.keys(globalThis));
      try {
        return fn();
      } finally {
        this.noteAssignments();
        for (const name of lent) {
          context[name] = globalThis[name];
          delete globalThis[name];
        }
        for (const name of Object.keys(globalThis)) {
          if (before.has(name)) continue;
          this[kOwned].add(name);
          hideUntilExit(name);
          Object.defineProperty(globalThis, name, { enumerable: false });
          Object.defineProperty(context, name, {
            get: () => globalThis[name],
            set: (value) => { globalThis[name] = value; },
            configurable: true,
            enumerable: true,
          });
        }
      }
    });
  }

  clearBufferedCommand() { this[kBuffered] = ""; }

  displayPrompt(preserveCursor) {
    if (this.closed) return;
    const saved = this._prompt;
    this._prompt = this[kBuffered].length ? "| " : this._initialPrompt;
    super.prompt(preserveCursor);
    this._prompt = saved;
  }

  setPrompt(prompt) {
    this._initialPrompt = prompt;
    super.setPrompt(prompt);
  }

  defineCommand(keyword, cmd) {
    if (typeof cmd === "function") cmd = { action: cmd };
    else if (typeof cmd?.action !== "function") {
      throw codedError(TypeError, "ERR_INVALID_ARG_TYPE",
        'The "cmd.action" property must be of type function.' + received(cmd?.action));
    }
    this.commands[keyword] = cmd;
  }

  setupHistory(config = {}, cb) {
    if (typeof config === "string") config = { filePath: config };
    const done = typeof cb === "function" ? cb : config.onHistoryFileLoaded;
    const file = config.filePath;
    if (config.size !== undefined) this.historySize = config.size;
    if (file) {
      try {
        this.history = fs.readFileSync(file, "utf8").split(/\r?\n/).filter(Boolean).slice(0, this.historySize);
      } catch (err) {
        if (err.code !== "ENOENT") {
          this.output.write("\nError: Could not open history file.\nREPL session history will not be persisted.\n");
        }
      }
      this.on("history", (history) => {
        try {
          fs.writeFileSync(file, history.join("\n"));
        } catch {
          // History is best effort.
        }
      });
    }
    if (typeof done === "function") process.nextTick(done, null, this);
  }

  _ttyWrite(s, key) {
    if (this.editorMode && key?.ctrl && key.name === "d") {
      this._submitLine();
      this.editorMode = false;
      const code = this[kBuffered];
      this.clearBufferedCommand();
      if (code.trim()) this.evaluate(code, code.replace(/\n$/, ""));
      else this.displayPrompt();
      return;
    }
    if (!(key?.ctrl && key.name === "c")) this[kSawSigint] = false;
    super._ttyWrite(s, key);
  }

  onSigint() {
    const empty = this.line.length === 0;
    this.line = "";
    this.cursor = 0;
    this.output.write("\n");
    this.editorMode = false;
    if (!this[kBuffered] && empty) {
      if (this[kSawSigint]) {
        this[kSawSigint] = false;
        this.close();
        return;
      }
      this.output.write("(To exit, press Ctrl+C again or Ctrl+D or type .exit)\n");
      this[kSawSigint] = true;
    } else {
      this[kSawSigint] = false;
    }
    this.clearBufferedCommand();
    this.displayPrompt();
  }

  [kOnLine](cmd) {
    if (this[kQueue]) {
      this[kQueue].push(cmd);
      return;
    }
    cmd = cmd || "";
    if (this.editorMode) {
      this[kBuffered] += cmd + "\n";
      this.lines.push(cmd);
      // The next line starts where this one did.
      const indent = /^[ \t]*/.exec(cmd)[0];
      if (indent && !this.loading && !this.pasting) this._insertString(indent);
      return;
    }
    const trimmed = cmd.trim();
    if (trimmed && trimmed[0] === "." && trimmed[1] !== "." && Number.isNaN(Number.parseFloat(trimmed))) {
      const matches = /^\.([^\s]+)\s*(.*)$/.exec(trimmed);
      const command = matches && this.commands[matches[1]];
      if (command) {
        command.action.call(this, matches[2]);
        return;
      }
      if (!this[kBuffered]) {
        this.lines.push(cmd);
        this.output.write("Invalid REPL keyword\n");
        this.displayPrompt();
        return;
      }
    }
    this.evaluate(this[kBuffered] + cmd + "\n", cmd);
  }

  evaluate(code, cmd) {
    let settled = false;
    const finish = (...args) => {
      settled = true;
      this[kFinish](args, cmd, code);
      const queue = this[kQueue];
      if (queue) {
        this[kQueue] = null;
        for (const line of queue) this[kOnLine](line);
        if (this.closed && !this[kQueue]) this.emit("exit");
      }
    };
    const file = "REPL" + ++replCounter;
    try {
      store.run(this, () => this.eval(code, this.context, file, finish));
    } catch (e) {
      finish(e);
      return;
    }
    if (!settled && this.eval === defaultEval) this[kQueue] = [];
  }

  [kFinish](args, cmd, code) {
    const [err, ret] = args;
    if (err instanceof Recoverable && !this.closed) {
      this[kBuffered] = code;
      this.lines.push(cmd);
      this.displayPrompt();
      return;
    }
    this.clearBufferedCommand();
    if (err) {
      const error = err instanceof Recoverable ? err.err : err instanceof Thrown ? err.value : err;
      if (/^\s*npm(\s|$)/.test(cmd) && error instanceof SyntaxError) {
        this.output.write("npm should be run outside of the Node.js REPL, in your normal shell.\n(Press Ctrl+D to exit.)\n");
        this.displayPrompt();
        return;
      }
      this._onError(error);
      return;
    }
    if (cmd) this.lines.push(cmd);
    if (args.length >= 2 && (!this.ignoreUndefined || ret !== undefined)) {
      if (!this.underscoreAssigned) this.last = ret;
      this.publishUnderscores();
      this.output.write(this.writer(ret) + "\n");
    }
    this.displayPrompt();
  }

  // _onError reports an error from REPL code. false leaves it to the
  // process.
  _onError(err, fromCallback) {
    if (this.handleError) {
      const verdict = this.handleError(err);
      if (verdict === "ignore") {
        this.displayPrompt();
        return true;
      }
      if (verdict === "unhandled") {
        if (fromCallback) return false;
        throw err;
      }
      if (verdict !== "print") {
        throw codedError(Error, "ERR_INVALID_STATE",
          "Invalid state: handleError must return 'ignore', 'print' or 'unhandled', got " + util.inspect(verdict));
      }
    } else if (this.standalone && process.listenerCount("uncaughtException") > 0) {
      process.emit("uncaughtException", err, "uncaughtException");
      this.displayPrompt();
      return true;
    }
    this.lastError = this.underscoreErrAssigned ? this.lastError : err;
    this.publishUnderscores();
    this.output.write(this.formatError(err));
    this.clearBufferedCommand();
    this.displayPrompt();
    return true;
  }

  formatError(err) {
    if (err !== null && typeof err === "object" && typeof err.stack === "string") {
      // The frames belong to the REPL's own machinery.
      const lines = err.stack.split("\n");
      const frame = lines.findIndex((l) => /^\s+at /.test(l));
      if (frame !== -1) {
        try {
          err.stack = lines.slice(0, frame).join("\n");
        } catch {
          // A frozen error keeps its stack.
        }
      }
    }
    let text = this.writer(err);
    // inspect brackets an error without frames; here they were removed.
    text = text.replace(/^\[([\s\S]*?)\](?=$| \{\n)/, "$1");
    let marked = false;
    const lines = text.split(/(?<=\n)/).map((line) => {
      if (marked || !/^\[?([A-Z][a-z0-9_]*)*Error/.test(line)) return line;
      marked = true;
      return (writer.options.breakLength >= line.length ? "Uncaught " : "Uncaught:\n") + line;
    });
    text = lines.join("");
    if (!marked) text = "Uncaught" + (lines.length === 1 ? " " : ":\n") + text;
    return text.endsWith("\n") ? text : text + "\n";
  }
}

function received(v) {
  if (v == null) return " Received " + v;
  if (typeof v === "function") return " Received function " + (v.name || "<anonymous>");
  if (typeof v === "object") return " Received an instance of " + (v.constructor?.name || "Object");
  return " Received type " + typeof v + " (" + util.inspect(v) + ")";
}

const warned = new Set();
function deprecate(code, message) {
  if (warned.has(code)) return;
  warned.add(code);
  process.emitWarning(message, "DeprecationWarning", code);
}

function defineDefaultCommands(repl) {
  const needsFile = (self, file) => {
    if (file) return false;
    self.output.write('The "file" argument must be specified\n');
    self.displayPrompt();
    return true;
  };
  repl.defineCommand("break", {
    help: "Sometimes you get stuck, this gets you out",
    action() {
      this.clearBufferedCommand();
      this.displayPrompt();
    },
  });
  repl.defineCommand("clear", {
    help: repl.useGlobal ? "Alias for .break" : "Break, and also clear the local context",
    action() {
      this.clearBufferedCommand();
      if (!this.useGlobal) {
        this.output.write("Clearing context...\n");
        this.resetContext();
      }
      this.displayPrompt();
    },
  });
  repl.defineCommand("exit", {
    help: "Exit the REPL",
    action() { this.close(); },
  });
  repl.defineCommand("help", {
    help: "Print this help message",
    action() {
      const names = Object.keys(this.commands).sort();
      const width = Math.max(...names.map((n) => n.length));
      for (const name of names) {
        const help = this.commands[name].help;
        this.output.write("." + name + (help ? " ".repeat(width - name.length + 3) + help : "") + "\n");
      }
      this.output.write("\nPress Ctrl+C to abort current expression, Ctrl+D to exit the REPL\n");
      this.displayPrompt();
    },
  });
  repl.defineCommand("save", {
    help: "Save all evaluated commands in this REPL session to a file",
    action(file) {
      if (needsFile(this, file)) return;
      try {
        fs.writeFileSync(file, this.lines.join("\n"));
        this.output.write("Session saved to: " + file + "\n");
      } catch {
        this.output.write("Failed to save: " + file + "\n");
      }
      this.displayPrompt();
    },
  });
  repl.defineCommand("load", {
    help: "Load JS from a file into the REPL session",
    action(file) {
      if (needsFile(this, file)) return;
      let data;
      try {
        if (!fs.statSync(file).isFile()) {
          this.output.write("Failed to load: " + file + " is not a valid file\n");
          this.displayPrompt();
          return;
        }
        data = fs.readFileSync(file, "utf8");
      } catch {
        this.output.write("Failed to load: " + file + "\n");
        this.displayPrompt();
        return;
      }
      // As if typed in editor mode, then submitted.
      this.editorMode = true;
      this.loading = true;
      this.write(data);
      this.loading = false;
      this.editorMode = false;
      this.write("\n");
    },
  });
  if (repl.terminal) {
    repl.defineCommand("editor", {
      help: "Enter editor mode",
      action() {
        this.editorMode = true;
        this.output.write("// Entering editor mode (Ctrl+D to finish, Ctrl+C to cancel)\n");
      },
    });
  }
}

function start(prompt, source, evalFn, useGlobal, ignoreUndefined, replMode) {
  return new REPLServer(prompt, source, evalFn, useGlobal, ignoreUndefined, replMode);
}

const module_ = { start, writer, REPLServer, REPL_MODE_SLOPPY, REPL_MODE_STRICT, Recoverable, isValidSyntax };

let builtinModules;
const publicModules = () => nodeModule.builtinModules.filter((m) => m[0] !== "_");
Object.defineProperty(module_, "builtinModules", {
  get() {
    if (process.execArgv.includes("--pending-deprecation")) {
      deprecate("DEP0191", "repl.builtinModules is deprecated. Check module.builtinModules instead");
    }
    return builtinModules ??= publicModules();
  },
  set(v) { builtinModules = v; },
  enumerable: false,
  configurable: true,
});
Object.defineProperty(module_, "_builtinLibs", {
  get() {
    deprecate("DEP0142", "repl._builtinLibs is deprecated. Check module.builtinModules instead");
    return builtinModules ??= publicModules();
  },
  set(v) { builtinModules = v; },
  enumerable: false,
  configurable: true,
});

export { start, writer, REPLServer, REPL_MODE_SLOPPY, REPL_MODE_STRICT, Recoverable, isValidSyntax };
export default module_;
