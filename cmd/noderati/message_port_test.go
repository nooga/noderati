package main

import (
	"os"
	"path/filepath"
	"testing"
)

// MessagePort's onmessage handler (an accessor on MessagePort.prototype)
// and addEventListener('message') both start the port and get a
// MessageEvent; setting onmessage to null removes the handler. The
// expected output was captured from Node v26 running the same script.
func TestMessagePortEventHandlers(t *testing.T) {
	script := filepath.Join(t.TempDir(), "mp.js")
	src := `const { port1, port2 } = new MessageChannel();
port1.addEventListener('message', (e) => { console.log('ael', e.constructor.name, e.data); port1.close(); });
port2.postMessage('x');
const c = new MessageChannel();
console.log('onmessage' in c.port1, Object.hasOwn(c.port1, 'onmessage'), typeof Object.getOwnPropertyDescriptor(Object.getPrototypeOf(c.port1), 'onmessage')?.set, c.port1.onmessage);
const h = (e) => { console.log('onmessage', e.data, this === undefined); c.port1.onmessage = null; console.log('after null', c.port1.onmessage); c.port1.close(); };
c.port1.onmessage = h;
console.log(c.port1.onmessage === h);
c.port2.postMessage({ y: 2 });
process.on('exit', () => console.log('exit'));
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	want := `true false function null
true
ael MessageEvent x
onmessage { y: 2 } false
after null null
exit
`
	if out, code := runCLI(t, script); out != want || code != 0 {
		t.Errorf("got %q (status %d), want %q", out, code, want)
	}
}
