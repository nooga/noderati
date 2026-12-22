'use strict';
// 'ipc' in spawn()'s stdio, at each place it can have.
const { spawn, ChildProcess } = require('child_process');
const vm = require('vm');

if (process.argv[2] === 'child') {
  process.on('message', (m) => { process.send({ echo: m, fd: 'NODE_CHANNEL_FD' in process.env }); process.disconnect(); });
  process.send('ready');
  return;
}
if (process.argv[2] === 'loop') {
  process.on('SIGINT', () => console.log('not reached'));
  try {
    vm.runInThisContext('process.send("looping"); while (true) {}', { breakOnSigint: true });
  } catch (e) {
    process.send(e.code);
  }
  process.disconnect();
  return;
}

function run(label, stdio, how, serialization) {
  return new Promise((resolve) => {
    const log = [];
    const args = [__filename, how];
    let child;
    if (label === 'ChildProcess') {
      child = new ChildProcess();
      child.spawn({ file: process.execPath, args: [process.execPath, ...args], stdio, serialization });
    } else {
      child = spawn(process.execPath, args, { stdio, serialization });
    }
    log.push(child.connected, child.stdio.map((s) => s === null));
    child.on('message', (m) => {
      log.push(m);
      if (m === 'ready') child.send(serialization ? new Map([[1, 2n]]) : { a: 1 });
      if (m === 'looping') child.kill('SIGINT');
    });
    child.on('disconnect', () => log.push('disconnect', child.connected));
    child.on('close', (code, signal) => { console.log(label, log, code, signal); resolve(); });
  });
}

(async () => {
  await run('fourth', ['pipe', 'pipe', 'inherit', 'ipc'], 'child');
  await run('stdout', ['pipe', 'ipc', 'inherit'], 'child');
  await run('sixth', ['ignore', 'pipe', 'inherit', 'ignore', 'ignore', 'ipc'], 'child');
  await run('advanced', ['ignore', 'pipe', 'inherit', 'ipc'], 'child', 'advanced');
  await run('ChildProcess', ['ignore', 'pipe', 'inherit', 'ipc'], 'child', 'advanced');
  await run('breakOnSigint', ['ignore', 'inherit', 'inherit', 'ipc'], 'loop');
  const plain = spawn(process.execPath, ['-e', 'console.log(typeof process.send)'], { stdio: ['ignore', 'inherit', 'inherit'] });
  console.log(plain.connected, typeof plain.send);
})();
