package host

import (
	"testing"

	"github.com/nooga/paserati/pkg/driver"
)

// Callbacks run before any later-queued timer.
func TestQueueMicrotaskRunsBeforeMacrotask(t *testing.T) {
	p := New([]string{"noderati"})
	p.SetSkipTypeCheck(true)
	val, errs := p.RunCode(`
		let order = [];
		queueMicrotask(() => order.push("microtask"));
		order.push("sync");
		await new Promise((resolve) => setTimeout(resolve, 20));
		order.join(",")
	`, driver.RunOptions{})
	if len(errs) > 0 {
		t.Fatalf("RunCode: %v", errs[0])
	}
	if val.ToString() != "sync,microtask" {
		t.Errorf("got %q, want %q", val.ToString(), "sync,microtask")
	}
}
