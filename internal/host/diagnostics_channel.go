package host

// diagnosticsChannelShim implements Node's node:diagnostics_channel API.
// Real packages (lru-cache's node build is what surfaced this) probe for
// it defensively for optional instrumentation — channel()/hasSubscribers/
// publish()/tracingChannel(). Since this module has no real subscribers
// wired up anywhere in noderati, the important behavioral contract is
// just that hasSubscribers stays false and every trace*/publish call is
// a correct no-op that still runs the wrapped function and returns its
// result — not that any of this actually delivers diagnostics anywhere.
//
// Written as a pure JS shim (not a Go native module) because
// tracingChannel's trace* methods take a JS callback as their first
// argument, and paserati's ModuleBuilder.Function can't currently
// receive a raw JS function value through a vm.Value-typed Go parameter
// (see https://github.com/nooga/paserati/issues/162) — there's nothing
// here that needs real Go-side capability anyway.
const diagnosticsChannelShim = `import { codes } from "noderati-internal:errors";
import { validateFunction } from "noderati-internal:validators";

const { ERR_INVALID_ARG_TYPE } = codes;

class Channel {
  constructor(name) {
    this.name = name;
    this._subscribers = [];
  }
  // Node's: a prototype check, so a non-object throws as
  // Object.getPrototypeOf does (tracingChannel({}) relies on it).
  static [Symbol.hasInstance](instance) {
    return Object.getPrototypeOf(instance) === Channel.prototype;
  }
  get hasSubscribers() {
    return this._subscribers.length > 0;
  }
  publish(message) {
    for (const fn of this._subscribers.slice()) {
      try {
        fn(message, this.name);
      } catch {
        // A subscriber throwing must not break the publisher.
      }
    }
  }
  subscribe(onMessage) {
    validateFunction(onMessage, "subscription");
    this._subscribers.push(onMessage);
  }
  unsubscribe(onMessage) {
    const i = this._subscribers.indexOf(onMessage);
    if (i === -1) return false;
    this._subscribers.splice(i, 1);
    return true;
  }
  // bindStore ties an AsyncLocalStorage to the channel: runStores and
  // withStoreScope enter it with transform(message) while publishing.
  bindStore(store, transform) {
    if (!this._stores) this._stores = new Map();
    this._stores.set(store, transform);
  }
  unbindStore(store) {
    if (!this._stores || !this._stores.has(store)) return false;
    this._stores.delete(store);
    return true;
  }
  runStores(data, fn, thisArg, ...args) {
    let run = () => {
      this.publish(data);
      return fn.apply(thisArg, args);
    };
    if (this._stores) {
      for (const [store, transform] of this._stores) {
        const next = run;
        run = () => {
          let value = data;
          if (typeof transform === "function") {
            try {
              value = transform(data);
            } catch (err) {
              process.nextTick(() => { throw err; });
              return next();
            }
          }
          return store.run(value, next);
        };
      }
    }
    return run();
  }
  withStoreScope(data) {
    return new RunStoresScope(this, data);
  }
}

class RunStoresScope {
  constructor(channel, data) {
    this._restore = [];
    if (channel._stores) {
      for (const [store, transform] of channel._stores) {
        this._restore.push([store, store.getStore()]);
        let value = data;
        if (typeof transform === "function") {
          try {
            value = transform(data);
          } catch (err) {
            process.nextTick(() => { throw err; });
            continue;
          }
        }
        store.enterWith(value);
      }
    }
    channel.publish(data);
  }
  [Symbol.dispose]() {
    for (const [store, prev] of this._restore.reverse()) store.enterWith(prev);
    this._restore = [];
  }
}

const channels = new Map();

export function channel(name) {
  let ch = channels.get(name);
  if (!ch) {
    if (typeof name !== "string" && typeof name !== "symbol") {
      throw new ERR_INVALID_ARG_TYPE("channel", ["string", "symbol"], name);
    }
    ch = new Channel(name);
    channels.set(name, ch);
  }
  return ch;
}

export function hasSubscribers(name) {
  return channel(name).hasSubscribers;
}

export function subscribe(name, onMessage) {
  channel(name).subscribe(onMessage);
}

export function unsubscribe(name, onMessage) {
  return channel(name).unsubscribe(onMessage);
}

const TRACE_EVENTS = ["start", "end", "asyncStart", "asyncEnd", "error"];

// channelFromMap and assertChannel as in Node's lib/diagnostics_channel.js.
function channelFromMap(nameOrChannels, name, className) {
  if (typeof nameOrChannels === "string") {
    return channel("tracing:" + nameOrChannels + ":" + name);
  }
  if (typeof nameOrChannels === "object" && nameOrChannels !== null) {
    const ch = nameOrChannels[name];
    if (!(ch instanceof Channel)) {
      throw new ERR_INVALID_ARG_TYPE("nameOrChannels." + name, ["Channel"], ch);
    }
    return ch;
  }
  throw new ERR_INVALID_ARG_TYPE("nameOrChannels", ["string", "object", className], nameOrChannels);
}

class TracingChannel {
  constructor(nameOrChannels) {
    for (const key of TRACE_EVENTS) {
      this[key] = channelFromMap(nameOrChannels, key, "TracingChannel");
    }
  }
  get hasSubscribers() {
    return TRACE_EVENTS.some((key) => this[key].hasSubscribers);
  }
  subscribe(handlers) {
    for (const key of TRACE_EVENTS) {
      if (handlers[key]) this[key].subscribe(handlers[key]);
    }
  }
  unsubscribe(handlers) {
    for (const key of TRACE_EVENTS) {
      if (handlers[key]) this[key].unsubscribe(handlers[key]);
    }
  }
  traceSync(fn, context = {}, thisArg, ...args) {
    if (!this.hasSubscribers) return fn.apply(thisArg, args);
    this.start.publish(context);
    try {
      const result = fn.apply(thisArg, args);
      context.result = result;
      return result;
    } catch (err) {
      context.error = err;
      this.error.publish(context);
      throw err;
    } finally {
      this.end.publish(context);
    }
  }
  tracePromise(fn, context = {}, thisArg, ...args) {
    this.start.publish(context);
    let promise;
    try {
      promise = fn.apply(thisArg, args);
    } catch (err) {
      context.error = err;
      this.error.publish(context);
      this.end.publish(context);
      throw err;
    }
    this.end.publish(context);
    this.asyncStart.publish(context);
    return Promise.resolve(promise).then(
      (result) => {
        context.result = result;
        this.asyncEnd.publish(context);
        return result;
      },
      (err) => {
        context.error = err;
        this.error.publish(context);
        this.asyncEnd.publish(context);
        throw err;
      }
    );
  }
  traceCallback(fn, position = -1, context = {}, thisArg, ...args) {
    if (!this.hasSubscribers) return fn.apply(thisArg, args);
    const idx = position < 0 ? args.length + position : position;
    const cb = args[idx];
    validateFunction(cb, "callback");
    const argsCopy = args.slice();
    argsCopy[idx] = (err, ...cbArgs) => {
      if (err) {
        context.error = err;
        this.error.publish(context);
      } else {
        context.result = cbArgs.length === 1 ? cbArgs[0] : cbArgs;
      }
      this.asyncStart.publish(context);
      try {
        return cb.apply(this, [err, ...cbArgs]);
      } finally {
        this.asyncEnd.publish(context);
      }
    };
    this.start.publish(context);
    try {
      return fn.apply(thisArg, argsCopy);
    } catch (err) {
      context.error = err;
      this.error.publish(context);
      throw err;
    } finally {
      this.end.publish(context);
    }
  }
}

export function tracingChannel(nameOrChannels) {
  return new TracingChannel(nameOrChannels);
}

// BoundedChannel: a start/end channel pair around a synchronous scope.
class BoundedChannel {
  constructor(nameOrChannels) {
    this.start = channelFromMap(nameOrChannels, "start", "BoundedChannel");
    this.end = channelFromMap(nameOrChannels, "end", "BoundedChannel");
  }
  get hasSubscribers() {
    return this.start.hasSubscribers || this.end.hasSubscribers;
  }
  subscribe(handlers) {
    if (handlers.start) this.start.subscribe(handlers.start);
    if (handlers.end) this.end.subscribe(handlers.end);
  }
  unsubscribe(handlers) {
    let done = true;
    if (handlers.start && !this.start.unsubscribe(handlers.start)) done = false;
    if (handlers.end && !this.end.unsubscribe(handlers.end)) done = false;
    return done;
  }
  withScope(context = {}) {
    const scope = this.start.withStoreScope(context);
    const end = this.end;
    return {
      [Symbol.dispose]() {
        end.publish(context);
        scope[Symbol.dispose]();
      },
    };
  }
  run(context, fn, thisArg, ...args) {
    if (context === undefined) context = {};
    const scope = this.withScope(context);
    try {
      return fn.apply(thisArg, args);
    } finally {
      scope[Symbol.dispose]();
    }
  }
}
Object.defineProperty(BoundedChannel.prototype.withScope, "length", { value: 0 });

export function boundedChannel(nameOrChannels) {
  return new BoundedChannel(nameOrChannels);
}

export { Channel, BoundedChannel };
export default { channel, hasSubscribers, subscribe, unsubscribe, tracingChannel, boundedChannel, Channel, BoundedChannel };
`

func declareDiagnosticsChannel() {
	registerJSShim("diagnostics_channel", diagnosticsChannelShim)
}
