package main

import "testing"

// Expected output captured from real Node (v26) running the same source.
func TestHostFeatures(t *testing.T) {
	cases := []struct {
		name string
		args []string
		out  string
		code int
	}{
		{"builtin globals in -p", []string{"-p", "[typeof fs, typeof path, typeof events, util.format('%d', 1)].join()"},
			"object,object,function,1\n", 0},
		{"assigning a builtin global replaces it", []string{"-e", "fs = 5; const os = 2; console.log(fs, os, Object.keys(globalThis).includes('path'))"},
			"5 2 false\n", 0},
		{"AbortSignal", []string{"-e", `
const out = [];
out.push(AbortSignal.abort() instanceof AbortSignal, AbortSignal.timeout(5) instanceof AbortSignal,
  AbortSignal.any([]) instanceof AbortSignal, new AbortController().signal.constructor === AbortSignal);
for (const make of [() => new AbortSignal(), () => AbortSignal()]) {
  try { make() } catch (e) { out.push(e.code) }
}
class C extends AbortController {}
const c = new C();
const f = () => {};
c.signal.addEventListener('abort', f);
c.signal.addEventListener('abort', () => {}, { once: true });
AbortSignal.any([c.signal]);
out.push(c instanceof C, events.listenerCount(c.signal, 'abort'), events.getEventListeners(c.signal, 'abort')[0] === f);
c.abort();
out.push(events.listenerCount(c.signal, 'abort'));
console.log(out.join());
`}, "true,true,true,true,ERR_ILLEGAL_CONSTRUCTOR,ERR_ILLEGAL_CONSTRUCTOR,true,2,true,1\n", 0},
		{"domain leaves the timer globals alone and follows callbacks", []string{"-e", `
const before = [setTimeout, setInterval, setImmediate, process.nextTick];
const domain = require('domain');
const after = [setTimeout, setInterval, setImmediate, process.nextTick];
console.log(before.every((f, i) => f === after[i]));
const d = domain.create();
d.on('error', (e) => console.log('caught', e.message, process.domain));
d.run(() => {
  Promise.resolve().then(() => setImmediate(() => { throw new Error('later'); }));
});
`}, "true\ncaught later undefined\n", 0},
		{"vm sandbox names in the first context", []string{"-e", "console.log(vm.runInNewContext('[assert, common].join()', { common: 'c', assert: 'a' }))"},
			"a,c\n", 0},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out, code := runCLI(t, c.args...)
			if out != c.out || code != c.code {
				t.Errorf("got %q (exit %d), want %q (exit %d)", out, code, c.out, c.code)
			}
		})
	}
}
