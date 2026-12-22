// Classes imported by name: made, extended and compared.
import { fileURLToPath } from 'node:url';
import { BroadcastChannel, MessageChannel, MessagePort, Worker, isMainThread } from 'node:worker_threads';

if (isMainThread) {
  class W extends Worker { hi() { return 1; } }
  const x = new W(new URL(import.meta.url), { name: 'n' });
  console.log(x instanceof W, x instanceof Worker, x.hi(), x.threadName);
  const w = new Worker(fileURLToPath(import.meta.url));
  console.log(w instanceof W, w.constructor.name);
  try { new Worker('x.js'); } catch (e) { console.log(e.code); }
  try { Worker('./x.js'); } catch (e) { console.log(e.name); }
  const { port1 } = new MessageChannel();
  console.log(port1 instanceof MessagePort, port1.constructor.name);
  port1.close();
  class B extends BroadcastChannel { also = 5; }
  const b = new B('q');
  console.log(b.name, b.also, b instanceof B, b instanceof BroadcastChannel);
  b.close();
  await Promise.all([x, w].map((t) => new Promise((r) => t.on('exit', r))));
  console.log('both ended');
}
