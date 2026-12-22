// What postMessage carries, and the life of a port.
const { MessageChannel, Worker, receiveMessageOnPort, isMainThread, parentPort, workerData } = require('worker_threads');
if (!isMainThread) {
  parentPort.once('message', ({ port, value }) => {
    port.postMessage([value, value.self === value, value.map.get('k') === value.date]);
    port.close();
  });
  const lock = new Int32Array(workerData);
  Atomics.store(lock, 1, 41);
  Atomics.wait(lock, 0, 0);
  parentPort.postMessage(Atomics.add(lock, 1, 1));
} else {
  const { port1, port2 } = new MessageChannel();
  const date = new Date(0);
  const value = { date, re: /a+/gi, map: new Map([['k', date]]), set: new Set([1, 'two', 3n]), big: 2n ** 70n,
    bytes: new Uint8Array([1, 2, 3]), view: new DataView(new ArrayBuffer(4), 1, 2), err: new RangeError('no', { cause: 1 }),
    boxed: Object('s'), hole: [1, , 3], undef: undefined, neg: -0 };
  value.self = value;
  port1.postMessage(value);
  const got = receiveMessageOnPort(port2).message;
  delete got.err.stack;
  console.log(got.err instanceof RangeError, got.err.message, got.err.cause);
  delete got.err;
  console.log(got, Object.is(got.neg, -0), 1 in got.hole);
  console.log(receiveMessageOnPort(port2));

  const buf = new ArrayBuffer(8);
  port1.postMessage(buf, [buf]);
  console.log(buf.byteLength, receiveMessageOnPort(port2).message.byteLength);
  for (const [bad, list] of [[() => {}], [Symbol('s')], [buf, [buf]], [port1, []], [1, [port1]], [1, [new ArrayBuffer(1), 5]]]) {
    try { port1.postMessage(bad, list); console.log('sent'); } catch (e) { console.log(e.name, e.code, e.message); }
  }

  const shared = new SharedArrayBuffer(8);
  const lock = new Int32Array(shared);
  const w = new Worker(__filename, { workerData: shared });
  const reply = new MessageChannel();
  delete value.err;
  w.postMessage({ port: reply.port1, value }, [reply.port1]);
  while (Atomics.load(lock, 1) !== 41);
  setTimeout(() => { Atomics.store(lock, 0, 1); Atomics.notify(lock, 0); }, 20);
  w.on('message', (m) => console.log('added to', m, 'now', lock[1]));
  reply.port2.on('message', (m) => console.log('back', m[0].set, m[1], m[2]));
  reply.port2.on('close', () => console.log('port closed'));
  w.on('exit', (code) => console.log('exit', code));
  process.on('exit', () => port1.close());
}
