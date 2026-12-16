// Real, unmodified express@4: routing, params, query parsing, the JSON body
// parser and a 404 handler, exercised by its own client requests. Listens
// on an ephemeral port and closes itself (compatboard probe).
import express from "express";
import { request, show } from "./probes/_http.mjs";

const app = express();
app.use(express.json());

app.get("/", (req, res) => {
  res.send("hello from express");
});

app.get("/users/:id", (req, res) => {
  res.json({ id: req.params.id, query: req.query });
});

app.post("/echo", (req, res) => {
  res.json({ received: req.body });
});

app.use((req, res) => {
  res.status(404).json({ error: "not found" });
});

const server = app.listen(0, "127.0.0.1", async () => {
  const { port } = server.address();
  console.log("express listening");
  show("GET /", await request(port, "/"));
  show("GET /users/42?x=1&y=two", await request(port, "/users/42?x=1&y=two"));
  show("POST /echo", await request(port, "/echo", { method: "POST", body: { a: [1, 2], b: "c" } }));
  show("GET /missing", await request(port, "/missing"));
  server.close(() => console.log("closed"));
});
