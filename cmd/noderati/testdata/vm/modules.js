const vm = require('vm');
const show = (name, value) => console.log(name, JSON.stringify(value));
(async () => {
  const context = vm.createContext({ base: 10 });
  const dep = new vm.SyntheticModule(['default', 'n'], function() { this.setExport('n', 1); this.setExport('default', 'd'); }, { context });
  const main = new vm.SourceTextModule(`
    import d, { n } from 'dep' with { type: 'x' };
    export let sum = base + n;
    export const bump = () => ++sum;
    export const url = import.meta.url;
    export const later = import('later');
    export { d as default };`, {
    context, identifier: 'main.mjs',
    initializeImportMeta(meta, module) { meta.url = module.identifier; },
    importModuleDynamically: (specifier, referrer, attributes) => (show('import()', [specifier, referrer === main, attributes]), dep),
  });
  show('requests', main.moduleRequests);
  show('status', main.status);
  await main.link((specifier, referrer, { attributes }) => (show('link', [specifier, referrer === main, attributes]), dep));
  show('status', [main.status, dep.status]);
  show('evaluate', [await main.evaluate(), main.status, main.namespace.sum, main.namespace.url, main.namespace.default]);
  show('live', [main.namespace.bump(), main.namespace.sum, (await main.namespace.later) === dep.namespace]);
  dep.setExport('n', 2);
  show('setExport later', dep.namespace.n);

  const a = new vm.SourceTextModule('import { b } from "b"; export const a = () => b;');
  const b = new vm.SourceTextModule('import { a } from "a"; export const b = 7; export const c = () => a();');
  await a.link((s) => (s === 'a' ? a : b));
  await a.evaluate();
  show('cycle', [a.namespace.a(), b.namespace.c(), b.status]);

  const bad = new vm.SourceTextModule('throw new RangeError("no")');
  await bad.link(() => {});
  await bad.evaluate().catch((e) => show('throws', [e.name, bad.status, bad.error === e]));
  const slow = new vm.SourceTextModule('for (;;) {}');
  await slow.link(() => {});
  await slow.evaluate({ timeout: 20 }).catch((e) => show('timeout', e.code));
  const waits = new vm.SourceTextModule('export const v = await Promise.resolve(3)');
  await waits.link(() => {});
  await waits.evaluate();
  show('await', waits.namespace.v);
  const missing = new vm.SourceTextModule('import { zz } from "dep"');
  await missing.link(() => new vm.SourceTextModule('export const y = 1')).catch((e) => show('missing name', e.name));
  try { new vm.SourceTextModule('let = ='); } catch (e) { show('syntax', e.name); }
  await main.link(() => {}).catch((e) => show('link twice', e.code));
  const script = new vm.Script('import("x")', { importModuleDynamically: (s, r) => (show('script import()', [s, r === script]), dep) });
  show('from script', (await script.runInThisContext()) === dep.namespace);
})();
