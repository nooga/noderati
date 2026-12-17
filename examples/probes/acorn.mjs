// Real acorn@8 (used by eslint and vite): parse modern syntax to an ESTree,
// locations and ranges, tokenizer, comments, error positions and a
// hand-written walk (compatboard probe).
import * as acorn from "acorn";

const src = `
import { a as b } from "mod";
export default class Foo extends Base {
  #priv = 1;
  static async *gen(x = 1, ...rest) { yield* rest; }
  get v() { return this.#priv ?? 0n; }
}
const t = \`x\${b}y\`, re = /a(?<n>b)/gu, o = { ...b, [t]: 1, async m() {} };
label: for (const [k, v] of Object.entries(o)) { if (k) continue label; }
a ||= b?.c?.[0]?.(1) ** 2;
`;
const comments = [];
const ast = acorn.parse(src, {
  ecmaVersion: "latest",
  sourceType: "module",
  locations: true,
  ranges: true,
  onComment: comments,
});
console.log(ast.type, ast.body.map((n) => n.type).join(","));
const counts = {};
(function walk(n) {
  if (!n || typeof n.type !== "string") return;
  counts[n.type] = (counts[n.type] || 0) + 1;
  for (const k of Object.keys(n)) {
    const v = n[k];
    if (Array.isArray(v)) v.forEach(walk);
    else if (v && typeof v === "object") walk(v);
  }
})(ast);
console.log(JSON.stringify(Object.fromEntries(Object.entries(counts).sort())));
const cls = ast.body[1].declaration;
console.log(cls.id.name, cls.loc.start.line, cls.loc.end.line, cls.range[1] - cls.range[0], cls.body.body.map((m) => m.type + ":" + (m.key.name ?? m.key.type)).join(" "));

const toks = [...acorn.tokenizer("let x = 1 + 'a' // c", { ecmaVersion: 2022 })];
console.log(toks.map((t) => t.type.label).join(" "));
console.log(comments.length, JSON.stringify(acorn.parse("/* hi */ 1 // end", { ecmaVersion: 2022, onComment: comments }).body.length), comments.at(-1).type);

for (const bad of ["let let = 1", "a b", "const x;", "function (", "x = {a:1,,}"]) {
  try {
    acorn.parse(bad, { ecmaVersion: "latest" });
  } catch (e) {
    console.log(e.name, e.pos, e.loc.line, e.loc.column, e.message);
  }
}
console.log(acorn.isIdentifierStart(0x41), acorn.isIdentifierChar(0x2d), acorn.version);
console.log(acorn.parseExpressionAt("1 + (2 * 3) rest", 0, { ecmaVersion: 2022 }).end);
