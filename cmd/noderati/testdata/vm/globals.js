// One set of globals, seen from both sides at any time.
'use strict';
const vm = require('vm');
const { inspect } = require('util');
const show = (name, fn) => {
  let result;
  try { result = fn(); } catch (e) { result = `threw ${e.name}: ${e.message}`; }
  console.log(`${name}:`, inspect(result, { breakLength: Infinity, depth: 3 }));
};
const keys = (object) => Reflect.ownKeys(object).join();
const describe = (object, name) => Object.getOwnPropertyDescriptor(object, name);

{
  const c = vm.createContext({ x: 1 });
  const run = (code) => vm.runInContext(code, c);
  run('var count = 0; function inc() { return ++count; } function read() { return typeof later; } implicit = 1; bump = () => ++implicit;');
  show('after the run', () => { c.count = 10; return [c.inc(), c.count, run('count')]; });
  show('implicit after the run', () => { c.implicit = 5; return [c.bump(), c.implicit, run('implicit')]; });
  show('defined later', () => { const before = c.read(); c.later = 1; const now = c.read(); delete c.later; return [before, now, c.read()]; });
  show('redefined function', () => { c.inc = () => 'outside'; return run('inc()'); });
  show('var', () => [describe(c, 'count')]);
  show('var again', () => { c.kept = 7; run('var kept;'); return run('var kept; kept'); });
  show('function over a property', () => { c.fn = 7; run('function fn() {}'); return [typeof c.fn, describe(c, 'fn').enumerable]; });
  show('delete outside', () => { delete c.x; return run('[typeof x, "x" in globalThis, typeof globalThis.x].join()'); });
  show('unknown name', () => run('nowhere'));
  show('delete inside', () => { c.other = 1; return [run('delete other'), 'other' in c, run('delete implicit'), 'implicit' in c]; });
  show('keys', () => keys(c));
}
{
  const c = vm.createContext({});
  const run = (code) => vm.runInContext(code, c);
  run('let l = 1; const k = 2; class C {}; const bumpL = () => ++l;');
  show('lexical', () => [keys(c), run('[typeof globalThis.l, "k" in globalThis, l, k, typeof C].join()')]);
  show('property under a lexical', () => { c.l = 9; return [run('l'), run('globalThis.l'), run('bumpL()'), c.l]; });
  show('lexical twice', () => run('let l = 2'));
  show('var over lexical', () => run('var l = 2'));
  show('delete lexical', () => [run('delete l'), run('l')]);
  show('before it is set', () => run('early; let early = 1'));
}
{
  const c = vm.createContext({});
  const run = (code) => vm.runInContext(code, c);
  show('builtins', () => [keys(c), 'Array' in c, run('[typeof Array, typeof globalThis.Array, "Array" in globalThis].join()')]);
  show('builtin replaced inside', () => [run('Map = 1; [Map, globalThis.Map].join()'), c.Map]);
  show('builtin replaced outside', () => { c.Set = 2; const set = run('[Set, globalThis.Set].join()'); delete c.Set; return [set, run('typeof Set')]; });
  show('builtin as a variable', () => [run('var Promise = 3; Promise'), c.Promise, run('typeof (async () => {})().then')]);
  show('constants', () => [run('NaN = 1; undefined = 1; [NaN, undefined].join()'), keys(c)]);
  show('literals', () => run('[[] instanceof Array, ({}) instanceof Object, /a/ instanceof RegExp].join()'));
}
{
  let stored = 0;
  const log = [];
  const c = vm.createContext(Object.defineProperties({}, {
    acc: { get() { log.push('get'); return stored; }, set(v) { log.push('set'); stored = v; }, configurable: true },
    getter: { get: () => 1, configurable: true },
    ro: { value: 1, configurable: true },
    fixed: { value: 1 },
  }));
  const run = (code) => vm.runInContext(code, c);
  show('accessor', () => [run('acc = 4; acc'), stored, log.splice(0).join()]);
  show('accessor kept by var', () => { run('var acc;'); return [typeof describe(c, 'acc').get, log.splice(0).join()]; });
  show('getter only', () => [run('getter = 5; getter')]);
  show('read only', () => [run('ro = 5; ro'), c.ro, run('"use strict"; try { ro = 5; "set" } catch (e) { e.name }')]);
  show('fixed', () => [run('fixed = 5; fixed'), run('delete fixed')]);
  show('accessor defined inside', () => {
    run('let v = 1; Object.defineProperty(globalThis, "inner", { get() { return v; }, set(x) { v = x * 2; }, configurable: true });');
    c.inner = 4;
    return [c.inner, run('inner = 5; inner'), run('v')];
  });
}
for (const name of ['freeze', 'seal', 'preventExtensions']) {
  const c = vm.createContext(Object[name]({ x: 1 }));
  const run = (code) => vm.runInContext(code, c);
  show(name, () => [run('x = 2; x'), c.x, (run('y = 1'), 'y' in c), run('let z = 3; z'), run('delete x'), c.x, keys(c)]);
}
{
  class Base { get inherited() { return `base ${this.own}`; } method() { return this === undefined ? 'none' : typeof this; } }
  const c = vm.createContext(Object.assign(new Base(), { own: 1 }));
  const run = (code) => vm.runInContext(code, c);
  show('inherited', () => [run('inherited'), run('typeof method'), run('method = 1; method'), Object.hasOwn(c, 'method')]);
}
{
  const c = vm.createContext(vm.constants.DONT_CONTEXTIFY);
  const run = (code) => vm.runInContext(code, c);
  show('vanilla', () => [run('var a = 1; b = 2; a'), c.a, c.b, c === run('globalThis'), 'Array' in c, describe(c, 'a'), Object.keys(c).join()]);
  show('vanilla from outside', () => { c.a = 5; delete c.b; return run('[a, typeof b].join()'); });
  show('vanilla frozen', () => { Object.freeze(c); return [run('a = 6; q = 1; a'), 'q' in c, run('let z = 1; z')]; });
}
