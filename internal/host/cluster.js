// node:cluster. The primary and its workers speak Node's own protocol:
// internal messages {cmd: "NODE_CLUSTER", act, seq} on the IPC channel, of
// which some are answered by one with `ack`. A worker's server asks the
// primary for its handle ("queryServer"). With round-robin scheduling the
// primary listens and deals out connections ("newconn"); otherwise, and for
// UDP, the listening socket itself is shared.
import EventEmitter from "events";
import net from "net";
import path from "path";
import { fork as forkProcess } from "child_process";
import { codes } from "noderati-internal:errors";

const SCHED_NONE = 1;
const SCHED_RR = 2;
const isWorker = Object.hasOwn(process.env, "NODE_UNIQUE_ID");
const cluster = new EventEmitter();
const { nextTick } = process;

function Worker(options) {
  if (!(this instanceof Worker)) return new Worker(options);
  EventEmitter.call(this);
  if (options === null || typeof options !== "object") options = {};
  this.exitedAfterDisconnect = undefined;
  this.state = options.state || "none";
  this.id = options.id | 0;
  if (options.process) {
    this.process = options.process;
    this.process.on("error", (code, signal) => this.emit("error", code, signal));
    this.process.on("message", (message, handle) => this.emit("message", message, handle));
  }
}
Object.setPrototypeOf(Worker.prototype, EventEmitter.prototype);
Object.setPrototypeOf(Worker, EventEmitter);
Worker.prototype.kill = function() { Reflect.apply(this.destroy, this, arguments); };
Worker.prototype.send = function() { return Reflect.apply(this.process.send, this.process, arguments); };
Worker.prototype.isDead = function() { return this.process.exitCode != null || this.process.signalCode != null; };
Worker.prototype.isConnected = function() { return this.process.connected; };

// ---- messages ----------------------------------------------------------

const answers = new Map(); // seq -> what to do with the answer
let seq = 0;

function sendInternal(target, message, handle, onAnswer) {
  if (!target.connected) return false;
  message = { cmd: "NODE_CLUSTER", ...message, seq };
  if (onAnswer) answers.set(seq, onAnswer);
  seq++;
  return target.send(message, handle);
}

function receiveInternal(target, handler) {
  target.on("internalMessage", (message, handle) => {
    if (message.cmd !== "NODE_CLUSTER") return;
    const answer = message.ack === undefined ? undefined : answers.get(message.ack);
    if (answer !== undefined) {
      answers.delete(message.ack);
      answer(message, handle);
    } else {
      handler(message, handle);
    }
  });
}

cluster.isWorker = isWorker;
cluster.isMaster = !isWorker;
cluster.isPrimary = !isWorker;
cluster.Worker = Worker;

if (isWorker) setUpWorkerSide();
else setUpPrimarySide();

// ---- the primary -------------------------------------------------------

