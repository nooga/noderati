package host

// http1_binding.go exposes http1_parser.go to JS as
// globalThis.__noderatiHttp1Binding.newParser(). The JS class HTTPParser
// in http1_prelude.js (Node's internalBinding('http_parser').HTTPParser)
// drives it: feed() the bytes of one execute(), then next() until it says
// it needs more, running Node's parser callbacks for each event.

import (
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/runtime"
	"github.com/nooga/paserati/pkg/vm"
)

func installHTTP1Natives(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok || gt.AsPlainObject() == nil {
		return
	}
	o := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	o.SetOwn("newParser", vm.NewNativeFunction(0, false, "newParser", func(args []vm.Value) (vm.Value, error) {
		return vm.NewValueFromPlainObject(newH1ParserObject(vmInst)), nil
	}))
	// processTicks runs the nextTick and microtask queues to empty, as
	// Node does when a native callback (MakeCallback) returns to the
	// event loop. A consumed parser calls it after each parser callback.
	o.SetOwn("processTicks", vm.NewNativeFunction(0, false, "processTicks", func(args []vm.Value) (vm.Value, error) {
		if rt := vmInst.GetAsyncRuntime(); rt != nil {
			runTicks(rt)
		}
		return vm.Undefined, nil
	}))
	o.SetOwn("methods", strArray(h1HTTPMethods))
	o.SetOwn("allMethods", strArray(h1AllMethods))
	gt.AsPlainObject().SetOwn("__noderatiHttp1Binding", vm.NewValueFromPlainObject(o))
}

// runTicks empties the process.nextTick queue, with what is added to it on the
// way, then runs the promise jobs, and so on until nothing is left. The limits
// are for programs that never stop adding.
func runTicks(rt runtime.AsyncRuntime) {
	for i := 0; i < 10000; i++ {
		ticks := false
		for n := 0; n < 10000 && rt.RunNextTicks(); n++ {
			ticks = true
		}
		if !rt.RunUntilIdle() && !ticks {
			return
		}
	}
}

func newH1ParserObject(vmInst *vm.VM) *vm.PlainObject {
	p := newH1Parser()
	obj := vm.NewObject(vmInst.ObjectPrototype).AsPlainObject()
	fn := func(name string, arity int, f func(args []vm.Value) vm.Value) {
		obj.SetOwn(name, vm.NewNativeFunction(arity, true, name, func(args []vm.Value) (vm.Value, error) {
			return f(args), nil
		}))
	}
	fn("init", 3, func(args []vm.Value) vm.Value {
		p.init(int(argAt(args, 0).ToFloat()), int(argAt(args, 1).ToFloat()), uint32(argAt(args, 2).ToFloat()))
		return vm.Undefined
	})
	fn("feed", 1, func(args []vm.Value) vm.Value {
		p.feed(valueToBytes(vmInst, argAt(args, 0)))
		return vm.Undefined
	})
	fn("next", 0, func(args []vm.Value) vm.Value {
		return vm.NumberValue(float64(p.next()))
	})
	// pos: bytes of the current feed consumed so far.
	fn("pos", 0, func(args []vm.Value) vm.Value {
		return vm.NumberValue(float64(p.pos))
	})
	fn("bodyStart", 0, func(args []vm.Value) vm.Value {
		return vm.NumberValue(float64(p.bodyStart))
	})
	fn("bodyEnd", 0, func(args []vm.Value) vm.Value {
		return vm.NumberValue(float64(p.bodyEnd))
	})
	fn("takePairs", 0, func(args []vm.Value) vm.Value {
		pairs := p.takePairs()
		out := make([]vm.Value, len(pairs))
		for i, s := range pairs {
			out[i] = vm.NewString(fromLatin1(s))
		}
		return vm.NewArrayWithArgs(out)
	})
	fn("url", 0, func(args []vm.Value) vm.Value {
		s := fromLatin1(string(p.url))
		p.url = p.url[:0]
		return vm.NewString(s)
	})
	// head: [major, minor, method|-1, status, statusMessage, upgrade,
	// shouldKeepAlive, flushed]
	fn("head", 0, func(args []vm.Value) vm.Value {
		return vm.NewArrayWithArgs([]vm.Value{
			vm.NumberValue(float64(p.major)),
			vm.NumberValue(float64(p.minor)),
			vm.NumberValue(float64(p.method)),
			vm.NumberValue(float64(p.status)),
			vm.NewString(fromLatin1(string(p.statusMsg))),
			vm.BooleanValue(p.upgrade),
			vm.BooleanValue(p.keepAlive),
			vm.BooleanValue(p.flushed),
		})
	})
	fn("afterHeaders", 1, func(args []vm.Value) vm.Value {
		p.afterHeaders(int(argAt(args, 0).ToFloat()))
		return vm.Undefined
	})
	fn("error", 0, func(args []vm.Value) vm.Value {
		return vm.NewArrayWithArgs([]vm.Value{vm.NewString(p.errCode), vm.NewString(p.errReason)})
	})
	// finish: 0 nothing, 1 a message completed at EOF, 2 error (see error()).
	fn("finish", 0, func(args []vm.Value) vm.Value {
		complete, code, reason := p.finish()
		if code != "" {
			p.errCode, p.errReason = code, reason
			return vm.NumberValue(2)
		}
		if complete {
			return vm.NumberValue(1)
		}
		return vm.NumberValue(0)
	})
	fn("inProgress", 0, func(args []vm.Value) vm.Value {
		return vm.BooleanValue(p.messageInProgress())
	})
	fn("release", 0, func(args []vm.Value) vm.Value {
		p.data = nil
		return vm.Undefined
	})
	return obj
}
