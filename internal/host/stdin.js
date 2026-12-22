// process.stdin: a Readable over file descriptor 0. The host does the
// reading (stdin.go); this side maps the stream's state onto it, so that
// input is only taken while somebody consumes it, and a paused or unused
// stdin does not keep the process alive.
import { Readable } from "node:stream";

// kind is "tty", "pipe" (or a socket), or "file" (or a device).
// Turns obj, the object process.stdin already is, into the stream.
export function upgradeStdin(obj, binding, kind) {
  const isTTY = kind === "tty";
  const onChunk = (chunk, code, message) => {
    if (code !== undefined) {
      const err = new Error(code + ": " + message + ", read");
      err.code = code;
      err.syscall = "read";
      stdin.destroy(err);
    } else {
      stdin.push(chunk);
    }
  };

  // The accessors that led here give way to the stream's own members.
  for (const key of Reflect.ownKeys(obj)) {
    if (Object.getOwnPropertyDescriptor(obj, key).get !== undefined) delete obj[key];
  }
  const stdin = obj;
  Object.setPrototypeOf(stdin, Readable.prototype);
  Readable.call(stdin, {
    highWaterMark: isTTY ? 0 : 64 * 1024,
    // Node leaves a file or a device open after its end.
    autoDestroy: kind !== "file",
    read() {
      binding.read(onChunk);
    },
    destroy(err, callback) {
      binding.close();
      callback(err);
    },
  });

  // Node only has isRaw and setRawMode on a terminal.
  if (isTTY) {
    stdin.isRaw = false;
    stdin.setRawMode = function setRawMode(mode) {
      const err = binding.setRawMode(!!mode);
      if (err !== undefined) this.emit("error", new Error("setRawMode " + err));
      else this.isRaw = !!mode;
      return this;
    };
  }
  stdin.ref = function ref() {
    binding.ref();
    return this;
  };
  stdin.unref = function unref() {
    binding.unref();
    return this;
  };

  // A paused stdin stops taking input, terminal or pipe, as Node's does
  // (getStdin in lib/internal/bootstrap/switches/is_main_thread.js), so
  // that it does not keep the process alive and a child sharing the
  // terminal or the pipe gets what comes next. As there, the stream is no
  // longer marked as reading, so the next read() starts the reader again.
  // A 'readable' listener doesn't change that: Node stops its reader then
  // too.
  stdin.on("pause", () => {
    process.nextTick(() => {
      if (!stdin.readableFlowing) {
        stdin._readableState.reading = false;
        binding.stop();
      }
    });
  });
  stdin.on("resume", () => binding.start());
  stdin.on("newListener", (event) => {
    if (event === "readable") binding.start();
  });
}
