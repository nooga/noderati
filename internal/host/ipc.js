// The IPC channel of child_process.fork() and of a forked process: send(),
// disconnect() and what arrives. ipcChannel (child_process_ipc.go) moves the
// bytes and the descriptors; this module speaks Node's protocol on top of it,
// so either end may be a real Node process.
//
// A handle travels as {cmd: "NODE_HANDLE", type, msg} with its descriptor
// attached. The receiver answers NODE_HANDLE_ACK; until then the sender keeps
// its own copy open and queues everything else it is asked to send.
// Messages whose cmd starts with "NODE_" are 'internalMessage' events.
import EventEmitter from "events";
import { codes } from "noderati-internal:errors";

const { ERR_INVALID_ARG_TYPE, ERR_MISSING_ARGS } = codes;
const { nextTick } = process;
const builtin = process.getBuiltinModule;
const MAX_RETRANSMISSIONS = 3;
const MAX_QUEUED = 128 * 1024;

function codedError(Base, code, message) {
  const err = new Base(message);
  Object.defineProperty(err, "code", { value: code, enumerable: true, writable: true, configurable: true });
  err.stack = String(err.stack).replace(/^\w*Error/, `$& [${code}]`);
  return err;
}

const isInternal = (message) => message !== null && typeof message === "object" &&
  typeof message.cmd === "string" && message.cmd.length > 5 && message.cmd.startsWith("NODE_");

// ---- sockets of a server that were sent to another process -------------
// The server still counts them: it asks the process that has them, by the
// server's connection key.

// SentSockets is one entry of server._workers: the sockets of one server that
// one child has.
class SentSockets extends EventEmitter {
  constructor(target, key) {
    super();
    this.target = target;
    this.key = key;
    target.once("exit", () => this.emit("exit", this));
  }
  _ask(message, reply, swallowErrors, callback) {
    const { target, key } = this;
    let asked = true;
    const done = (err, answer) => {
      if (!asked) return;
      asked = false;
      target.removeListener("internalMessage", onReply);
      target.removeListener("disconnect", onGone);
      callback(err, answer);
    };
    const onGone = () => done(codedError(Error, "ERR_CHILD_CLOSED_BEFORE_REPLY", "Child closed before reply received"));
    const onReply = (answer) => { if (answer.cmd === reply && answer.key === key) done(null, answer); };
    if (!target.connected) return onGone();
    target._send({ cmd: message, key }, undefined, swallowErrors);
    target.once("disconnect", onGone);
    target.on("internalMessage", onReply);
  }
  close(callback) { this._ask("NODE_SOCKET_NOTIFY_CLOSE", "NODE_SOCKET_ALL_CLOSED", true, callback); }
  getConnections(callback) {
    this._ask("NODE_SOCKET_GET_COUNT", "NODE_SOCKET_COUNT", false, (err, answer) => callback(err, answer && answer.count));
  }
}

// ReceivedSockets counts the sockets of one server that arrived here.
class ReceivedSockets {
  constructor(target, key) {
    this.target = target;
    this.key = key;
    this.count = 0;
    this.closing = false;
    target.on("internalMessage", (message) => {
      if (message.key !== key) return;
      if (message.cmd === "NODE_SOCKET_NOTIFY_CLOSE") {
        this.closing = true;
        this._reportIfEmpty();
      } else if (message.cmd === "NODE_SOCKET_GET_COUNT" && target.connected) {
        target._send({ cmd: "NODE_SOCKET_COUNT", key, count: this.count });
      }
    });
  }
  _reportIfEmpty() {
    if (!this.closing || this.count > 0) return;
    this.closing = false;
    if (this.target.connected) this.target._send({ cmd: "NODE_SOCKET_ALL_CLOSED", key: this.key }, undefined, true);
  }
  add(socket) {
    this.count++;
    socket.once("close", () => { this.count--; this._reportIfEmpty(); });
  }
}

// ---- what can be sent --------------------------------------------------

