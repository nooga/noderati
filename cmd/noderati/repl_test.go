package main

import "testing"

// A REPL over a fake terminal or plain streams, as programs embed it.
func TestREPL(t *testing.T) {
	const setup = `
const repl = require('repl');
const { PassThrough } = require('stream');
const input = new PassThrough(), output = new PassThrough();
let out = '';
output.on('data', (d) => out += d);
const server = repl.start({ input, output, terminal: false, prompt: '' });
`
	cases := []struct {
		name, script, out string
	}{
		{"values, underscore and errors", `
input.write('var a = 2\na * 3\n_\nthrow null\nnope()\n');
setImmediate(() => process.stdout.write(out));
`, "undefined\n6\n6\nUncaught null\nUncaught ReferenceError: nope is not defined\n"},
		{"await keeps the declared name and the line order", `
input.write('const b = await Promise.resolve(7)\nb\n');
setTimeout(() => process.stdout.write(out), 10);
`, "undefined\n7\n"},
		{"errors from callbacks", `
input.write('void setImmediate(() => { throw new Error("later") })\n');
setTimeout(() => process.stdout.write(out), 10);
`, "undefined\nUncaught Error: later\n"},
		{"completion", `
server.complete('var x = Math.fl', (_, r) => console.log(JSON.stringify(r)));
server.complete('.he', (_, r) => console.log(JSON.stringify(r)));
server.complete('for (const k of x) {', (_, r) => console.log(r[1] === ''));
server.close();
`, "[[\"Math.floor\"],\"Math.fl\"]\n[[\"help\"],\"he\"]\ntrue\n"},
		{"terminal editing", `
const tty = new PassThrough();
const lines = [];
const rl = require('readline').createInterface({ input: tty, output: new PassThrough(), terminal: true });
rl.on('line', (l) => lines.push(l));
tty.write('ac');
tty.write('\x1b[D');
tty.write('b\r');
tty.write('\x1b[A\r');
setImmediate(() => { console.log(lines.join()); rl.close(); server.close(); });
`, "abc,abc\n"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, code := runCLI(t, "-e", setup+c.script)
			if out != c.out || code != 0 {
				t.Errorf("got %q (exit %d), want %q", out, code, c.out)
			}
		})
	}
}
