// Sockets, servers and extra pipes from one process to another.
const { fork, spawn } = require('child_process');
const net = require('net');
const dgram = require('dgram');
if (process.argv[2] === 'child') {
  process.on('message', (m, h) => {
    if (m === 'socket') h.end('from child ' + (h instanceof net.Socket));
    if (m === 'server') h.on('connection', (c) => { c.end('served'); h.close(); });
    if (m === 'udp') { process.send({ udp: h.address().port, type: h.type }); h.close(); }
    if (m === 'last') process.disconnect();
  });
  process.send('ready');
} else if (process.argv[2] === 'pipe') {
  const p = new net.Socket({ fd: 4 });
  p.on('data', (d) => p.end(String(d).toUpperCase()));
} else {
  const read = (port) => new Promise((r) => { let s = ''; net.connect(port, '127.0.0.1').on('data', (d) => s += d).on('close', () => r(s)); });
  const listen = (s) => new Promise((r) => s.listen(0, '127.0.0.1', () => r(s.address().port)));
  const child = fork(__filename, ['child'], { serialization: process.argv[2] });
  child.once('message', async () => {
    const one = net.createServer((c) => {
      child.send('socket', c);
      one.getConnections((e, n) => console.log('connections', e, typeof n));
      one.close(() => console.log('closed'));
    });
    console.log(await read(await listen(one)));
    const two = net.createServer();
    const port = await listen(two);
    // While this process listens too, it can get the connection, and then nobody answers.
    await new Promise((r) => child.send('server', two, () => two.close(r)));
    console.log(await read(port));
    const u = dgram.createSocket('udp4');
    u.bind(0, '127.0.0.1', () => {
      child.send('udp', u);
      child.once('message', (m) => {
        console.log(m.udp === u.address().port, m.type);
        u.close();
        try { child.send('x', {}); } catch (e) { console.log(e.name, e.code, e.message); }
        child.send('last');
      });
    });
  });
  child.on('disconnect', () => console.log('disconnect', child.connected, child.channel));
  child.on('exit', (...a) => {
    console.log('exit', a);
    child.send('late', (e) => console.log(e.code));
    try { child.disconnect(); } catch (e) { console.log(e.code); }
    const p = spawn(process.execPath, [__filename, 'pipe'], { stdio: ['ignore', 'inherit', 'inherit', 'ignore', 'pipe'] });
    console.log(p.stdio.map((s) => s && s.constructor.name));
    p.stdio[4].setEncoding('utf8').on('data', (d) => console.log(d));
    p.stdio[4].write('abc');
  });
}
