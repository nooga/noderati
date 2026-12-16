// Real terser@5: minify with mangling/compression, options for ecma
// target and keep_fnames, name cache, source maps, and a parse error
// (compatboard probe).
import { minify } from "terser";

const code = `
export function computeTotal(items, taxRate = 0.2) {
  let total = 0;
  for (const item of items) {
    if (item.qty > 0) {
      total += item.price * item.qty;
    }
  }
  const unused = "dead";
  return Math.round(total * (1 + taxRate) * 100) / 100;
}
class Cart { constructor() { this.items = []; } add(i) { this.items.push(i); return this; } get size() { return this.items.length; } }
export const cart = new Cart().add({ price: 3, qty: 2 });
console.log(computeTotal(cart.items), DEBUG ? "debug" : "prod");
`;

const r1 = await minify(code, { module: true, compress: { global_defs: { DEBUG: false }, passes: 2 }, mangle: true });
console.log("default:", r1.code);
const r2 = await minify(code, { module: true, compress: false, mangle: { keep_fnames: true }, format: { beautify: true, indent_level: 2 } });
console.log("beautified:\n" + r2.code);
const r3 = await minify({ "a.js": "function add(first, second) { return first + second }", "b.js": "console.log(add(1, 2))" }, { toplevel: true, sourceMap: { filename: "out.js", url: "out.js.map" } });
console.log("toplevel:", r3.code);
const map = JSON.parse(r3.map);
console.log("map:", map.version, JSON.stringify(map.sources), JSON.stringify(map.names), map.mappings);
const r4 = await minify("var x = () => ({ a: 1 }); var y = `t${x().a}`; console.log(y)", { ecma: 5, compress: { arrows: false } });
console.log("ecma5:", r4.code);
try {
  await minify("function (", {});
} catch (e) {
  console.log("error:", e.name, e.message, e.line, e.col);
}
