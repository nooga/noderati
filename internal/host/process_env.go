package host

import (
	"os"
	"strings"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// processEnvScript makes process.env behave as Node's does: a Proxy over
// the plain object of variables that stores only strings, refuses symbols
// and accessors, and moves the zone Date uses when TZ is assigned (test
// setups commonly do `process.env.TZ = "UTC"`). Deleting TZ does not
// restore the system zone.
const processEnvScript = `(function (vars: any, setTZ: any, pendingDeprecation: boolean) {
  const inspect = Symbol.for("nodejs.util.inspect.custom");
  let warned = false;
  const refuse = (message: string) => {
    const error: any = new TypeError(message);
    error.code = "ERR_INVALID_OBJECT_DEFINE_PROPERTY";
    throw error;
  };
  const store = (name: any, value: any) => {
    if (typeof name === "symbol" || typeof value === "symbol") {
      throw new TypeError("Cannot convert a Symbol value to a string");
    }
    const type = typeof value;
    if (pendingDeprecation && !warned && type !== "string" && type !== "number" && type !== "boolean") {
      warned = true;
      (globalThis as any).process.emitWarning(
        "Assigning any value other than a string, number, or boolean to a process.env property is deprecated. " +
          "Please make sure to convert the value to a string before setting process.env with it.",
        "DeprecationWarning", "DEP0104");
    }
    const text = String(value);
    if (name === "") return true;
    Object.defineProperty(vars, name, { value: text, writable: true, enumerable: true, configurable: true });
    if (name === "TZ") setTZ(text);
    return true;
  };
  return new Proxy<any>(vars, {
    get(target: any, name: any, receiver: any): any {
      if (name === inspect) return () => ({ ...target });
      return typeof name === "symbol" ? undefined : Reflect.get(target, name, receiver);
    },
    set(target: any, name: any, value: any) { return store(name, value); },
    has(target: any, name: any) { return typeof name === "symbol" ? false : Reflect.has(target, name); },
    deleteProperty(target: any, name: any) { if (typeof name !== "symbol") delete target[name]; return true; },
    defineProperty(target: any, name: any, descriptor: any) {
      if ("get" in descriptor || "set" in descriptor) {
        refuse("'process.env' does not accept an accessor(getter/setter) descriptor");
      }
      if (!descriptor.configurable || !descriptor.writable || !descriptor.enumerable) {
        refuse("'process.env' only accepts a configurable, writable, and enumerable data descriptor");
      }
      return store(name, descriptor.value);
    },
  });
})`

// envVariables is the object behind process.env, given either it or the
// Proxy around it (or any other object).
func envVariables(v vm.Value) *vm.PlainObject {
	if v.Type() == vm.TypeProxy {
		v = v.AsProxy().Target()
	}
	return v.AsPlainObject()
}

// isProcessEnv reports whether v is the current process.env.
func isProcessEnv(vmInst *vm.VM, v vm.Value) bool {
	proc, ok := vmInst.GetGlobal("process")
	if !ok || proc.AsPlainObject() == nil {
		return false
	}
	env, ok := proc.AsPlainObject().GetOwn("env")
	return ok && env.StrictlyEquals(v)
}

// installProcessEnv puts the Proxy in place of the plain process.env.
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
	if env, err := vmInst.Call(fn, vm.Undefined, []vm.Value{envVal, setTZ, vm.BooleanValue(pendingDeprecation())}); err == nil {
		proc.AsPlainObject().SetOwn("env", env)
	}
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
