// node:domain. A domain is entered around the code it covers; errors thrown
// there (and unhandled 'error' events of its emitters) go to its 'error'
// event. Callbacks scheduled while a domain is active run inside it: the
// active domain travels in the async context (an AsyncLocalStorage), and an
// async hook enters and exits it around each callback.
import EventEmitter from "events";
import { AsyncLocalStorage, createHook } from "async_hooks";

const stack = [];
const scheduled = new AsyncLocalStorage();
const paired = new Map(); // asyncId -> domain
let active = null;

function setActive(d) {
  active = d;
  scheduled.enterWith(d);
}

Object.defineProperty(process, "domain", {
  get() { return active; },
  set(d) { setActive(d); },
  enumerable: true,
  configurable: true,
});

const top = () => (stack.length ? stack[stack.length - 1] : null);

function hidden(target, name, value) {
  Object.defineProperty(target, name, { value, writable: true, configurable: true, enumerable: false });
}

function decorate(er, d, thrown) {
  if (er !== null && (typeof er === "object" || typeof er === "function")) {
    try {
      hidden(er, "domain", d);
      er.domainThrown = thrown;
    } catch {
      // A frozen error keeps no domain.
    }
  }
}

// leave pops d, and any further entries for it, off the top of the stack.
function leave(d) {
  while (stack.length && stack[stack.length - 1] === d) stack.pop();
  setActive(top());
}

function reset() {
  stack.length = 0;
  setActive(null);
}

class Domain extends EventEmitter {
  constructor() {
    super();
    this.members = [];
  }

  // _errorHandler routes an uncaught exception: to the nearest domain on
  // the stack with an 'error' listener, which runs outside itself. false
  // passes the exception on to the process.
  _errorHandler(er) {
    decorate(er, this, true);
    let d = this;
    while (d) {
      leave(d);
      // Outside every domain the handler sees undefined, as in Node.
      if (!stack.length) setActive(undefined);
      if (d.listenerCount("error") > 0) {
        try {
          d.emit("error", er);
        } catch (next) {
          // Thrown by the handler: the parent domain's to deal with.
          if (!stack.length) throw next;
          er = next;
          d = top();
          decorate(er, d, true);
          continue;
        }
        reset();
        return true;
      }
      d = top();
    }
    reset();
    return false;
  }

  enter() {
    stack.push(this);
    setActive(this);
  }

  exit() {
    const index = stack.lastIndexOf(this);
    if (index === -1) return;
    stack.splice(index);
    // undefined, not null, once no domain is left (as Node).
    setActive(stack.length ? top() : undefined);
  }

  add(emitter) {
    if (emitter.domain === this) return;
    if (emitter.domain) emitter.domain.remove(emitter);
    // A domain cannot become its own ancestor.
    if (this.domain && emitter instanceof Domain) {
      for (let d = this.domain; d; d = d.domain) {
        if (emitter === d) return;
      }
    }
    hidden(emitter, "domain", this);
    this.members.push(emitter);
  }

  remove(emitter) {
    emitter.domain = null;
    const index = this.members.indexOf(emitter);
    if (index !== -1) this.members.splice(index, 1);
  }

  run(fn, ...args) {
    this.enter();
    const result = Reflect.apply(fn, this, args);
    this.exit();
    return result;
  }

  intercept(callback) {
    const self = this;
    return function intercepted(er, ...args) {
      if (er && er instanceof Error) {
        decorate(er, self, false);
        er.domainBound = callback;
        self.emit("error", er);
        return;
      }
      self.enter();
      const result = Reflect.apply(callback, this, args);
      self.exit();
      return result;
    };
  }

  bind(callback) {
    const self = this;
    const bound = function (...args) {
      self.enter();
      const result = Reflect.apply(callback, this, args);
      self.exit();
      return result;
    };
    hidden(bound, "domain", this);
    return bound;
  }
}

createHook({
  init(asyncId, type, triggerAsyncId, resource) {
    const d = scheduled.getStore();
    if (!d) return;
    paired.set(asyncId, d);
    if (resource !== null && typeof resource === "object") hidden(resource, "domain", d);
  },
  before(asyncId) {
    paired.get(asyncId)?.enter();
  },
  after(asyncId) {
    paired.get(asyncId)?.exit();
  },
  destroy(asyncId) {
    paired.delete(asyncId);
  },
}).enable();

process.addUncaughtExceptionCaptureCallback((er) => {
  if (!active) return false;
  return active._errorHandler(er);
});

// As in Node's lib/domain.js, every emitter gets a domain slot, set to the
// active domain when it is created inside one.
const init = EventEmitter.init;
EventEmitter.init = function (options) {
  hidden(this, "domain", null);
  if (active && !(this instanceof Domain)) this.domain = active;
  return Reflect.apply(init, this, [options]);
};

// An emitter with a domain emits inside it, and hands it the 'error' events
// nothing else listens for.
const emit = EventEmitter.prototype.emit;
EventEmitter.prototype.emit = function (type, ...args) {
  const d = this.domain;
  if (d === null || d === undefined || this === process || typeof d.enter !== "function") {
    return Reflect.apply(emit, this, [type, ...args]);
  }
  if (type === "error" && this.listenerCount(type) === 0) {
    const er = args[0];
    decorate(er, d, false);
    if (er !== null && typeof er === "object") er.domainEmitter = this;
    // The handler runs outside d; the stack comes back afterwards.
    const saved = stack.slice();
    const savedActive = active;
    leave(d);
    d.emit("error", er);
    stack.length = 0;
    stack.push(...saved);
    setActive(savedActive);
    return false;
  }
  d.enter();
  const result = Reflect.apply(emit, this, [type, ...args]);
  d.exit();
  return result;
};
EventEmitter.usingDomains = true;

const create = () => new Domain();
const domainModule = { Domain, create, createDomain: create, _stack: stack };
Object.defineProperty(domainModule, "active", {
  get() { return active; },
  set(d) { setActive(d); },
  enumerable: true,
  configurable: true,
});

export { Domain, create, create as createDomain, stack as _stack, active };
export default domainModule;
