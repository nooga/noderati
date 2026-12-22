// The primary, its workers, and what they say to each other.
const cluster = require('cluster');
const net = require('net');
const dgram = require('dgram');
cluster.schedulingPolicy = process.argv[2] === 'none' ? cluster.SCHED_NONE : cluster.SCHED_RR;
if (cluster.isWorker) {
  console.log('worker', 'NODE_UNIQUE_ID' in process.env, cluster.worker.id > 0, process.argv.slice(2).join());
  const s = net.createServer((c) => c.end(String(cluster.worker.id)));
  s.listen(0, '127.0.0.1', () => {
    const u = dgram.createSocket('udp4');
    u.bind(0, '127.0.0.1', () => process.send({ port: s.address().port, udp: u.address().port }));
  });
  process.on('message', (m) => { if (m === 'leave') cluster.worker.disconnect(); });
} else {
  cluster.setupPrimary({ args: [process.argv[2], 'arg'] });
  cluster.on('setup', (s) => console.log('setup', s.args, s.silent));
  const events = {};
  const ports = [];
  const note = (w, what) => (events[w.id] ??= []).push(what);
  for (const name of ['fork', 'online', 'listening', 'disconnect', 'exit']) {
    cluster.on(name, (w, ...rest) => note(w, name + ':' + w.state + (name === 'exit' ? rest.join() + w.exitedAfterDisconnect : '')));
  }
  const a = cluster.fork(), b = cluster.fork();
  cluster.on('message', async (w, m) => {
    if (ports.push(m) < 2) return;
    console.log('same port', ports[0].port === ports[1].port, ports[0].udp === ports[1].udp);
    const seen = new Set();
    for (let i = 0; i < 40 && seen.size < (process.argv[2] === 'none' ? 1 : 2); i++) {
      await new Promise((r) => net.connect(m.port, '127.0.0.1').on('data', (d) => seen.add(+d)).on('close', r));
    }
    console.log('answered', process.argv[2] === 'none' ? seen.size > 0 : [...seen].sort());
    a.send('leave');
    a.on('exit', () => b.kill('SIGKILL'));
  });
  b.on('exit', () => {
    console.log(Object.keys(cluster.workers).length, a.isDead(), a.isConnected());
    console.log(events);
  });
}
