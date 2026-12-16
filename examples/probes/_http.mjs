// Shared by the server probes: a plain node:http client, so a probe's
// verdict depends on the package under test and node:http, not on fetch.
import http from "node:http";

export function request(port, path, { method = "GET", body, headers = {} } = {}) {
  return new Promise((resolve, reject) => {
    const req = http.request(
      { host: "127.0.0.1", port, path, method, headers: body ? { "content-type": "application/json", ...headers } : headers },
      (res) => {
        let data = "";
        res.setEncoding("utf8");
        res.on("data", (c) => (data += c));
        res.on("end", () => resolve({ status: res.statusCode, type: res.headers["content-type"], body: data }));
      },
    );
    req.on("error", reject);
    if (body) req.write(typeof body === "string" ? body : JSON.stringify(body));
    req.end();
  });
}

export function show(label, r) {
  console.log(`${label} -> ${r.status} ${r.type ?? ""} ${r.body}`);
}
