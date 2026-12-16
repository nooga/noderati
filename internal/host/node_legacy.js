// noderati-internal:legacy - helpers for Node's pre-class API shapes.
//
// callableClass(C) gives a class the shape of Node's function-style
// constructors (net.Server, http.Agent, fs.ReadStream, the zlib classes
// and friends), which work with and without `new`:
//   - `X(...)` returns `new X(...)`;
//   - `new X(...)` and `class Y extends X` behave as for C;
//   - `X.call(this, ...)` from a util.inherits-style subclass initialises
//     `this` (C's constructor runs against a fresh instance whose own
//     properties are then copied onto `this`);
//   - X.prototype is C.prototype, whose constructor becomes X; X's
//     parent is C's parent; name and length are C's.
// A plain wrapper function rather than a Proxy: paserati's instanceof and
// `class extends` do not see through a Proxy (nooga/paserati#757).
//
// init, when given, is how a call without `new` initialises `this`, as
// Node's function constructors do (EventEmitter's is EventEmitter.init);
// a class given no init is only initialised that way when `this` is
// already an instance (`util.inherits(Sub, X)` then `X.call(this)`), and
// a call on anything else returns a new instance, as Node's
// `if (!(this instanceof Server)) return new Server(...)` does.
//
// Own static properties of C are forwarded (get and set) from X, so a
// write such as `http.Agent.defaultMaxSockets = 5` reaches the code in
// C's body, which sees C, not X.
//
// onCall, when given, runs on every call without `new` (zlib uses it for
// its DEP0184 deprecation warning).
//
// Instances are made with `new C(...)`, then moved to new.target's
// prototype for a subclass, not with Reflect.construct: under it paserati
// runs Number()/String()/Boolean() as constructors for the whole call
// (nooga/paserati#765), so `Number(url.port)` in C's body would yield a
// wrapper object.
export function callableClass(C, init, onCall) {
  const X = function(...args) {
    if (new.target !== undefined) {
      const inst = new C(...args);
      if (new.target !== X && new.target.prototype !== C.prototype) {
        Object.setPrototypeOf(inst, new.target.prototype);
      }
      return inst;
    }
    if (onCall !== undefined) onCall(C);
    if (init !== undefined) return init.apply(this, args);
    if (this !== null && typeof this === "object" && this instanceof C) {
      const inst = new C(...args);
      Object.defineProperties(this, Object.getOwnPropertyDescriptors(inst));
      return undefined;
    }
    return new C(...args);
  };
  Object.defineProperty(X, "name", { value: C.name, configurable: true });
  Object.defineProperty(X, "length", { value: C.length, configurable: true });
  // X takes C's place in the constructor chain: its parent is C's parent
  // (net.Server's is EventEmitter) and C's own statics are forwarded below.
  Object.setPrototypeOf(X, Object.getPrototypeOf(C));
  Object.defineProperty(X, "prototype", { value: C.prototype, writable: false });
  for (const key of Reflect.ownKeys(C)) {
    if (key === "name" || key === "length" || key === "prototype") continue;
    const desc = Object.getOwnPropertyDescriptor(C, key);
    Object.defineProperty(X, key, {
      get() { return C[key]; },
      set(v) { C[key] = v; },
      enumerable: desc.enumerable,
      configurable: true,
    });
  }
  Object.defineProperty(C.prototype, "constructor", {
    value: X, writable: true, enumerable: false, configurable: true,
  });
  return X;
}
