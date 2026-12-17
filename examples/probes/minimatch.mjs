// Real minimatch@10: glob matching, braces, extglobs, classes, negation,
// makeRe, filter and the parsed-set API (compatboard probe).
import { minimatch, Minimatch, filter, makeRe, braceExpand, escape } from "minimatch";

const cases = [
  ["a/b/c.js", "a/**/*.js"],
  ["a/b/c.js", "a/*/c.{js,ts}"],
  ["a/b/c.ts", "a/*/c.{js,ts}"],
  [".hidden", "*"],
  [".hidden", "*", { dot: true }],
  ["foo.txt", "!(bar).txt"],
  ["bar.txt", "!(bar).txt"],
  ["file7.log", "file[0-9].log"],
  ["file7.log", "file[[:alpha:]].log"],
  ["a/b", "a/b/"],
  ["A.JS", "*.js", { nocase: true }],
  ["x/y/z", "**", {}],
  ["src/a.test.js", "src/**/!(*.test).js"],
  ["a\\b", "a/b", { windowsPathsNoEscape: true }],
  ["ab", "+(a|b)"],
  ["abc", "a?c"],
  ["a/b/c/d", "a/**/d"],
  ["a/d", "a/**/d"],
];
for (const [p, g, o] of cases) console.log(JSON.stringify(p), g, minimatch(p, g, o));

console.log(braceExpand("a{1..3}b{x,y}").join(" "));
console.log(String(makeRe("src/**/*.{ts,tsx}")));
console.log(["a.js", "b.ts", "c.js"].filter(filter("*.js")).join(","));
const m = new Minimatch("a/{b,c}/*.js");
console.log(m.set.length, m.negate, m.match("a/c/x.js"), m.hasMagic());
console.log(minimatch.match(["a.js", "b.md", "c.js"], "*.js").join(","));
console.log(escape("a*b?[c]"), minimatch("a*b?[c]", escape("a*b?[c]")));
console.log(minimatch("a", "!a"), minimatch("b", "!a"), minimatch("#x", "#x"), minimatch("#x", "#x", { nocomment: true }));
