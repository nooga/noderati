const p = import('./lib/m.mjs'); console.log('after import()');
process.nextTick(() => console.log('nextTick')); setImmediate(() => console.log('immediate'));
p.then(() => { console.log('done'); console.log(require('./lib/m.mjs').default); });
const c = import('./lib/c.cjs'); console.log('after c'); 
