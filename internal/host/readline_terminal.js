// Terminal mode for node:readline: decoding input into keypresses, and the
// line editor an Interface with terminal: true runs on them (cursor
// movement, deletion, history, tab completion). The line is assumed to fit
// on one screen row.
import { StringDecoder } from "node:string_decoder";

const kDecoder = Symbol("keypress decoder");

// Escape sequences, without the leading ESC, to key names.
const escapes = {
  "[A": "up", "[B": "down", "[C": "right", "[D": "left", "OA": "up", "OB": "down", "OC": "right", "OD": "left",
  "[H": "home", "[F": "end", "OH": "home", "OF": "end", "[1~": "home", "[4~": "end", "[3~": "delete",
  "[5~": "pageup", "[6~": "pagedown", "[Z": "tab",
};

function keyFor(ch) {
  const key = { sequence: ch, name: undefined, ctrl: false, meta: false, shift: false };
  const code = ch.charCodeAt(0);
  if (ch === "\r") key.name = "return";
  else if (ch === "\n") key.name = "enter";
  else if (ch === "\t") key.name = "tab";
  else if (ch === "\b" || code === 127) key.name = "backspace";
  else if (ch === "\x1b") key.name = "escape";
  else if (code >= 1 && code <= 26) {
    key.name = String.fromCharCode(code + 96);
    key.ctrl = true;
  } else if (/^[0-9a-zA-Z]$/.test(ch)) {
    key.name = ch.toLowerCase();
    key.shift = ch !== key.name;
  } else if (ch === " ") key.name = "space";
  return key;
}

