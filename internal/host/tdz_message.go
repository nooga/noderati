package host

import (
	"regexp"

	"github.com/nooga/paserati/pkg/vm"
)

var internalNameRe = regexp.MustCompile(`^(Cannot access ')[^']*\x00([^\x00]*' before initialization)$`)

// cleanTDZMessages keeps the engine's names of module variables, the module's
// path and a NUL byte before the name itself, out of the error for using one
// too early. The engine makes that error with the realm's ReferenceError
// constructor, passed here.
func cleanTDZMessages(ctor vm.Value) {
	if ctor.Type() != vm.TypeNativeFunctionWithProps {
		return
	}
	native := ctor.AsNativeFunctionWithProps()
	construct := native.Fn
	native.Fn = func(args []vm.Value) (vm.Value, error) {
		if len(args) > 0 && args[0].IsString() {
			if m := internalNameRe.FindStringSubmatch(args[0].ToString()); m != nil {
				args = append([]vm.Value{vm.NewString(m[1] + m[2])}, args[1:]...)
			}
		}
		return construct(args)
	}
}
