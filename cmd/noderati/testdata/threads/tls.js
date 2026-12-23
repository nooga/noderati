// TLS over sockets that come from another process: https in cluster workers,
// and connections and a server sent to a child, which speaks TLS on them.
const cluster = require("cluster"), https = require("https"), tls = require("tls"), net = require("net");
const { fork } = require("child_process");
const fs = require("fs"), path = require("path");
const pem = (n) => fs.readFileSync(path.join(__dirname, "../../../../internal/host/testdata/tlscerts", n + ".pem"));
const pair = { key: pem("plain-key"), cert: Buffer.concat([pem("plain-cert"), pem("inter-cert")]) };
const ca = pem("root-cert");

if (cluster.isWorker) {
  https.createServer(pair, (req, res) => {
    let n = 0;
    req.on("data", (d) => n += d.length).on("end", () => res.end(`${req.url} ${n} ${req.socket.encrypted} ${req.socket.getProtocol()}`));
  }).listen(0, "127.0.0.1");
} else if (process.argv[2] === "child") {
  const secure = (socket) => {
    const s = new tls.TLSSocket(socket, { isServer: true, ...pair });
    s.on("data", (d) => s.end(`child got ${d.length}`)).on("error", (e) => process.send({ error: e.code }));
  };
  let server;
  process.on("message", (m, handle) => {
    if (m === "socket") secure(handle);
    else if (m === "server") { server = handle.on("connection", secure); process.send("listening"); }
    else { server.close(); process.disconnect(); }
  });
} else {
  main();
}

function ask(port, body, options) {
  return new Promise((resolve) => {
    const c = tls.connect({ port, host: "127.0.0.1", ca, ...options }, () => c.write(body));
    let got = "";
    c.on("data", (d) => got += d).on("error", (e) => got += e.code).on("close", () => resolve(`${c.authorized} ${got}`));
  });
}

async function main() {
    if (process.argv[2] !== "sockets") {
    cluster.schedulingPolicy = process.argv[2] === "none" ? cluster.SCHED_NONE : cluster.SCHED_RR;
    const workers = [cluster.fork(), cluster.fork()];
    const port = (await Promise.all(workers.map((w) => new Promise((r) => w.on("listening", (a) => r(a.port))))))[0];
    const agent = new https.Agent({ keepAlive: true, maxSockets: 4, ca });
    const answers = await Promise.all(Array.from({ length: 24 }, (_, i) => new Promise((resolve) => {
      const req = https.request({ port, host: "127.0.0.1", agent, path: "/" + i, method: "POST" }, (res) => {
        let s = "";
        res.on("data", (d) => s += d).on("end", () => resolve(s));
      });
      req.on("error", (e) => resolve(e.code));
      req.end(Buffer.alloc(i * 10000));
    })));
    console.log(`cluster: ${answers.join(", ")}`);
    agent.destroy();
    console.log(`untrusted: ${await ask(port, "x", { ca: undefined })}`);
    await Promise.all(workers.map((w) => new Promise((r) => { w.on("exit", r); w.kill(); })));
    return;
  }

  const child = fork(__filename, ["child"]);
  // Without pauseOnConnect this process may read the ClientHello.
  const first = net.createServer({ pauseOnConnect: true }, (s) => child.send("socket", s)).listen(0, "127.0.0.1");
  await new Promise((r) => first.on("listening", r));
  const answers = await Promise.all(Array.from({ length: 20 }, (_, i) => ask(first.address().port, Buffer.alloc(i + 1))));
  console.log(`sockets: ${answers.join(", ")}`);
  first.close();
  const server = net.createServer().listen(0, "127.0.0.1");
  await new Promise((r) => server.on("listening", r));
  const { port } = server.address();
  child.send("server", server);
  await new Promise((r) => child.once("message", r));
  server.close();
  console.log(`server: ${(await Promise.all([1, 2, 3].map((n) => ask(port, Buffer.alloc(n))))).join(", ")}`);
  child.send("end");
  await new Promise((r) => child.on("exit", r));
}
