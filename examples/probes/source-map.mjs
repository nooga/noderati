// Real source-map@0.6 (terser and source-map-support use it): build a map
// with SourceMapGenerator, serialize, consume it, look up positions both
// ways, iterate mappings and apply a map to another (compatboard probe).
import sm from "source-map";

const gen = new sm.SourceMapGenerator({ file: "out.js", sourceRoot: "/src" });
gen.addMapping({ generated: { line: 1, column: 0 }, original: { line: 1, column: 0 }, source: "a.js" });
gen.addMapping({ generated: { line: 1, column: 6 }, original: { line: 2, column: 4 }, source: "a.js", name: "foo" });
gen.addMapping({ generated: { line: 2, column: 0 }, original: { line: 1, column: 0 }, source: "b.js" });
gen.setSourceContent("a.js", "let a;\n    foo();\n");
const json = gen.toJSON();
console.log(JSON.stringify(json));
console.log(gen.toString() === JSON.stringify(json));

const c = new sm.SourceMapConsumer(json);
console.log(JSON.stringify(c.originalPositionFor({ line: 1, column: 7 })));
console.log(JSON.stringify(c.originalPositionFor({ line: 1, column: 7, bias: sm.SourceMapConsumer.LEAST_UPPER_BOUND })));
console.log(JSON.stringify(c.generatedPositionFor({ source: "a.js", line: 2, column: 4 })));
console.log(JSON.stringify(c.allGeneratedPositionsFor({ source: "a.js", line: 1 })));
console.log(c.sources.join(","), JSON.stringify(c.sourceContentFor("a.js")), c.sourceContentFor("zzz", true));
const seen = [];
c.eachMapping((m) => seen.push(`${m.generatedLine}:${m.generatedColumn}->${m.source}:${m.originalLine}:${m.originalColumn}${m.name ? ":" + m.name : ""}`));
console.log(seen.join(" "));

const outer = sm.SourceMapGenerator.fromSourceMap(new sm.SourceMapConsumer(json));
const inner = new sm.SourceMapGenerator({ file: "a.js" });
inner.addMapping({ generated: { line: 2, column: 4 }, original: { line: 7, column: 1 }, source: "orig.ts" });
outer.applySourceMap(new sm.SourceMapConsumer(inner.toJSON()), "a.js");
console.log(JSON.stringify(outer.toJSON().sources), outer.toJSON().mappings);

const node = new sm.SourceNode(1, 0, "x.js", ["const ", new sm.SourceNode(1, 6, "x.js", "x", "x"), " = 1;\n"]);
const r = node.toStringWithSourceMap({ file: "o.js" });
console.log(JSON.stringify(r.code), r.map.toString());
try {
  gen.addMapping({ generated: { line: 0, column: 0 } });
} catch (e) {
  console.log(e.message);
}
