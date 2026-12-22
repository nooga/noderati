'use strict';
// What a file that does not compile throws, and what the process prints.
const fs = require('fs'), os = require('os'), path = require('path');
const { spawnSync } = require('child_process');
const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'syntax-'));
const place = (text) => text.split('\n').slice(0, 5).join('\n').replaceAll(/(?:file:\/\/)?\S*(?=[/\\]\w+\.\w+:\d)/g, (m) => (m.startsWith('file:') ? 'URL' : 'DIR'));

let n = 0;
for (const code of ['foo bar;', 'if (a b) {}', '({ key: a b })', '[a b]', 'const x;', 'a = ;', 'class A { x y }', 'x => { ) }',
  'function f() {', 'x = {', 'for (;;', 'let q = 2;', 'export const a = 1;', 'import a from "fs";']) {
  const file = path.join(dir, `m${n++}.cjs`);
  fs.writeFileSync(file, `let q = 1;\n${code}\n`);
  try { require(file); } catch (e) { console.log(e.name, '|', e.message, '|', e instanceof SyntaxError); console.log(place(e.stack)); }
}
// These have the marker elsewhere in Node.
for (const code of ['f(a b);', "console.log('PI: ' Math.PI);", 'const a b = 1;', '--1;', '1++;', '1 = 2;']) {
  const file = path.join(dir, `m${n++}.cjs`);
  fs.writeFileSync(file, `let q = 1;\n${code}\n`);
  try { require(file); } catch (e) { console.log(e.message, '|', place(e.stack).split('\n', 2).join('|')); }
}

const run = (...args) => {
  const { stderr, status } = spawnSync(process.execPath, args, { cwd: dir, encoding: 'utf8' });
  console.log(status, place(stderr.replaceAll(/^(?:\(|Expected ).*\n/gm, ''))); // no warnings, nor what Node's type stripper says
};
fs.writeFileSync(path.join(dir, 'broken.mjs'), 'export const a = 1;\nfoo bar;\n');
fs.writeFileSync(path.join(dir, 'imports.mjs'), 'import "./broken.mjs";\n');
run('broken.mjs');
run('imports.mjs');
run('m0.cjs');
run('-e', 'let a;\nfoo bar');
const { stderr } = spawnSync(process.execPath, [path.join(dir, 'm12.cjs')], { encoding: 'utf8' });
console.log(/^\(node:\d+\) (Warning: Failed to load the ES module): .*m12\.cjs(\. .*)$/m.exec(stderr)?.slice(1));
fs.rmSync(dir, { recursive: true });