function setUpPrimarySide() {
  const handles = new Map(); // key -> SharedHandle or RoundRobinHandle
  const allGone = new EventEmitter(); // 'disconnect': no workers are left
  let ids = 0;
  let initialized = false;

  cluster.workers = {};
  cluster.settings = {};
  cluster.SCHED_NONE = SCHED_NONE;
  cluster.SCHED_RR = SCHED_RR;
  const wanted = process.env.NODE_CLUSTER_SCHED_POLICY;
  cluster.schedulingPolicy = wanted === "none" || (wanted !== "rr" && process.platform === "win32") ? SCHED_NONE : SCHED_RR;
  let policy = cluster.schedulingPolicy;

  cluster.setupPrimary = function(options) {
    const settings = {
      args: process.argv.slice(2),
      exec: process.argv[1],
      execArgv: process.execArgv,
      silent: false,
      ...cluster.settings,
      ...options,
    };
    cluster.settings = settings;
    if (!initialized) {
      initialized = true;
      policy = cluster.schedulingPolicy; // what counts is its value now
      if (policy !== SCHED_NONE && policy !== SCHED_RR) {
        throw new (process.getBuiltinModule("assert").AssertionError)({
          message: "Bad cluster.schedulingPolicy: " + policy, actual: false, expected: true, operator: "==" });
      }
    }
    nextTick(() => cluster.emit("setup", settings));
  };
  cluster.setupMaster = cluster.setupPrimary;

  cluster.fork = function(env) {
    cluster.setupPrimary();
    const id = ++ids;
    const { settings } = cluster;
    if (settings.inspectPort === null) throw new codes.ERR_SOCKET_BAD_PORT("Port", null, true);
    const worker = new Worker({
      id,
      process: forkProcess(settings.exec, settings.args, {
        cwd: settings.cwd,
        env: { ...process.env, ...env, NODE_UNIQUE_ID: `${id}` },
        serialization: settings.serialization,
        silent: settings.silent,
        windowsHide: settings.windowsHide,
        execArgv: [...settings.execArgv],
        stdio: settings.stdio,
        gid: settings.gid,
        uid: settings.uid,
      }),
    });
    worker.on("message", (message, handle) => cluster.emit("message", worker, message, handle));

    // The worker stays in cluster.workers until it has both disconnected and
    // exited, in whichever order.
    worker.process.once("exit", (exitCode, signalCode) => {
      if (!worker.isConnected()) {
        dropHandles(worker);
        dropWorker(worker);
      }
      worker.exitedAfterDisconnect = !!worker.exitedAfterDisconnect;
      worker.state = "dead";
      worker.emit("exit", exitCode, signalCode);
      cluster.emit("exit", worker, exitCode, signalCode);
    });
    worker.process.once("disconnect", () => {
      dropHandles(worker);
      if (worker.isDead()) dropWorker(worker);
      worker.exitedAfterDisconnect = !!worker.exitedAfterDisconnect;
      worker.state = "disconnected";
      worker.emit("disconnect");
      cluster.emit("disconnect", worker);
    });
    receiveInternal(worker.process, (message) => {
      if (Object.hasOwn(actions, message.act)) actions[message.act](worker, message);
    });
    nextTick(() => cluster.emit("fork", worker));
    cluster.workers[id] = worker;
    return worker;
  };

  cluster.disconnect = function(callback) {
    const workers = Object.values(cluster.workers);
    if (workers.length === 0) nextTick(() => allGone.emit("disconnect"));
    for (const worker of workers) {
      if (worker.isConnected()) worker.disconnect();
    }
    if (typeof callback === "function") allGone.once("disconnect", callback);
  };

  function dropWorker(worker) {
    delete cluster.workers[worker.id];
    if (Object.keys(cluster.workers).length === 0) allGone.emit("disconnect");
  }
  function dropHandles(worker) {
    for (const [key, handle] of handles) {
      if (handle.remove(worker)) handles.delete(key);
    }
  }

  Worker.prototype.disconnect = function() {
    this.exitedAfterDisconnect = true;
    sendInternal(this.process, { act: "disconnect" });
    dropHandles(this);
    dropWorker(this);
    return this;
  };
  Worker.prototype.destroy = function(signal) { this.process.kill(signal || "SIGTERM"); };

  // What a worker can ask or say.
  const actions = {
    online(worker) {
      worker.state = "online";
      worker.emit("online");
      cluster.emit("online", worker);
    },
    exitedAfterDisconnect(worker, message) {
      worker.exitedAfterDisconnect = true;
      sendInternal(worker.process, { ack: message.seq });
    },
    listening(worker, message) {
      const info = { addressType: message.addressType, address: message.address, port: message.port, fd: message.fd };
      worker.state = "listening";
      worker.emit("listening", info);
      cluster.emit("listening", worker, info);
    },
    close(worker, { key }) {
      const handle = handles.get(key);
      if (handle && handle.remove(worker)) handles.delete(key);
    },
    queryServer(worker, message) {
      if (worker.exitedAfterDisconnect) return; // it is on its way out
      const { address: given, port, addressType, fd, index } = message;
      const key = [given, port, addressType, fd, index].join(":");
      let handle = handles.get(key);
      if (handle === undefined) {
        let address = given;
        // A socket's path may have only about 100 bytes: take the shorter one.
        if (port < 0 && typeof address === "string" && process.platform !== "win32") {
          const relative = path.relative(process.cwd(), address);
          if (relative.length <= address.length) address = relative;
        }
        const udp = addressType === "udp4" || addressType === "udp6";
        handle = policy !== SCHED_RR || udp ?
          new SharedHandle(address, message, udp) : new RoundRobinHandle(key, address, message);
        handles.set(key, handle);
      }
      handle.data ||= message.data;
      handle.add(worker, (errno, reply, passed) => {
        const { data } = handle;
        if (errno && handles.get(key) === handle) handles.delete(key); // the next worker may try again
        sendInternal(worker.process, { errno, key, ack: message.seq, data, ...reply }, passed);
      });
    },
  };

  function dgramHandle(...args) {
    process.getBuiltinModule("dgram");
    return globalThis.__noderatiNetInternals.createDgramHandle(...args);
  }

  // SharedHandle: every worker gets the socket itself and accepts on it.
  class SharedHandle {
    constructor(address, { port, addressType, fd, flags, backlog }, udp) {
      this.workers = new Set();
      this.handle = null;
      this.errno = 0;
      const made = udp ? dgramHandle(address, port, addressType, fd, flags) :
        net._createServerHandle(address, port, addressType, fd, flags, backlog);
      if (typeof made === "number") this.errno = made;
      else this.handle = made;
    }
    add(worker, reply) {
      this.workers.add(worker.id);
      reply(this.errno, null, this.handle);
    }
    remove(worker) {
      if (!this.workers.delete(worker.id) || this.workers.size > 0) return false;
      if (this.handle !== null) this.handle.close();
      return true;
    }
  }

  // RoundRobinHandle: the primary accepts, and gives each connection to the
  // worker that has been idle the longest.
  class RoundRobinHandle {
    constructor(key, address, { port, fd, flags, backlog, readableAll, writableAll }) {
      this.key = key;
      this.all = new Map();
      this.idle = new Map(); // in the order they became so
      this.connections = [];
      this.handle = null;
      const server = this.server = net.createServer();
      if (fd >= 0) server.listen({ fd, backlog });
      else if (port >= 0) server.listen({ port, host: address, ipv6Only: Boolean(flags & 1), backlog });
      else server.listen({ path: address, backlog, readableAll, writableAll });
      server.once("listening", () => {
        this.handle = server._handle;
        this.handle.onconnection = (connection) => this.distribute(connection);
        server._handle = null;
        this.server = null;
      });
    }
    add(worker, reply) {
      this.all.set(worker.id, worker);
      const listening = () => {
        reply(0, typeof this.handle.getsockname().port === "number" ? { sockname: this.handle.getsockname() } : null);
        this.handOff(worker); // connections may be waiting already
      };
      if (this.server === null) return listening();
      this.server.once("listening", listening);
      this.server.once("error", (err) => reply(err.errno, null));
    }
    remove(worker) {
      if (!this.all.delete(worker.id)) return false;
      this.idle.delete(worker.id);
      if (this.all.size > 0) return false;
      for (const connection of this.connections.splice(0)) connection.close();
      if (this.handle !== null) this.handle.close();
      else if (this.server !== null) this.server.close();
      this.handle = null;
      return true;
    }
    distribute(connection) {
      this.connections.push(connection);
      for (const [id, worker] of this.idle) {
        this.idle.delete(id);
        this.handOff(worker);
        break;
      }
    }
    handOff(worker) {
      if (!this.all.has(worker.id)) return;
      const connection = this.connections.shift();
      if (connection === undefined) {
        this.idle.set(worker.id, worker);
        return;
      }
      sendInternal(worker.process, { act: "newconn", key: this.key }, connection, (reply) => {
        if (reply.accepted) connection.close();
        else if (this.handle === null) connection.close();
        else this.distribute(connection); // that worker is closing: another one
        this.handOff(worker);
      });
    }
  }
}

