// Real rollup (the wasm-node build, as vite uses it): bundle an in-memory
// module graph with a resolve/load/transform plugin, tree-shake, emit ESM
// and CJS, code-split a dynamic import and report warnings (compatboard probe).
import { rollup } from "rollup";

const files = {
  "main.js": `import { used, Counter } from "./lib.js";\nimport def from "./def.js";\nconsole.log(used(2), new Counter().inc().n, def);\nexport const lazy = () => import("./lazy.js");`,
  "lib.js": `export const used = (x) => x * 21;\nexport const unused = () => "dropped";\nexport class Counter { n = 0; inc() { this.n++; return this; } }`,
  "def.js": `export default "default-export";\nconsole.log("side effect kept");`,
  "lazy.js": `export default function lazy() { return "loaded"; }`,
};
const memory = {
  name: "memory",
  resolveId(id, importer) {
    if (id.startsWith("./")) return id.slice(2);
    return files[id] !== undefined ? id : null;
  },
  load(id) {
    return files[id] ?? null;
  },
  transform(code, id) {
    return id === "def.js" ? code.replace("default-export", "default-transformed") : null;
  },
};

const warnings = [];
const bundle = await rollup({ input: "main.js", plugins: [memory], onwarn: (w) => warnings.push(w.code) });
console.log("modules:", bundle.watchFiles.sort().join(","));
for (const format of ["es", "cjs"]) {
  const { output } = await bundle.generate({ format, dir: "dist", chunkFileNames: "[name].js", exports: "named" });
  console.log(`--- ${format}: ${output.map((o) => o.fileName).join(" ")}`);
  for (const o of output) {
    console.log(`// ${o.fileName} exports=${JSON.stringify(o.exports ?? [])}`);
    console.log(o.code.trim());
  }
}
await bundle.close();

try {
  await rollup({ input: "missing.js", plugins: [{ name: "none", resolveId: () => null, load: () => null }], onwarn() {} });
} catch (e) {
  console.log("error:", e.code, e.message.split("\n")[0]);
}
console.log("warnings:", JSON.stringify(warnings));
