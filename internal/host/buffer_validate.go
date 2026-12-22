package host

import (
	_ "embed"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

//go:embed buffer_validate.js
var bufferValidateShim string

func init() {
	registerJSShim("noderati-internal:buffer-validate", bufferValidateShim)
}

// installBufferValidation puts buffer_validate.js's checks (Node's
// lib/buffer.js argument validation) in front of the Go Buffer statics,
// Buffer.prototype.copy and buffer.isAscii/isUtf8. The hot read/write
// methods validate in Go (buffer_methods.go).
func installBufferValidation(p *driver.Paserati) {
	rec, err := p.LoadModule("buffer", ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	bufCtor, ok := exports["Buffer"]
	if !ok {
		return
	}
	props := bufCtor.AsNativeFunctionWithProps()
	if props == nil || props.Properties == nil {
		return
	}
	statics := newJSValidators(p, "noderati-internal:buffer-validate", "statics")
	for name, length := range inOrder(map[string]int{"alloc": 3, "allocUnsafe": 1, "allocUnsafeSlow": 1, "byteLength": 2, "concat": 2}) {
		statics.wrapOwn(props.Properties, name, length)
	}
	if protoVal, ok := props.Properties.GetOwn("prototype"); ok {
		if proto := protoVal.AsPlainObject(); proto != nil {
			newJSValidators(p, "noderati-internal:buffer-validate", "proto").wrapOwn(proto, "copy", 4)
		}
	}
	mod := newJSValidators(p, "noderati-internal:buffer-validate", "module")
	var def *vm.PlainObject
	if d, ok := exports["default"]; ok && d.Type() == vm.TypeObject {
		def = d.AsPlainObject()
	}
	for _, name := range []string{"isAscii", "isUtf8"} {
		orig, ok := exports[name]
		if !ok || !orig.IsCallable() {
			continue
		}
		w := mod.wrap(name, 1, func() (vm.Value, error) { return orig, nil })
		exports[name] = w
		if def != nil {
			if dv, ok := def.GetOwn(name); ok && dv.StrictlyEquals(orig) {
				def.SetOwn(name, w)
			}
		}
	}
}
