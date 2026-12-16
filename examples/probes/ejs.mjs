// Real ejs: escaping, raw output, loops, includes from disk, custom
// delimiters, renderFile with async and a compile error (compatboard probe).
import ejs from "ejs";
import { mkdtempSync, writeFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";

const dir = mkdtempSync(join(tmpdir(), "ejs-probe-"));
writeFileSync(join(dir, "item.ejs"), "<li><%= item.name %> (<%= item.qty %>)</li>");
writeFileSync(join(dir, "page.ejs"), "<h1><%= title %></h1>\n<ul>\n<% items.forEach(function (item) { -%>\n  <%- include('item', { item }) %>\n<% }) -%>\n</ul>\n<%- raw %>\n");

console.log(ejs.render("Hello <%= name %>! <%- html %> <%# comment %>", { name: "<b>world</b>", html: "<i>raw</i>" }));
console.log(ejs.render("<?= a + b ?>", { a: 1, b: 2 }, { delimiter: "?" }));
const fn = ejs.compile("<% for (let i = 0; i < n; i++) { %><%= i %>,<% } %>");
console.log(fn({ n: 5 }));
console.log(await ejs.renderFile(join(dir, "page.ejs"), {
  title: "Inventory & stock",
  items: [{ name: "apple", qty: 3 }, { name: "<pear>", qty: 0 }],
  raw: "<footer/>",
}));
console.log(await ejs.render("<%= await Promise.resolve(42) %>", {}, { async: true }));
try {
  ejs.render("<% if (x) { %>unclosed", { x: 1 });
} catch (e) {
  console.log("compile error:", e.name);
}
rmSync(dir, { recursive: true, force: true });
