// How workers start, end and fail, one after the other.
const { Worker, BroadcastChannel } = require('worker_threads');
const run = (source, options = {}, during) => new Promise((resolve) => {
  const log = [];
  const w = new Worker(source, { eval: true, ...options });
  w.on('online', () => log.push('online'));
  w.on('message', (m) => log.push(['message', m]));
  w.on('error', (e) => log.push(['error', e?.name ?? e, e?.message, e?.code]));
  w.on('exit', (code) => { log.push(['exit', code, w.threadId]); resolve(log); });
  if (options.stdout) { let s = ''; w.stdout.setEncoding('utf8').on('data', (d) => s += d).on('end', () => log.push(['stdout', s])); }
  if (options.stdin) w.stdin.end('typed');
  if (during) during(w, log);
});
const dedupe = (log) => [...new Set(log.map((x) => JSON.stringify(x)))].sort().map((x) => JSON.parse(x));
(async () => {
  const show = (name, log) => console.log(name, JSON.stringify(log.filter((x) => x[0] !== 'stdout')), JSON.stringify(log.find((x) => x[0] === 'stdout')));
  const post = 'require("worker_threads").parentPort.postMessage';
  show('busy', await run('for (;;);', {}, (w, log) => w.on('online', async () => log.push(['terminated', await w.terminate()]))));
  show('throw', await run('throw new TypeError("bad")'));
  show('throw null', await run('throw null'));
  show('reject', await run('Promise.reject(Object.assign(new Error("later"), { code: "E_X" }))'));
  // (Node calls the listener twice, now and then before 'online'.)
  show('caught', dedupe(await run(`process.on("uncaughtException", (e) => { ${post}(e.message); process.exitCode = 5 }); setTimeout(() => { throw new Error("x") }, 1)`)));
  show('exit', await run('process.on("exit", (c) => console.log("bye", c)); process.exit(3); console.log("no")', { stdout: true }));
  show('syntax', (await run('let a = ;')).map((x) => (x[1] === 'SyntaxError' ? x[1] : x)));
  show('options', await run(`${post}([process.argv.slice(2), process.env.A, process.env.PATH, process.execArgv, require("worker_threads").workerData, require("worker_threads").threadName])`,
    { argv: ['x', 1], env: { A: 1 }, execArgv: ['--no-warnings'], workerData: { d: [1] }, name: 'n' }));
  show('stdin', await run('process.stdin.setEncoding("utf8").on("data", (d) => console.log("got", d))', { stdin: true, stdout: true }));
  show('module', await run('import { parentPort } from "node:worker_threads"; await 1; parentPort.postMessage(typeof require)', { execArgv: ['--input-type=module'] }));
  show('url', await run(new URL('data:text/javascript,import { parentPort as p } from "worker_threads"; p.postMessage("data")'), { eval: false }));
  show('chdir', await run(`try { process.chdir("/") } catch (e) { ${post}([e.code, e.message]) }`));
  for (const args of [[1], ['x.js'], ['./x', { env: 1 }], ['./x', { execArgv: ['--nope'] }], ['./x', { argv: 1 }]]) {
    try { new Worker(...args).on('error', () => {}); console.log('made'); } catch (e) { console.log(e.name, e.code, e.message); }
  }
  const a = new BroadcastChannel('c');
  const heard = new Promise((r) => { a.onmessage = (e) => { r(e.data); a.close(); }; });
  await run('const b = new BroadcastChannel("c"); b.postMessage("all"); b.close()');
  console.log(await heard);
})();