export function decodeKeys(string) {
  const keys = [];
  for (let i = 0; i < string.length;) {
    if (string[i] === "\x1b" && i + 1 < string.length) {
      const match = /^(\[[0-9;]*[~A-Za-z]|O[A-Za-z])/.exec(string.slice(i + 1, i + 9));
      if (match) {
        const sequence = "\x1b" + match[0];
        const key = { sequence, name: escapes[match[0]], ctrl: false, meta: false, shift: match[0] === "[Z" };
        keys.push([undefined, key]);
        i += sequence.length;
        continue;
      }
    }
    const ch = String.fromCodePoint(string.codePointAt(i));
    const key = keyFor(ch);
    keys.push([ch, key]);
    i += ch.length;
  }
  return keys;
}

export function emitKeypressEvents(stream) {
  if (!stream || stream[kDecoder]) return;
  const decoder = new StringDecoder("utf8");
  Object.defineProperty(stream, kDecoder, { value: decoder, configurable: true });
  stream.on("data", (data) => {
    if (stream.listenerCount("keypress") === 0) return;
    for (const [s, key] of decodeKeys(typeof data === "string" ? data : decoder.write(data))) {
      stream.emit("keypress", s, key);
    }
  });
}

const stripAnsi = (s) => s.replace(/\x1b\[[0-9;]*m/g, "");

function commonPrefix(strings) {
  if (strings.length === 0) return "";
  let prefix = strings[0];
  for (const s of strings) {
    while (!s.startsWith(prefix)) prefix = prefix.slice(0, -1);
  }
  return prefix;
}

export const terminalMethods = {
  _refreshLine() {
    const column = stripAnsi(this._prompt).length + this.cursor;
    this._writeToOutput("\x1b[1G");
    this._writeToOutput("\x1b[0J");
    const text = this._prompt + this.line;
    this._writeToOutput(text);
    // A line ending exactly at the edge needs the cursor pushed onto the next.
    if (stripAnsi(text).length % (this.output?.columns || Infinity) === 0) this._writeToOutput(" ");
    this._writeToOutput("\x1b[" + (column + 1) + "G");
  },

  _insertString(s) {
    if (!s) return;
    if (this.cursor < this.line.length) {
      this.line = this.line.slice(0, this.cursor) + s + this.line.slice(this.cursor);
      this.cursor += s.length;
      this._refreshLine();
    } else {
      this.line += s;
      this.cursor += s.length;
      this._writeToOutput(s);
    }
  },

  _setLine(line, cursor = line.length) {
    this.line = line;
    this.cursor = cursor;
    this._refreshLine();
  },

  _addHistory(line) {
    if (this.historySize === 0 || line.trim() === "") return;
    // A multiline entry is kept newest line first, joined with \r.
    const entry = line.includes("\n") ? line.split("\n").reverse().join("\r") : line;
    if (this.history[0] !== entry) {
      if (this.removeHistoryDuplicates) {
        const at = this.history.indexOf(entry);
        if (at !== -1) this.history.splice(at, 1);
      }
      this.history.unshift(entry);
      if (this.history.length > this.historySize) this.history.pop();
    }
    this.emit("history", this.history);
  },

  // _historyStep moves through the entries that start with what had been
  // typed when navigation began.
  _historyStep(step) {
    if (this.historyIndex === -1) {
      if (step < 0) return;
      this._historyPrefix = this.line;
    }
    const prefix = this._historyPrefix;
    let index = this.historyIndex + step;
    const text = (entry) => entry.split("\r").reverse().join("\n");
    while (index >= 0 && index < this.history.length) {
      const line = text(this.history[index]);
      if (line.startsWith(prefix) && line !== this.line) break;
      index += step;
    }
    if (index >= this.history.length) return;
    this.historyIndex = Math.max(index, -1);
    this._setLine(this.historyIndex === -1 ? prefix : text(this.history[this.historyIndex]));
  },

  _submitLine() {
    const line = this.line;
    this._addHistory(line);
    this.historyIndex = -1;
    this.cursor = line.length;
    this._writeToOutput("\r\n");
    this.line = "";
    this.cursor = 0;
    this._onLine(line);
  },

  _tabComplete(lastWasTab) {
    const before = this.line.slice(0, this.cursor);
    this.completer(before, (err, result) => {
      if (err) {
        this._writeToOutput("Tab completion error: " + (err.stack || err));
        return;
      }
      const [completions, completeOn] = result;
      if (!completions || completions.length === 0) return;
      const entries = completions.filter((c) => c !== "");
      const prefix = commonPrefix(entries);
      if (prefix.startsWith(completeOn) && prefix.length > completeOn.length) {
        this._insertString(prefix.slice(completeOn.length));
      } else if (!prefix.startsWith(completeOn)) {
        this._setLine(this.line.slice(0, this.cursor - completeOn.length) + prefix + this.line.slice(this.cursor),
          this.cursor - completeOn.length + prefix.length);
      } else if (lastWasTab) {
        this._writeToOutput("\r\n" + completions.join("\r\n") + "\r\n");
        this._refreshLine();
      }
    });
  },

  _ttyWrite(s, key) {
    key = key || {};
    const lastWasTab = this._lastWasTab;
    this._lastWasTab = false;
    const sawReturn = this._sawReturnKey;
    this._sawReturnKey = false;
    const del = (from, to) => {
      if (from === to) return;
      this.line = this.line.slice(0, from) + this.line.slice(to);
      this.cursor = from;
      this._refreshLine();
    };
    const move = (to) => {
      to = Math.min(Math.max(to, 0), this.line.length);
      if (to === this.cursor) return;
      this.cursor = to;
      this._refreshLine();
    };
    const wordStart = () => this.cursor - /\s*\S*$/.exec(this.line.slice(0, this.cursor))[0].length;
    const deleteRight = () => {
      if (this.cursor < this.line.length) del(this.cursor, this.cursor + 1);
    };
    if (key.ctrl) {
      switch (key.name) {
        case "c":
          if (this.listenerCount("SIGINT") > 0) this.emit("SIGINT");
          else this.close();
          return;
        case "d":
          if (this.line.length === 0) this.close();
          else deleteRight();
          return;
        case "h": return del(Math.max(this.cursor - 1, 0), this.cursor);
        case "u": return del(0, this.cursor);
        case "k": return del(this.cursor, this.line.length);
        case "w": return del(wordStart(), this.cursor);
        case "a": return move(0);
        case "e": return move(this.line.length);
        case "b": return move(this.cursor - 1);
        case "f": return move(this.cursor + 1);
        case "p": return this._historyStep(1);
        case "n": return this._historyStep(-1);
        case "l":
          this._writeToOutput("\x1b[1;1H\x1b[0J");
          this._refreshLine();
          return;
      }
    }
    switch (key.name) {
      case "return":
        this._sawReturnKey = true;
        return this._submitLine();
      case "enter":
        if (sawReturn) return;
        return this._submitLine();
      case "tab":
        if (typeof this.completer === "function" && !key.shift) {
          this._lastWasTab = true;
          return this._tabComplete(lastWasTab);
        }
        return this._insertString("\t");
      case "backspace": return del(Math.max(this.cursor - 1, 0), this.cursor);
      case "delete": return deleteRight();
      case "left": return move(this.cursor - 1);
      case "right": return move(this.cursor + 1);
      case "home": return move(0);
      case "end": return move(this.line.length);
      case "up": return this._historyStep(1);
      case "down": return this._historyStep(-1);
      case "escape": return;
    }
    if (typeof s === "string" && s) {
      // Text written in one piece: each line of it is submitted.
      const lines = s.split(/\r\n|\n|\r/);
      for (let i = 0; i < lines.length; i++) {
        if (i > 0) this._submitLine();
        this._insertString(lines[i]);
      }
    }
  },
};