const kDgramState = () => globalThis.__noderatiNetInternals.dgramState;

function handleType(handle, link) {
  const net = builtin("net");
  if (handle instanceof net.Socket) return "net.Socket";
  if (handle instanceof net.Server) return "net.Server";
  const kind = link.kindOf(handle);
  if (kind === "udp") return "dgram.Native";
  if (kind) return "net.Native";
  if (handle instanceof builtin("dgram").Socket) return "dgram.Socket";
  throw codedError(TypeError, "ERR_INVALID_HANDLE_TYPE", "This handle type cannot be sent");
}

const conversions = {
  "net.Native": {
    send: (state, message, handle) => handle,
    got: (state, message, handle, emit) => emit(handle),
  },
  "dgram.Native": {
    send: (state, message, handle) => handle,
    got: (state, message, handle, emit) => emit(handle),
  },
  "net.Server": {
    send: (state, message, server) => server._handle,
    got(state, message, handle, emit) {
      const server = new (builtin("net").Server)();
      server.listen(handle, () => emit(server));
    },
  },
  "dgram.Socket": {
    send(state, message, socket) {
      message.dgramType = socket.type;
      return socket[kDgramState()].handle;
    },
    got(state, message, handle, emit) {
      const socket = new (builtin("dgram").Socket)(message.dgramType);
      socket.bind(handle, () => emit(socket));
    },
  },
  "net.Socket": {
    closes: true,
    send(state, message, socket, options) {
      const handle = socket._handle;
      if (!handle) return undefined;
      if (socket.server) {
        message.key = socket.server._connectionKey;
        let sent = state.sent.get(message.key);
        if (!sent) {
          state.sent.set(message.key, sent = new SentSockets(state.target, message.key));
          socket.server._setupWorker(sent);
        }
        if (!options.keepOpen) socket.server._connections--;
      }
      // The socket lets go of its handle, which is closed once it has arrived.
      if (!options.keepOpen) {
        handle.onread = () => {};
        if (handle.release) handle.release();
        socket._handle = null;
        socket.setTimeout(0);
        const internals = globalThis.__noderatiNetInternals;
        if (socket.parser && internals.releaseParser) internals.releaseParser(socket);
      }
      return handle;
    },
    got(state, message, handle, emit) {
      const socket = new (builtin("net").Socket)({ handle, readable: true, writable: true });
      if (message.key) {
        let received = state.received.get(message.key);
        if (!received) state.received.set(message.key, received = new ReceivedSockets(state.target, message.key));
        received.add(socket);
      }
      emit(socket);
    },
  },
};

// ---- the channel -------------------------------------------------------

