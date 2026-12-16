package host

import (
	_ "embed"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

//go:embed misc_validate.js
var miscValidateShim string

func init() {
	registerJSShim("noderati-internal:misc-validate", miscValidateShim)
}

// installMiscValidation puts misc_validate.js's checks in front of the
// Go-native util and os functions that Node validates.
func installMiscValidation(p *driver.Paserati) {
	for _, m := range []struct {
		module string
		fns    map[string]int
	}{
		{"util", map[string]int{"deprecate": 3}},
		{"os", map[string]int{"getPriority": 1, "setPriority": 2}},
	} {
		jv := newJSValidators(p, "noderati-internal:misc-validate", m.module)
		for name, length := range m.fns {
			wrapModuleExport(p, m.module, jv, name, length)
		}
	}
}

// wrapModuleExport replaces module's export name, and the default
// export's property of the same value, with jv's validating wrapper.
func wrapModuleExport(p *driver.Paserati, module string, jv *jsValidators, name string, length int) {
	rec, err := p.LoadModule(module, ".")
	if err != nil {
		return
	}
	exports := rec.GetExportValues()
	orig, ok := exports[name]
	if !ok || !orig.IsCallable() {
		return
	}
	w := jv.wrap(name, length, func() (vm.Value, error) { return orig, nil })
	exports[name] = w
	if d, ok := exports["default"]; ok && d.Type() == vm.TypeObject {
		if def := d.AsPlainObject(); def != nil {
			if dv, ok := def.GetOwn(name); ok && dv.StrictlyEquals(orig) {
				def.SetOwn(name, w)
			}
		}
	}
}
