// Data that arrives in small pieces while the program is busy is read at once
// afterwards, as from the kernel: a client that pauses after each chunk needs
// a few turns, not one per piece.
const net = require('net');
const pieces = 300;
let sent = '';
const server = net.createServer((c) => {
  for (let i = 0; i < pieces; i++) {
    const piece = String(i).padStart(1024, '.');
    sent += piece;
    c.write(piece);
    const t = process.hrtime.bigint();
    while (process.hrtime.bigint() - t < 200000n);
  }
  c.end();
});
server.listen(0, () => {
  const c = net.createConnection(server.address().port);
  let got = '', chunks = 0, largest = 0, whilePaused = 0, paused = false;
  c.setEncoding('latin1');
  c.on('data', (d) => {
    if (paused) whilePaused++;
    got += d;
    chunks++;
    largest = Math.max(largest, d.length);
    c.pause();
    paused = true;
    setTimeout(() => { paused = false; c.resume(); }, 5);
  });
  c.on('end', () => {
    console.log('all there:', got === sent, 'few chunks:', chunks < 30, 'at most 64 KB:', largest <= 65536);
    console.log('while paused:', whilePaused, 'bytesRead:', c.bytesRead);
    server.close();
    stopped();
  });
});

// The end of the data waits until a stopped socket is read again.
function stopped() {
  const server = net.createServer((c) => c.end('x'.repeat(200000)));
  server.listen(0, () => {
    const c = net.createConnection(server.address().port);
    let n = 0, ended = false;
    c.on('readable', () => {});
    c.on('end', () => { ended = true; });
    setTimeout(() => {
      console.log('ended while stopped:', ended, 'read less than all:', c.bytesRead < 200000);
      c.removeAllListeners('readable');
      c.on('data', (d) => { n += d.length; });
      c.on('close', () => { console.log('then:', n, ended); server.close(); });
      c.resume();
    }, 100);
  });
}
