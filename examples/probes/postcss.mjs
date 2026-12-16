// Real postcss@8: parse, walk and mutate the AST with a custom plugin,
// stringify, source maps, and a CssSyntaxError (compatboard probe).
import postcss from "postcss";

const css = `
@media (min-width: 600px) {
  .a, .b > .c { color: red; margin: 0 auto !important }
}
/* comment */
.btn:hover { background: url("x.png") no-repeat; transition: all .2s }
:root { --gap: 4px }
`;

const prefixer = {
  postcssPlugin: "probe-prefix",
  Rule(rule) {
    if (!rule.selector.startsWith(".ns ")) rule.selectors = rule.selectors.map((s) => (s.startsWith(":root") ? s : ".ns " + s));
  },
  Declaration: {
    transition(decl) {
      decl.cloneBefore({ prop: "-webkit-transition" });
    },
  },
  AtRule: {
    media(at) {
      at.params = at.params.replace("600px", "37.5em");
    },
  },
};

const result = await postcss([prefixer]).process(css, { from: "in.css", to: "out.css", map: { inline: false, annotation: false } });
console.log(result.css);
const map = result.map.toJSON();
console.log("map:", map.version, JSON.stringify(map.sources), map.mappings.length > 0);
const root = postcss.parse(css);
const decls = [];
root.walkDecls((d) => decls.push(`${d.prop}=${d.value}${d.important ? "!" : ""}`));
console.log("decls:", JSON.stringify(decls));
console.log("nodes:", root.nodes.map((n) => n.type).join(","));
console.log("json roundtrip:", postcss.fromJSON(root.toJSON()).toString() === root.toString());
try {
  postcss.parse(".a { color: red", { from: "bad.css" });
} catch (e) {
  console.log("error:", e.name, e.reason, e.line, e.column);
}
