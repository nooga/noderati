// Flags: --experimental-vm-modules
// The options timeout and breakOnSigint.
'use strict';
const vm = require('vm');
const spin = () => { while (1); };
const log = [];
const attempt = (name, fn) => {
  let result;
  try { result = fn(); } catch (e) { result = `${e.code ?? e} ${e instanceof Error}`; }
  console.log(`${name}:`, result, log.splice(0).join());
};
const context = vm.createContext({
  spin, log, array: [3, 2, 1],
  tryAll() { try { spin(); } catch { log.push('caught outside'); } finally { log.push('finally outside'); } },
});
const limited = (name, code, options) => attempt(name, () => vm.runInContext(code, context, { timeout: 40, ...options }));

limited('in time', '1 + 1', { timeout: 5000 });
limited('own error', 'throw new Error("own")', { timeout: 5000 });
limited('loop', 'while (1);');
limited('loop with catch', 'for (;;) try { while (1); } catch { log.push("no"); } finally { log.push("no"); }');
limited('outside', 'try { spin(); } catch { log.push("no"); }');
limited('outside with catch', 'tryAll()');
limited('callback', 'array.sort(() => { for (;;); })');
limited('getter', '({ get x() { spin(); } }).x');
limited('recursion', '(function f(n) { if (n) f(n - 1); else spin(); })(20)');
limited('generator', 'function* g() { try { yield 1; spin(); } finally { log.push("no"); } } for (const x of g());');
limited('eval', 'eval("for (;;);")');
limited('async function', '(async () => { try { spin(); } catch { log.push("no"); } })(); 1');
attempt('this context', () => vm.runInThisContext('for (;;);', { timeout: 40 }));
attempt('new context', () => vm.runInNewContext('for (;;);', {}, { timeout: 40, breakOnSigint: true }));
attempt('message', () => { try { vm.runInThisContext('for (;;);', { timeout: 40 }); } catch (e) { return `${e.name}: ${e.message}`; } });

const interrupt = 'process.kill(process.pid, "SIGINT"); try { for (;;); } catch { log.push("no"); }';
process.on('SIGINT', () => log.push('listener'));
context.process = process;
limited('interrupted', interrupt, { timeout: undefined, breakOnSigint: true });
limited('interrupted in time', interrupt, { timeout: 5000, breakOnSigint: true });

// Nested runs: the one whose time is up is the one that ends.
context.nested = (code, timeout) => vm.runInContext(code, context, { timeout });
limited('inner stops', 'try { nested("for (;;);", 30) } catch (e) { log.push(e.code); } "on"', { timeout: 5000 });
limited('outer stops', 'try { nested("for (;;);", 5000) } catch (e) { log.push("no"); } "on"');

const looping = new vm.SourceTextModule('try { spin(); } catch { log.push("no"); } export default 1', { context });
(async () => {
  await looping.link(() => {});
  await looping.evaluate({ timeout: 40 }).catch((e) => console.log('module:', e.code, looping.status));
  // The program is as good as new.
  process.removeAllListeners('SIGINT');
  try { try { throw 1; } finally { log.push('f'); } } catch (e) { log.push(e); }
  await null;
  setTimeout(() => attempt('after', () => vm.runInContext('spin.name', context)), 1);
})();
attempt('realm', () => {
  try { vm.runInContext('for (;;);', context, { timeout: 40 }); } catch (e) { return e instanceof vm.runInContext('Error', context); }
});