// ---- a worker ----------------------------------------------------------

function setUpWorkerSide() {
  const handles = new Map(); // key -> the handle of a server here
  const indexes = new Map(); // address -> servers here that asked for it
  const send = (message, onAnswer) => sendInternal(process, message, undefined, onAnswer);
  cluster.worker = null;

  cluster._setupWorker = function() {
    const worker = new Worker({ id: process.env.NODE_UNIQUE_ID, process, state: "online" });
    cluster.worker = worker;
    process.once("disconnect", () => {
      worker.emit("disconnect");
      // Not on purpose: the primary is gone, and so is the reason to live.
      if (!worker.exitedAfterDisconnect) process.exit(0);
    });
    receiveInternal(process, (message, handle) => {
      if (message.act === "newconn") onConnection(message, handle);
      else if (message.act === "disconnect") disconnect(worker, true);
    });
    send({ act: "online" });
  };

  // The servers of net and dgram come here instead of listening. Two servers
  // of one worker on one address must not share a handle, so they differ in
  // `index`; the same index in another worker is the same server.
  cluster._getServer = function(server, options, callback) {
    let { address } = options;
    if (options.port < 0 && typeof address === "string" && process.platform !== "win32") address = path.resolve(address);
    const place = [address, options.port, options.addressType, options.fd].join(":");
    let taken = indexes.get(place);
    if (taken === undefined) indexes.set(place, taken = { next: 0, open: new Set() });
    const index = taken.next++;
    taken.open.add(index);
    const release = () => {
      taken.open.delete(index);
      if (taken.open.size === 0 && indexes.get(place) === taken) indexes.delete(place);
    };

    const message = { act: "queryServer", index, data: null, ...options, address };
    if (server._getServerData) message.data = server._getServerData();
    send(message, (reply, handle) => {
      if (typeof server._setServerData === "function") server._setServerData(reply.data);
      if (reply.errno) {
        release();
        callback(reply.errno, null);
        return;
      }
      if (handle) trackShared(reply.key, handle, release);
      else handle = dealtHandle(reply, release);
      handles.set(reply.key, handle);
      callback(0, handle);
    });
    server.once("listening", () => {
      if (!indexes.has(place)) return; // closed again already
      cluster.worker.state = "listening";
      const bound = server.address();
      send({ ...message, act: "listening", port: (bound && bound.port) || options.port });
    });
  };

  function trackShared(key, handle, release) {
    const { close } = handle;
    handle.close = function(...args) {
      send({ act: "close", key });
      handles.delete(key);
      release();
      handle.close = close;
      return close.apply(handle, args);
    };
  }

  // dealtHandle stands for a server whose connections the primary accepts.
  function dealtHandle({ key, sockname }, release) {
    let open = true;
    let alive = setInterval(() => {}, 2 ** 31 - 1);
    const handle = {
      start() {},
      ref() { if (open && alive === null) alive = setInterval(() => {}, 2 ** 31 - 1); },
      unref() { if (alive !== null) { clearInterval(alive); alive = null; } },
      hasRef() { return alive !== null; },
      close(callback) {
        if (open) {
          handle.unref();
          open = false;
          send({ act: "close", key });
          handles.delete(key);
          release();
        }
        if (typeof callback === "function") setImmediate(callback);
      },
    };
    if (sockname) handle.getsockname = () => ({ ...sockname });
    return handle;
  }

  function onConnection(message, connection) {
    const handle = handles.get(message.key);
    let accepted = handle !== undefined && connection !== undefined;
    const server = accepted && handle[globalThis.__noderatiNetInternals.kOwner];
    if (server && server.maxConnections != null && server._connections >= server.maxConnections) {
      accepted = Boolean(server.dropMaxConnection); // it drops the connection itself
    }
    send({ ack: message.seq, accepted });
    if (accepted) handle.onconnection(connection);
    else if (connection) connection.close();
  }

  function disconnect(worker, primaryAsked) {
    worker.exitedAfterDisconnect = true;
    let waiting = 1;
    const closed = () => {
      if (--waiting > 0) return;
      // The primary has to know that this is on purpose before the channel
      // closes.
      if (primaryAsked) { if (process.connected) process.disconnect(); }
      else send({ act: "exitedAfterDisconnect" }, () => process.disconnect());
    };
    for (const handle of [...handles.values()]) {
      waiting++;
      const owner = handle[globalThis.__noderatiNetInternals.kOwner];
      if (owner) owner.close(closed);
      else handle.close(closed);
    }
    handles.clear();
    closed();
  }

  Worker.prototype.disconnect = function() {
    if (this.state !== "disconnecting" && this.state !== "destroying") {
      this.state = "disconnecting";
      disconnect(this, false);
    }
    return this;
  };
  Worker.prototype.destroy = function() {
    if (this.state === "destroying") return;
    this.exitedAfterDisconnect = true;
    if (!this.isConnected()) process.exit(0);
    this.state = "destroying";
    send({ act: "exitedAfterDisconnect" }, () => process.disconnect());
    process.once("disconnect", () => process.exit(0));
  };
  globalThis.__noderatiNetInternals.clusterWorker = cluster; // for net and dgram
}

export default cluster;
export { Worker, SCHED_NONE, SCHED_RR, isWorker };
export const isPrimary = cluster.isPrimary;
export const isMaster = cluster.isMaster;
export const workers = cluster.workers;
export const settings = cluster.settings;
export const schedulingPolicy = cluster.schedulingPolicy;
export const fork = cluster.fork;
export const setupPrimary = cluster.setupPrimary;
export const setupMaster = cluster.setupMaster;
export const disconnect = cluster.disconnect;
