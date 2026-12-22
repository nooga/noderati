// A thread that has ended leaves nothing behind.
const { Worker } = require('worker_threads');
const run = (n) => new Promise((resolve) => {
  if (n === 0) return resolve();
  new Worker('require("worker_threads").parentPort.postMessage(new Uint8Array(1e6))', { eval: true })
    .on('message', () => {}).on('exit', () => resolve(run(n - 1)));
});
const used = () => { gc(); gc(); return process.memoryUsage().rss / 2 ** 20; };
run(20).then(async () => {
  const before = used();
  await run(80);
  const grown = used() - before;
  console.log(grown < 100 ? 'steady' : `grew by ${grown.toFixed()} MB`);
});
