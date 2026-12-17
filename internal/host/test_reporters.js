import { inspect } from "util";

const kPass = "✔", kFail = "✖", kSkip = "﹣", kInfo = "ℹ", kArrow = "▶";

function colorsEnabled() {
  const out = process.stdout;
  if (process.env.NO_COLOR) return false;
  if (process.env.FORCE_COLOR !== undefined && process.env.FORCE_COLOR !== "0" && process.env.FORCE_COLOR !== "false") return true;
  return !!(out && out.isTTY);
}
const paint = (on, code, s) => (on ? "\x1b[" + code + "m" + s + "\x1b[39m" : s);

function relativeFile(file) {
  if (!file) return file;
  const cwd = process.cwd();
  return file.startsWith(cwd + "/") ? file.slice(cwd.length + 1) : file;
}

function errorOf(data) {
  return data.details && data.details.error;
}

function formatErrorText(err, indent) {
  let cause = err;
  if (err && err.code === "ERR_TEST_FAILURE" && err.cause !== undefined && err.failureType !== "subtestsFailed" &&
    err.failureType !== "testTimeoutFailure" && err.failureType !== "cancelledByParent") cause = err.cause;
  let text;
  if (cause !== null && typeof cause === "object" && "message" in cause) {
    const name = cause.name || "Error";
    const head = name + (cause.code ? " [" + cause.code + "]" : "") + ": " + cause.message;
    const stack = String(cause.stack || "");
    text = stack.startsWith(name) || stack.includes(String(cause.message)) ? stack : head + (stack ? "\n" + stack : "");
    const props = {};
    for (const k of Object.keys(cause)) if (k !== "stack" && k !== "message" && k !== "name") props[k] = cause[k];
    if (Object.keys(props).length > 0 && cause.code !== "ERR_ASSERTION") {
      try { const shown = inspect(props); if (shown !== "{}") text += " " + shown; } catch {}
    }
  } else {
    try { text = inspect(cause); } catch { text = String(cause); }
  }
  return text.split("\n").map((l) => indent + l).join("\n");
}

function suffix(data) {
  if (data.skip) return " # " + (typeof data.skip === "string" && data.skip.length ? data.skip : "SKIP");
  if (data.todo !== undefined) return " # " + (typeof data.todo === "string" && data.todo.length ? data.todo : "TODO");
  if (data.expectFailure !== undefined) return " # EXPECTED FAILURE" + (typeof data.expectFailure === "string" && data.expectFailure.length ? " " + data.expectFailure : "");
  return "";
}

function __formatSpecLine(data, passed, on = false) {
  const indent = "  ".repeat(data.nesting || 0);
  let symbol = kPass, c = 32;
  if (data.skip) { symbol = kSkip; c = 90; }
  else if (!passed) { symbol = kFail; c = 31; }
  let line = indent + paint(on, c, symbol + " " + data.name) + " " + paint(on, 90, "(" + data.details.duration_ms + "ms)");
  line += suffix(data);
  return line;
}

export async function* spec(source) {
  const on = colorsEnabled();
  const stack = [];
  const failures = [];
  for await (const event of source) {
    const d = event.data || {};
    switch (event.type) {
      case "test:start":
        stack.push({ name: d.name, nesting: d.nesting, printed: false });
        break;
      case "test:pass":
      case "test:fail": {
        let mine = stack.length ? stack.pop() : { printed: true };
        for (const a of stack) {
          if (!a.printed) { a.printed = true; yield "  ".repeat(a.nesting) + kArrow + " " + a.name + "\n"; }
        }
        const passed = event.type === "test:pass";
        const failedParents = !passed && d.details && d.details.error && d.details.error.failureType === "subtestsFailed";
        if (!passed && !d.skip && d.todo === undefined && !failedParents) failures.push(d);
        if (mine.printed) {
          // header already printed (it had subtests); print the result line
        }
        yield __formatSpecLine(d, passed, on) + "\n";
        break;
      }
      case "test:diagnostic":
        yield "  ".repeat(d.nesting || 0) + paint(on, 34, kInfo + " " + d.message) + "\n";
        break;
      case "test:stderr":
      case "test:stdout":
        yield d.message;
        break;
      case "test:summary":
        if (failures.length) {
          let out = "\n" + paint(on, 31, kFail + " failing tests:") + "\n";
          for (const f of failures) {
            out += "\n";
            if (f.file) out += "test at " + relativeFile(f.file) + ":" + f.line + ":" + f.column + "\n";
            out += __formatSpecLine(Object.assign({}, f, { nesting: 0 }), false, on) + "\n";
            const err = errorOf(f);
            if (err !== undefined) out += formatErrorText(err, "  ") + "\n";
          }
          yield out;
        }
        break;
    }
  }
}

