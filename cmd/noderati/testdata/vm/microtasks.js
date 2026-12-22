// microtaskMode: 'afterEvaluate' gives a context a queue of its own.
'use strict';
const vm = require('vm');
const { AsyncLocalStorage } = require('async_hooks');
const log = [];
const flush = (name) => console.log(`${name}:`, log.splice(0).join());
const own = (globals = {}) => vm.createContext({ log, ...globals }, { microtaskMode: 'afterEvaluate' });
const spin = () => { while (1); };
const attempt = (fn) => { try { return fn(); } catch (e) { return e.code ?? e.name; } };
const sleep = () => new Promise((resolve) => setImmediate(resolve));

(async () => {
  Promise.resolve().then(() => log.push('program'));
  vm.runInContext('Promise.resolve().then(() => log.push("job")).then(() => log.push("job 2")); log.push("script")', own());
  flush('drained before the program goes on');
  await null;
  flush('job of the program');

  vm.runInContext('Promise.resolve().then(() => log.push("job"))', vm.createContext({ log }));
  flush('without a queue');
  await null;
  flush('later');

  // A function of the program's in a job of the context's queues where it belongs.
  vm.runInContext('Promise.resolve().then(outer)', own({ outer: () => log.push('outer') }));
  flush('handler from outside');
  await sleep();
  flush('handler from outside, later');

  const c = own({ setImmediate });
  vm.runInContext('new Promise(setImmediate).then(() => log.push("late job"))', c);
  await sleep(); await sleep();
  flush('settled after the run');
  vm.runInContext('0', c);
  flush('drained by the next run');

  vm.runInContext('Promise.resolve(() => log.push("queued")).then(queueMicrotask); queueMicrotask(() => log.push("queued directly"))', own({ queueMicrotask }));
  flush('queueMicrotask from outside');
  await sleep();
  flush('queueMicrotask from outside, later');

  let resumed = false;
  const d = own();
  // Its then is called by hand here because of nooga/paserati#812.
  const inner = { then: vm.runInContext('Promise.prototype.then.bind(Promise.resolve(1))', d) };
  (async () => { await inner; resumed = true; })();
  await sleep();
  log.push(resumed);
  vm.runInContext('0', d);
  await sleep();
  log.push(resumed);
  flush('waiting for a promise of the context');

  vm.runInContext('(async () => { log.push(1); await 0; log.push(2); try { await Promise.reject(3); } catch (e) { log.push(e); } })()', own());
  flush('async function');
  vm.runInContext('(async () => { for await (const x of [1, Promise.resolve(2)]) log.push(x); })()', own());
  flush('for await');
  vm.runInContext('Promise.all([1, Promise.resolve(2)]).then((all) => log.push(all.length)); Promise.race([3]).then((v) => log.push(v)); Promise.resolve({ then(f) { f(4); } }).finally(() => log.push("f")).then((v) => log.push(v))', own());
  flush('combinators');

  const storage = new AsyncLocalStorage();
  storage.run('store', () => vm.runInContext('Promise.resolve().then(() => log.push(store()))', own({ store: () => storage.getStore() })));
  flush('async context');

  log.push(attempt(() => vm.runInContext('Promise.resolve().then(() => spin()); 1', own({ spin }), { timeout: 40 })));
  log.push(attempt(() => vm.runInContext('(function f() { Promise.resolve().then(f); })()', own(), { timeout: 40 })));
  const e = own({ spin });
  log.push(attempt(() => vm.runInContext('Promise.resolve().then(() => log.push("dropped?")); spin()', e, { timeout: 40 })));
  log.push(vm.runInContext('1', e));
  flush('timeouts');

  const f = own();
  const m = new vm.SourceTextModule('log.push("module"); Promise.resolve().then(() => log.push("job")); export default 1', { context: f });
  await m.link(() => {});
  const evaluated = m.evaluate();
  flush('module');
  await evaluated;
  vm.runInContext('0', f);
  f.settled = Promise.resolve();
  vm.runInContext('settled.then(() => log.push("evaluated again"))', f);
  await m.evaluate();
  log.push(m.status, m.namespace.default);
  flush('evaluated');

  const g = own();
  const waiting = new vm.SourceTextModule('await 0; log.push("after await"); export default 2', { context: g });
  await waiting.link(() => {});
  await waiting.evaluate();
  log.push(waiting.status, waiting.namespace.default);
  flush('module with await');
})();
