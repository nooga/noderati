const p = import('./lib/m.mjs'); console.log('after import()');
await p; console.log('done');
const q = import('./lib/m.mjs'); console.log('again'); await q;
const b = import('./lib/bad.mjs'); console.log('after bad'); await b.catch((e) => console.log(e.message));
const c = import('./lib/c.cjs'); console.log('after c'); console.log((await c).default);
const n = import('./lib/n.mjs'); console.log('after n'); console.log((await n).default);
