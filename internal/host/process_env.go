package host

import (
	"os"
	"strings"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// processEnvScript makes process.env.TZ live: Node (V8) moves the zone
// Date uses when TZ is assigned at run time, and test setups commonly do
// `process.env.TZ = "UTC"`. process.env is a plain object here (a Proxy
// would hide its keys from for...in, nooga/paserati#768), so TZ alone is an
// accessor; it is enumerable once it has a value. Deleting it does not
// restore the system zone.
const processEnvScript = `(function (env, setTZ) {
  let value = env.TZ;
  const define = (enumerable) => {
    Object.defineProperty(env, "TZ", {
      configurable: true,
      enumerable,
      get() { return value; },
      set(v) {
        value = String(v);
        setTZ(value);
        if (!enumerable) define(true);
      },
    });
  };
  define(value !== undefined);
})`

// installProcessEnv wires process.env.TZ to the engine's local zone.
func installProcessEnv(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	proc, ok := vmInst.GetGlobal("process")
	if !ok || proc.AsPlainObject() == nil {
		return
	}
	envVal, ok := proc.AsPlainObject().GetOwn("env")
	if !ok || envVal.AsPlainObject() == nil {
		return
	}
	fn, errs := p.RunScript(processEnvScript, "noderati:process-env")
	if len(errs) > 0 || !fn.IsCallable() {
		return
	}
	setTZ := vm.NewNativeFunction(1, false, "setTZ", func(args []vm.Value) (vm.Value, error) {
		applyTimeZone(argAt(args, 0).ToString())
		return vm.Undefined, nil
	})
	_, _ = vmInst.Call(fn, vm.Undefined, []vm.Value{envVal, setTZ})
}

var systemLocal = time.Local

// applyTimeZone points the engine's local time at the zone TZ names, as
// V8 does when TZ changes at run time: an empty TZ is the system zone, an
// unknown name is UTC.
func applyTimeZone(name string) {
	_ = os.Setenv("TZ", name)
	name = strings.TrimPrefix(name, ":")
	if name == "" {
		time.Local = systemLocal
		return
	}
	loc, err := time.LoadLocation(name)
	if err != nil {
		loc = time.UTC
	}
	time.Local = loc
}