class Control extends EventEmitter {
  #link;
  #refs = 0;
  #explicit = false;
  constructor(link) {
    super();
    this.#link = link;
  }
  // A forked process is kept alive by its channel only while somebody
  // listens, unless ref() or unref() said otherwise.
  listeners_(count) {
    this.#refs = count;
    if (this.#explicit) return;
    if (count > 0) this.#link.ref();
    else this.#link.unref();
  }
  ref() { this.#explicit = true; this.#link.ref(); }
  unref() { this.#explicit = true; this.#link.unref(); }
  get fd() { return this.#link.fd; }
}
Object.defineProperty(Control.prototype, "listeners_", { enumerable: false });

export function setupChannel(target, link, isChild) {
  const state = { target, sent: new Map(), received: new Map() };
  const waiting = [];      // messages that came before anybody listened
  let queue = null;        // what waits for a NODE_HANDLE_ACK
  let inTransit = null;    // the handle that has been sent and not acknowledged
  let open = true;         // the socket itself, which outlives `connected`
  let finishing = false;

  const control = new Control(link);
  target.channel = control;
  target.connected = true;
  Object.defineProperty(target, "_channel", {
    configurable: true, enumerable: false,
    get() { return target.channel; },
    set(v) { target.channel = v; },
  });
  Object.defineProperty(target, "_handleQueue", { configurable: true, enumerable: false, get() { return queue; } });

  function emitMessage(event, message, handle) {
    if (event === "internalMessage" || target.listenerCount("message") > 0) {
      target.emit(event, message, handle);
      onListenersChanged(); // a once() listener is gone now
    } else {
      waiting.push([message, handle]);
    }
  }
  function handleMessage(message, handle) {
    nextTick(emitMessage, isInternal(message) ? "internalMessage" : "message", message, handle);
  }
  function drainWaiting() {
    if (target.listenerCount("message") === 0) return;
    for (const [message, handle] of waiting.splice(0)) emitMessage("message", message, handle);
  }

  // Listeners are counted by wrapping the methods that change them.
  function onListenersChanged() {
    if (isChild && open) control.listeners_(target.listenerCount("message") + target.listenerCount("disconnect"));
    if (waiting.length > 0) nextTick(drainWaiting);
  }
  for (const name of ["on", "addListener", "once", "prependListener", "prependOnceListener", "off", "removeListener", "removeAllListeners"]) {
    const original = target[name];
    if (typeof original !== "function") continue;
    const wrapped = { [name](...args) {
      const result = original.apply(target, args);
      if (args.length === 0 || args[0] === "message" || args[0] === "disconnect") onListenersChanged();
      return result;
    } }[name];
    Object.defineProperty(target, name, { value: wrapped, writable: true, configurable: true, enumerable: Object.prototype.propertyIsEnumerable.call(target, name) });
  }

  function closeInTransit() {
    const { handle } = inTransit;
    inTransit = null;
    handle.close();
  }

  function onHandleAnswer(message) {
    if (inTransit !== null) {
      if (message.cmd === "NODE_HANDLE_ACK") {
        closeInTransit();
      } else if (inTransit.retransmissions++ === MAX_RETRANSMISSIONS) {
        closeInTransit();
        process.emitWarning("Handle did not reach the receiving process correctly", "SentHandleNotReceivedWarning");
      }
    }
    const queued = queue || [];
    queue = null;
    if (inTransit !== null) {
      // Not received: once more. The handle is ours already.
      const { message: again, handle } = inTransit;
      queue = [];
      link.write(encode(again), handle);
    }
    for (const item of queued) target._send(item.message, item.handle, item.options, item.callback);
    if (!target.connected && open && queue === null) target._disconnect();
  }

  function onHandle(message, handle) {
    if (handle === undefined) {
      target._send({ cmd: "NODE_HANDLE_NACK" }, null, true);
      return;
    }
    target._send({ cmd: "NODE_HANDLE_ACK" }, null, true);
    const conversion = conversions[message.type];
    if (conversion) conversion.got(state, message, handle, (object) => handleMessage(message.msg, object));
    else handle.close();
  }

  target.on("internalMessage", (message, handle) => {
    if (message.cmd === "NODE_HANDLE_ACK" || message.cmd === "NODE_HANDLE_NACK") onHandleAnswer(message);
    else if (message.cmd === "NODE_HANDLE") onHandle(message, handle);
  });

  const encode = (message) => link.advanced ? link.serialize(message) : JSON.stringify(message) + "\n";

  link.onmessage = (data) => {
    if (!open) return;
    const message = link.advanced ? link.deserialize(data) : JSON.parse(data);
    let handle;
    if (isInternal(message) && message.cmd === "NODE_HANDLE") {
      // What the handle is follows from what is said with it.
      const { type, msg } = message;
      let kind = "";
      if (type === "net.Server") kind = "server";
      else if (type === "net.Socket" || (isInternal(msg) && msg.act === "newconn")) kind = "connection";
      else if (type === "dgram.Socket" || type === "dgram.Native") kind = "udp";
      handle = link.takeHandle(kind);
    }
    handleMessage(message, handle);
  };
  link.onend = () => {
    if (!open) return;
    if (target.connected) target.connected = false;
    if (inTransit !== null) closeInTransit();
    finish();
  };

  target.send = function send(message, handle, options, callback) {
    if (typeof handle === "function") {
      callback = handle;
      handle = undefined;
      options = undefined;
    } else if (typeof options === "function") {
      callback = options;
      options = undefined;
    } else if (options !== undefined && (options === null || typeof options !== "object" || Array.isArray(options))) {
      throw new ERR_INVALID_ARG_TYPE("options", "Object", options);
    }
    options = { swallowErrors: false, ...options };
    if (target.connected) return target._send(message, handle, options, callback);
    const err = codedError(Error, "ERR_IPC_CHANNEL_CLOSED", "Channel closed");
    if (typeof callback === "function") nextTick(callback, err);
    else nextTick(() => target.emit("error", err));
    return false;
  };

  target._send = function _send(message, handle, options, callback) {
    if (message === undefined) throw new ERR_MISSING_ARGS("message");
    if (typeof message !== "string" && typeof message !== "object" && typeof message !== "number" && typeof message !== "boolean") {
      throw new ERR_INVALID_ARG_TYPE("message", ["string", "object", "number", "boolean"], message);
    }
    if (typeof options === "boolean") options = { swallowErrors: options };
    options ??= {};

    let conversion;
    if (handle) {
      const type = handleType(handle, link);
      if (queue !== null) {
        queue.push({ callback, handle, options, message });
        return queue.length === 1;
      }
      const wrapped = { cmd: "NODE_HANDLE", type, msg: message };
      conversion = conversions[type];
      handle = conversion.send(state, wrapped, handle, options);
      // Sent before, or closed: the message goes alone.
      if (handle && link.kindOf(handle)) message = wrapped;
      else handle = undefined;
    } else {
      handle = undefined;
      if (queue !== null && !(message && (message.cmd === "NODE_HANDLE_ACK" || message.cmd === "NODE_HANDLE_NACK"))) {
        queue.push({ callback, handle: null, options, message });
        return queue.length === 1;
      }
    }

    const closes = handle !== undefined && conversion.closes && !options.keepOpen;
    const err = link.write(encode(message), handle, typeof callback === "function" ? callback : undefined);
    if (err === undefined) {
      if (handle !== undefined) {
        queue ??= [];
        if (closes) inTransit = { handle, message, retransmissions: 0 };
      }
    } else {
      if (closes) handle.close();
      if (!options.swallowErrors) {
        if (typeof callback === "function") nextTick(callback, err);
        else nextTick(() => target.emit("error", err));
      }
    }
    return link.queued() < MAX_QUEUED;
  };

  target.disconnect = function disconnect() {
    if (!target.connected) {
      const err = codedError(Error, "ERR_IPC_DISCONNECTED", "IPC channel is already disconnected");
      if (target.listenerCount("error") === 0) throw err;
      target.emit("error", err);
      return;
    }
    target.connected = false;
    // With a handle on its way, the acknowledgement comes first.
    if (queue === null) target._disconnect();
  };

  function finish() {
    if (!open) return;
    open = false;
    target.channel = null;
    link.close();
    nextTick(() => target.emit("disconnect"));
  }

  target._disconnect = function _disconnect() {
    if (finishing || !open) return;
    finishing = true;
    if (inTransit !== null) closeInTransit();
    // The rest of a message that is being read is waited for.
    if (link.buffering()) {
      target.once("message", finish);
      target.once("internalMessage", finish);
      return;
    }
    nextTick(finish);
  };

  for (const name of ["_send", "_disconnect"]) Object.defineProperty(target, name, { enumerable: false });
  if (isChild) control.listeners_(0);
}

// A process that cluster.fork() started knows itself by NODE_UNIQUE_ID, which
// its own children must not inherit.
export function startClusterWorker() {
  if (!process.argv[1] || !Object.hasOwn(process.env, "NODE_UNIQUE_ID")) return;
  builtin("cluster")._setupWorker();
  delete process.env.NODE_UNIQUE_ID;
}
