package host

import (
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// jsValidators fronts Go-implemented builtins with argument validation
// written in JS (a port of the matching lib/*.js checks): wrap(name, ...)
// returns a function that calls table[name] from the shim module spec
// with the call's this and arguments, then the real function. A validator
// throws Node's error for bad arguments and may return a replacement
// argument array. The shim loads on the first wrapped call.
type jsValidators struct {
	vmInst *vm.VM
	lazy   *lazyJSModule
	table  string
	tbl    vm.Value
	loaded bool
}

func newJSValidators(p *driver.Paserati, spec, table string) *jsValidators {
	return &jsValidators{vmInst: p.GetVM(), lazy: &lazyJSModule{p: p, spec: spec}, table: table, tbl: vm.Undefined}
}

func (jv *jsValidators) validator(name string) vm.Value {
	if !jv.loaded {
		t, err := jv.lazy.get(jv.table)
		if err != nil {
			return vm.Undefined
		}
		jv.tbl, jv.loaded = t, true
	}
	v, err := jv.vmInst.GetProperty(jv.tbl, name)
	if err != nil || !v.IsCallable() {
		return vm.Undefined
	}
	return v
}

// wrap returns the validating wrapper for name around whatever target()
// yields at call time. The wrapper is constructible (a plain Node
// function is), reports length, and has a property table.
func (jv *jsValidators) wrap(name string, length int, target func() (vm.Value, error)) vm.Value {
	vmInst := jv.vmInst
	return vm.NewConstructorWithProps(length, true, name, func(args []vm.Value) (vm.Value, error) {
		this := vmInst.GetThis()
		if check := jv.validator(name); check.IsCallable() {
			res, err := vmInst.Call(check, this, args)
			if err != nil {
				return vm.Undefined, err
			}
			if res.Type() == vm.TypeArray {
				arr := res.AsArray()
				args = make([]vm.Value, arr.Length())
				for i := range args {
					args[i] = arr.Get(i)
				}
			}
		}
		fn, err := target()
		if err != nil {
			return vm.Undefined, err
		}
		return vmInst.Call(fn, this, args)
	})
}

// wrapOwn replaces obj's own function property name with its validating
// wrapper (keeping enumerability), when obj has one.
func (jv *jsValidators) wrapOwn(obj *vm.PlainObject, name string, length int) {
	orig, ok := obj.GetOwn(name)
	if !ok || !orig.IsCallable() {
		return
	}
	_, _, enumerable, _, _ := obj.GetOwnDescriptor(name)
	w := jv.wrap(name, length, func() (vm.Value, error) { return orig, nil })
	yes := true
	obj.DefineOwnProperty(name, w, &yes, &enumerable, &yes)
}
