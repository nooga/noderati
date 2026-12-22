// A worker does not outlive its primary, whatever it is busy with.
const cluster = require('cluster');
if (cluster.isWorker) {
  setInterval(() => {}, 1000);
  cluster.worker.on('disconnect', () => require('fs').writeSync(2, 'disconnected\n'));
  process.on('exit', (code) => require('fs').writeSync(2, `worker exit ${code}\n`));
} else {
  cluster.fork().on('online', function() {
    require('fs').writeSync(1, `pid ${this.process.pid}\n`);
    process.kill(process.pid, 'SIGKILL');
  });
}
