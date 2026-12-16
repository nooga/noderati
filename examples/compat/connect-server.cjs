// Real Connect (npm `connect`), unmodified, running on noderati's
// http.createServer. `app.listen(port, cb)` internally calls
// `http.createServer(this).listen(port, cb)` - connect's own `listen()`
// (see node_modules/connect/index.js) - so this exercises createServer
// through connect's own code path, not a hand-rolled one. It listens on an
// ephemeral port, requests two routes itself and closes (compatboard probe).
const connect = require("connect");
const http = require("node:http");

const app = connect();

app.use("/", function (req, res, next) {
  console.log(`[connect] ${req.method} ${req.url}`);
  next();
});

app.use("/hello", function (req, res) {
  res.setHeader("Content-Type", "text/plain");
  res.end("Hello from Connect on noderati!\n");
});

app.use(function (req, res) {
  res.statusCode = 404;
  res.end("not found\n");
});

function get(port, path) {
  return new Promise((resolve, reject) => {
    http.get({ host: "127.0.0.1", port, path }, (res) => {
      let body = "";
      res.setEncoding("utf8");
      res.on("data", (c) => (body += c));
      res.on("end", () => resolve(`${res.statusCode} ${res.headers["content-type"] ?? ""} ${JSON.stringify(body)}`));
    }).on("error", reject);
  });
}

const server = app.listen(0, "127.0.0.1", async () => {
  const { port } = server.address();
  console.log("Connect app listening");
  console.log("GET /hello ->", await get(port, "/hello"));
  console.log("GET /nope ->", await get(port, "/nope"));
  server.close(() => console.log("closed"));
});
