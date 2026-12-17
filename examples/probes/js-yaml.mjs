// Real js-yaml@4 (an eslint dependency): load/dump round trips, anchors and
// merge keys, multi-document streams, custom tags and the error mark
// (compatboard probe).
import yaml from "js-yaml";

const doc = `
defaults: &d
  retries: 3
  tags: [a, b]
service:
  <<: *d
  name: "api"
  port: 8080
  ratio: 0.5
  on: yes
  nothing: ~
  when: 2024-02-29
  text: |
    line one
    line two
  folded: >
    folded
    text
list:
  - {k: v, n: 1}
  - [1, 2, 3]
`;
const data = yaml.load(doc);
console.log(JSON.stringify(data));
console.log(yaml.dump(data, { lineWidth: 40, sortKeys: true }));
console.log(JSON.stringify(yaml.loadAll("a: 1\n---\n- 2\n---\nplain").map((d) => d)));

const Point = new yaml.Type("!point", {
  kind: "sequence",
  construct: (d) => ({ x: d[0], y: d[1] }),
  instanceOf: Object,
  predicate: (o) => o && typeof o.x === "number" && typeof o.y === "number" && Object.keys(o).length === 2,
  represent: (o) => [o.x, o.y],
});
const schema = yaml.DEFAULT_SCHEMA.extend([Point]);
console.log(JSON.stringify(yaml.load("p: !point [3, 4]", { schema })));
console.log(yaml.dump({ p: { x: 1, y: 2 } }, { schema }).trim());

try {
  yaml.load("a: [1, 2\nb: 3");
} catch (e) {
  console.log(e.name, e.reason, e.mark.line, e.mark.column);
}
try {
  yaml.load("a: 1\na: 2");
} catch (e) {
  console.log(e.reason);
}
console.log(yaml.dump("multi\nline"), yaml.dump([null, true, 1.5, "yes", "1", ""]).trim().replace(/\n/g, "|"));
