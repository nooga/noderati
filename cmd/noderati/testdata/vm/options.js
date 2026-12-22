const vm = require('vm');
const show = (name, value) => console.log(name, JSON.stringify(value));
const code = (f) => { try { return f(); } catch (e) { return e.code ?? e.name; } };
show('filename', code(() => vm.runInThisContext('null.x', { filename: 'a.js', lineOffset: 9, columnOffset: 5, displayErrors: false })));
try { vm.runInThisContext('\n  throw new Error("boom")', { filename: 'a.js', lineOffset: 9 }); } catch (e) { show('decorated', e.stack.split('\n').slice(0, 6)); }
show('timeout', code(() => vm.runInNewContext('while (true) {}', {}, { timeout: 20 })));
show('timeout, caught inside', code(() => vm.runInNewContext('for (;;) { try { for (;;) {} } catch {} }', {}, { timeout: 20 })));
show('still runs', vm.runInNewContext('1 + 1', {}, { timeout: 1000 }));
show('arguments', [code(() => new vm.Script(1, { filename: 1 })), code(() => vm.runInNewContext('1', {}, { timeout: 0 })),
  code(() => vm.runInContext('1', {})), code(() => vm.createContext({}, { microtaskMode: 'x' }))]);
show('no strings', code(() => vm.runInContext('eval("1")', vm.createContext({}, { codeGeneration: { strings: false } }))));
const log = [];
vm.runInContext('Promise.resolve().then(() => log.push("job"))', vm.createContext({ log }, { microtaskMode: 'afterEvaluate' }));
show('own microtasks', log);
const fn = vm.compileFunction('return [a, b, c]', ['a', 'b'], { contextExtensions: [{ c: 1 }] });
show('compileFunction', [fn(1, 2), fn.length]);
const script = new vm.Script('n = (globalThis.n ?? 0) + 1');
const one = vm.createContext({}), two = vm.createContext({ n: 5 });
show('one script, two contexts', [script.runInContext(one), script.runInContext(one), script.runInContext(two)]);
const cached = script.createCachedData();
show('cachedData', [new vm.Script('n = (globalThis.n ?? 0) + 1', { cachedData: cached }).cachedDataRejected,
  new vm.Script('1+41', { cachedData: Buffer.from('nonsense') }).cachedDataRejected]);
vm.runInThisContext('import("fs")').catch((e) => show('import()', e.code));
