// Tab completion for node:repl: completer(repl, line, callback) answers
// [completions, completeOn]. Objects are walked without running anything:
// a getter or a proxy on the way ends the search.
import fs from "node:fs";
import path from "node:path";
import util from "node:util";
import nodeModule from "node:module";

const identifier = /^[A-Za-z_$\u0080-\uffff][\w$\u0080-\uffff]*$/;
const extensions = [".js", ".json", ".node", ".mjs", ".cjs"];

export default function completer(repl, line, callback) {
  let result;
  try {
    result = complete(repl, line);
  } catch {
    result = [[], line];
  }
  callback(null, result);
}

function complete(repl, line) {
  let match;
  if ((match = /^\s*\.(\w*)$/.exec(line))) {
    return finish([Object.keys(repl.commands)], match[1]);
  }
  if ((match = /(?:\brequire|\bimport)\s*\(\s*['"`]([^'"`]*)$/.exec(line))) {
    return modules(match[1]);
  }
  // A string that was closed: nothing to add.
  if (/(?:\brequire|\bimport)\s*\(\s*(['"`])[^'"`]*\1$/.test(line)) return [[], undefined];
  if ((match = /\bfs(?:\.promises)?\s*\.\s*[A-Za-z]+\(\s*["']([^"']*)$/.exec(line))) {
    return files(match[1]);
  }
  return expression(repl, line);
}

// finish filters each group by the typed text and merges them, the last
// group first, separated by "".
function finish(groups, completeOn, filter = completeOn) {
  if (filter) {
    const lower = filter.toLowerCase();
    groups = groups.map((g) => g.filter((entry) => entry.toLowerCase().startsWith(lower)));
  }
  const seen = new Set([""]);
  const completions = [];
  for (const group of groups) {
    const fresh = [...new Set(group)].sort().filter((entry) => !seen.has(entry));
    if (fresh.length === 0) continue;
    for (const entry of fresh) seen.add(entry);
    completions.unshift("", ...fresh);
  }
  if (completions[0] === "") completions.shift();
  return [completions, completeOn];
}

function readdir(dir) {
  try {
    return fs.readdirSync(dir, { withFileTypes: true });
  } catch {
    return [];
  }
}

function modules(completeOn) {
  if (completeOn === "..") return [["../"], completeOn];
  if (completeOn === ".") return [["./", "../"], completeOn];
  const slash = completeOn.lastIndexOf("/");
  const subdir = slash === -1 ? "" : completeOn.slice(0, slash + 1);
  const relative = completeOn.startsWith(".") || completeOn.startsWith("/");
  const roots = relative ? [process.cwd()]
    : [...nodeModule._nodeModulePaths(process.cwd()), ...(nodeModule.globalPaths || [])];
  const local = [];
  for (const root of roots) {
    const dir = path.resolve(root, subdir);
    for (const entry of readdir(dir)) {
      if (entry.name === ".npm") continue;
      const name = subdir + entry.name;
      let isDirectory = entry.isDirectory();
      if (entry.isSymbolicLink()) {
        try {
          isDirectory = fs.statSync(path.join(dir, entry.name)).isDirectory();
        } catch {
          continue;
        }
      }
      if (isDirectory) {
        local.push(name + "/");
        const inside = readdir(path.join(dir, entry.name));
        if (inside.some((f) => f.name === "package.json" || /^index\.(c|m)?js(on)?$|^index\.node$/.test(f.name))) {
          local.push(name);
        }
        if (name.startsWith("@")) local.push(name);
      } else {
        const ext = path.extname(entry.name);
        if (!extensions.includes(ext)) continue;
        const base = name.slice(0, -ext.length);
        if (!subdir || path.basename(base) !== "index") local.push(base);
      }
    }
  }
  const groups = [local];
  if (!relative) {
    const repl = nodeModule.createRequire(path.join(process.cwd(), "repl"))("repl");
    groups.push(repl.builtinModules.filter((m) => !m.startsWith("node:")));
    groups.push(nodeModule.builtinModules.filter((m) => m[0] !== "_").map((m) => (m.startsWith("node:") ? m : "node:" + m)));
  }
  return finish(groups, completeOn);
}

function files(typed) {
  const slash = typed.lastIndexOf("/");
  let dir = slash === -1 ? "." : typed.slice(0, slash + 1);
  let base = typed.slice(slash + 1);
  // A directory named in full is listed.
  try {
    if (base && fs.statSync(typed).isDirectory()) [dir, base] = [typed, ""];
  } catch {
    // Not one: complete the last part.
  }
  const names = readdir(path.resolve(dir)).map((e) => e.name).filter((n) => n.startsWith(base));
  return [names.sort(), base];
}

// tail returns the member expression the line ends with.
function tail(line) {
  let i = line.length;
  let depth = 0;
  while (i > 0) {
    const c = line[i - 1];
    if (c === "]" || c === ")") {
      depth++;
    } else if (c === "[" || c === "(") {
      if (depth === 0) break;
      depth--;
    } else if (c === "'" || c === '"' || c === "`") {
      const open = line.lastIndexOf(c, i - 2);
      if (open === -1) break;
      i = open;
      continue;
    } else if (c === "}") {
      const open = line.lastIndexOf("{", i - 1);
      if (open === -1) break;
      i = open;
      continue;
    } else if (depth === 0 && !/[\w$.?\u0080-\uffff]/.test(c)) {
      break;
    }
    i--;
  }
  return line.slice(i);
}

function lookup(target, key) {
  for (let object = Object(target); object !== null; object = Object.getPrototypeOf(object)) {
    if (util.types.isProxy(object)) return undefined;
    const d = Object.getOwnPropertyDescriptor(object, key);
    if (!d) continue;
    if ("value" in d) return { value: d.value };
    return undefined;
  }
  return undefined;
}

function root(repl, name) {
  const context = repl.context;
  if (context !== globalThis && Object.prototype.hasOwnProperty.call(context, name)) return { value: context[name] };
  if (!(name in globalThis)) return undefined;
  const found = lookup(globalThis, name);
  if (found) return found;
  // The lazy builtin module globals are safe to read.
  return nodeModule.builtinModules.includes(name) ? { value: globalThis[name] } : undefined;
}

// key evaluates the inside of a [...] made of strings, numbers, names and +.
function key(repl, text) {
  text = text.trim();
  let m;
  if ((m = /^(['"`])((?:(?!\1)[^\\])*)\1$/.exec(text))) return m[2];
  if (/^\d+$/.test(text)) return text;
  const plus = splitSum(text);
  if (plus.length > 1) {
    const parts = plus.map((p) => key(repl, p));
    return parts.includes(undefined) ? undefined : parts.join("");
  }
  const found = resolve(repl, text);
  return found && (typeof found.value === "string" || typeof found.value === "number") ? found.value : undefined;
}

// splitSum splits at each + that is not inside brackets.
function splitSum(text) {
  const parts = [];
  let depth = 0;
  let from = 0;
  for (let i = 0; i < text.length; i++) {
    if (text[i] === "[") depth++;
    else if (text[i] === "]") depth--;
    else if (text[i] === "+" && depth === 0) {
      parts.push(text.slice(from, i));
      from = i + 1;
    }
  }
  parts.push(text.slice(from));
  return parts;
}

// resolve follows a member chain such as a.b['c'].
function resolve(repl, text) {
  text = text.trim().replaceAll("?.[", "[").replaceAll("?.", ".");
  let current;
  let rest;
  let m;
  if ((m = /^(?:\(\s*)?(['"`])(?:(?!\1)[^\\])*\1(?:\s*\))?/.exec(text))) {
    current = { value: "" };
    rest = text.slice(m[0].length);
  } else if ((m = /^\[[^\]]*\]/.exec(text))) {
    current = { value: [] };
    rest = text.slice(m[0].length);
  } else if ((m = /^[A-Za-z_$\u0080-\uffff][\w$\u0080-\uffff]*/.exec(text))) {
    current = root(repl, m[0]);
    rest = text.slice(m[0].length);
  } else {
    return undefined;
  }
  while (current && rest) {
    let name;
    if ((m = /^\s*\.\s*([A-Za-z_$\u0080-\uffff][\w$\u0080-\uffff]*)/.exec(rest))) {
      name = m[1];
    } else if (rest[0] === "[") {
      let depth = 0;
      let end = 0;
      for (; end < rest.length; end++) {
        if (rest[end] === "[") depth++;
        else if (rest[end] === "]" && --depth === 0) break;
      }
      name = key(repl, rest.slice(1, end));
      m = [rest.slice(0, end + 1)];
    }
    if (name === undefined || current.value === null || current.value === undefined) return undefined;
    current = lookup(current.value, name);
    rest = rest.slice(m[0].length);
  }
  return current;
}

function propertyGroups(value) {
  const groups = [];
  if (value === null || value === undefined) return groups;
  for (let object = Object(value); object !== null; object = Object.getPrototypeOf(object)) {
    if (util.types.isProxy(object)) return [];
    // A string's indexes are not worth listing.
    groups.push(Object.getOwnPropertyNames(object).filter((n) => identifier.test(n)));
  }
  return groups;
}

const keywords = ["await", "break", "case", "catch", "class", "const", "continue", "debugger", "default", "delete",
  "do", "else", "export", "extends", "false", "finally", "for", "function", "if", "import", "in", "instanceof",
  "let", "new", "null", "return", "static", "super", "switch", "this", "throw", "true", "try", "typeof", "var",
  "void", "while", "with", "yield"];

function expression(repl, line) {
  const expr = tail(line);
  // Declaring a name: nothing to complete.
  if (/\b(?:let|const|var|class|function)\s+[\w$]*$/.test(line)) return [[], expr];
  const dot = /^(.*?)(\?\.|\.)([\w$\u0080-\uffff]*)$/s.exec(expr);
  if (!dot) {
    if (expr !== "" && !identifier.test(expr)) return [[], expr];
    // finish lists the last group first: keywords, then own globals, then
    // what they inherit.
    const groups = [];
    for (let object = globalThis; object !== null; object = Object.getPrototypeOf(object)) {
      groups.unshift(Object.getOwnPropertyNames(object).filter((n) => identifier.test(n)));
    }
    if (repl.context !== globalThis) groups.unshift(Object.getOwnPropertyNames(repl.context));
    groups.push(keywords);
    return editing(repl, finish(groups, expr));
  }
  const [, base, access] = dot;
  // {}.a is a block followed by a syntax error.
  if (base.startsWith("{")) return [[], expr];
  const found = resolve(repl, base);
  if (!found) return [[], expr];
  const groups = propertyGroups(found.value).map((g) => g.map((name) => base + access + name));
  return editing(repl, finish(groups, expr));
}

// Editor mode has no room to list choices: it offers what they share.
function editing(repl, result) {
  if (!repl.editorMode) return result;
  const names = result[0].filter(Boolean);
  if (names.length === 0) return result;
  let shared = names[0];
  for (const name of names) {
    while (!name.startsWith(shared)) shared = shared.slice(0, -1);
  }
  return [[shared], result[1]];
}
