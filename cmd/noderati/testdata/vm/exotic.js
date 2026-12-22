// Sandboxes that are not ordinary objects.
'use strict';
const vm = require('vm');
const { inspect } = require('util');
const show = (name, fn) => {
  let result;
  try { result = fn(); } catch (e) { result = `threw ${e.name}: ${e.message}`; }
  console.log(`${name}:`, inspect(result, { breakLength: Infinity, depth: 3 }));
};
const kinds = {
  proxy: () => new Proxy({}, {}),
  array: () => [],
  map: () => new Map(),
};
for (const [kind, make] of Object.entries(kinds)) {
  const object = make();
  object.x = 1;
  const c = vm.createContext(object);
  const run = (code) => vm.runInContext(code, c);
  show(kind, () => [c === object, vm.isContext(c), run('x'), run('typeof missing')]);
  show(`${kind} written`, () => [run('x = 2; made = 3; var v = 4; function f() { return x; } made'), c.x, c.made, c.v, c.f()]);
  show(`${kind} changed outside`, () => { c.x = 5; c.v = 6; return [run('x'), run('v'), run('f()'), c.f()]; });
  show(`${kind} deleted outside`, () => { delete c.x; return [run('typeof x'), 'x' in c]; });
  show(`${kind} lexical`, () => [run('let l = 1; l'), 'l' in c]);
  show(`${kind} written after the run`, () => { run('setV = (n) => { v = n; }'); c.setV(9); return [c.v, run('v')]; });
  show(`${kind} compileFunction`, () => { vm.compileFunction('v = 11', [], { parsingContext: c })(); return c.v; });
}
show('function', () => vm.createContext(() => {}));
show('function is context', () => vm.isContext(() => {}));
{
  const store = { a: 1 };
  const c = vm.createContext(new Proxy(store, {
    get: (target, name) => (typeof name === 'string' && name.startsWith('dyn') ? name.toUpperCase() : target[name]),
    has: (target, name) => name in target || (typeof name === 'string' && name.startsWith('dyn')),
    set(target, name, value) { target[name] = value * 2; return true; },
    getOwnPropertyDescriptor: (target, name) => Reflect.getOwnPropertyDescriptor(target, name),
  }));
  show('traps', () => [vm.runInContext('dynamic', c), vm.runInContext('a', c)]);
  show('set trap', () => { vm.runInContext('a = 5', c); return store.a > 1; });
}