function yamlString(s) {
  return "'" + String(s).replace(/'/g, "''").replace(/\n/g, "\\n") + "'";
}
function yamlBlock(s, indent) {
  return "|-\n" + String(s).split("\n").map((l) => indent + "  " + l).join("\n");
}

export async function* tap(source) {
  yield "TAP version 13\n";
  const planned = [0];
  for await (const event of source) {
    const d = event.data || {};
    const nesting = d.nesting || 0;
    const indent = "    ".repeat(nesting);
    switch (event.type) {
      case "test:start":
        planned[nesting + 1] = 0;
        yield indent + "# Subtest: " + d.name + "\n";
        break;
      case "test:pass":
      case "test:fail": {
        const kids = planned[nesting + 1] || 0;
        planned[nesting + 1] = 0;
        planned[nesting] = (planned[nesting] || 0) + 1;
        if (kids > 0) yield indent + "    1.." + kids + "\n";
        const passed = event.type === "test:pass";
        let line = indent + (passed ? "ok " : "not ok ") + (d.testNumber || planned[nesting]) + " - " + String(d.name).replace(/\\/g, "\\\\").replace(/#/g, "\\#");
        if (d.skip) line += " # SKIP" + (typeof d.skip === "string" && d.skip.length ? " " + d.skip : "");
        else if (d.todo !== undefined) line += " # TODO" + (typeof d.todo === "string" && d.todo.length ? " " + d.todo : "");
        else if (d.expectFailure !== undefined) line += " # EXPECTED FAILURE" + (typeof d.expectFailure === "string" && d.expectFailure.length ? " " + d.expectFailure.replace(/#/g, "\\#") : "");
        let y = indent + "  ---\n" + indent + "  duration_ms: " + d.details.duration_ms + "\n" + indent + "  type: '" + d.details.type + "'\n";
        if (!passed || d.todo !== undefined) {
          const err = errorOf(d);
          if (d.file) y += indent + "  location: " + yamlString(d.file + ":" + d.line + ":" + d.column) + "\n";
          if (err !== undefined) {
            const cause = err.cause !== undefined && err.failureType !== "subtestsFailed" && err.failureType !== "testTimeoutFailure" && err.failureType !== "cancelledByParent" ? err.cause : err;
            if (err.failureType) y += indent + "  failureType: " + yamlString(err.failureType) + "\n";
            y += indent + "  error: " + yamlString(err.message) + "\n";
            y += indent + "  code: " + yamlString(err.code || (cause && cause.code) || "ERR_TEST_FAILURE") + "\n";
            if (cause && cause.name === "AssertionError") {
              if ("expected" in cause) y += indent + "  expected: " + yamlString(typeof cause.expected === "string" ? cause.expected : inspect(cause.expected)) + "\n";
              if ("actual" in cause) y += indent + "  actual: " + yamlString(typeof cause.actual === "string" ? cause.actual : inspect(cause.actual)) + "\n";
              if (cause.operator) y += indent + "  operator: " + yamlString(cause.operator) + "\n";
            }
            const st = cause && cause.stack ? String(cause.stack).split("\n").filter((l) => /^\s+at /.test(l)).map((l) => l.trim().replace(/^at /, "")).join("\n") : "";
            if (st) y += indent + "  stack: " + yamlBlock(st, indent + "  ") + "\n";
          }
        }
        yield line + "\n" + y + indent + "  ...\n";
        break;
      }
      case "test:diagnostic":
        yield indent + "# " + d.message + "\n";
        break;
      case "test:summary":
        yield "1.." + (planned[0] || 0) + "\n";
        break;
      case "test:stderr":
      case "test:stdout":
        yield d.message;
        break;
    }
  }
}

export async function* dot(source) {
  let count = 0;
  const failures = [];
  for await (const event of source) {
    const d = event.data || {};
    if (event.type === "test:pass") {
      if (d.details && d.details.type === "suite") continue;
      yield ".";
      if (++count === 20) { yield "\n"; count = 0; }
    } else if (event.type === "test:fail") {
      if (d.details && d.details.type === "suite" && d.details.error && d.details.error.failureType === "subtestsFailed") continue;
      yield "X";
      failures.push(d);
      if (++count === 20) { yield "\n"; count = 0; }
    } else if (event.type === "test:summary") {
      yield "\n";
      if (failures.length) {
        let out = "\nFailed tests:\n\n";
        for (const f of failures) {
          out += (f.file ? "test at " + relativeFile(f.file) + ":" + f.line + ":" + f.column + "\n" : "") + __formatSpecLine(Object.assign({}, f, { nesting: 0 }), false) + "\n";
          const err = errorOf(f);
          if (err !== undefined) out += formatErrorText(err, "  ") + "\n";
          out += "\n";
        }
        yield out;
      }
    }
  }
}

const xmlEscape = (s) => String(s).replace(/&/g, "&amp;").replace(/"/g, "&quot;").replace(/</g, "&lt;").replace(/>/g, "&gt;");

export async function* junit(source) {
  yield '<?xml version="1.0" encoding="utf-8"?>\n<testsuites>\n';
  const stack = [];
  for await (const event of source) {
    const d = event.data || {};
    if (event.type === "test:start") {
      stack.push({ d, out: "" });
    } else if (event.type === "test:pass" || event.type === "test:fail") {
      const me = stack.pop() || { out: "" };
      const nesting = d.nesting || 0;
      const indent = "\t".repeat(nesting + 1);
      const time = (d.details.duration_ms / 1000).toFixed(6);
      let node;
      if (d.details.type === "suite") {
        node = indent + '<testsuite name="' + xmlEscape(d.name) + '" time="' + time + '">\n' + me.out + indent + "</testsuite>\n";
      } else {
        node = indent + '<testcase name="' + xmlEscape(d.name) + '" time="' + time + '" classname="test"';
        if (d.skip) node += ">\n" + indent + "\t<skipped message=\"" + xmlEscape(typeof d.skip === "string" ? d.skip : "SKIP") + "\"/>\n" + indent + "</testcase>\n";
        else if (event.type === "test:fail") {
          const err = errorOf(d);
          node += ">\n" + indent + "\t<failure type=\"" + xmlEscape((err && err.failureType) || "testCodeFailure") + "\" message=\"" + xmlEscape(err ? err.message : "") + "\">" + xmlEscape(err ? formatErrorText(err, "") : "") + "</failure>\n" + indent + "</testcase>\n";
        } else node += "/>\n";
        node += me.out;
      }
      if (stack.length) stack[stack.length - 1].out += node; else yield node;
    }
  }
  yield "</testsuites>\n";
}

export async function* lcov(source) {
  for await (const event of source) { /* no coverage data is collected */ }
}

export default { spec, tap, dot, junit, lcov };
