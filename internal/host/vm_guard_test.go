package host

import (
	"testing"

	"github.com/nooga/paserati/pkg/driver"
)

// A native loop is stopped too, which Node does not do for this one.
func TestVMTimeoutStopsNativeLoop(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	val, errs := p.RunCode(`
		import vm from "node:vm";
		let code;
		try {
			vm.runInNewContext("Array.prototype.indexOf.call({ length: 2 ** 53 - 1 }, 1)", {}, { timeout: 40 });
		} catch (e) { code = e.code; }
		code
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	if val.ToString() != "ERR_SCRIPT_EXECUTION_TIMEOUT" {
		t.Errorf("got %q", val.ToString())
	}
}
