package host

import (
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// processEnvScript makes process.env behave as Node's does: a Proxy over
// the plain object of variables that stores only strings, refuses symbols
// and accessors, and moves the zone Date uses when TZ is assigned (test
// setups commonly do `process.env.TZ = "UTC"`). Deleting TZ does not
// restore the system zone.
const processEnvScript = `(function (vars: any, setTZ: any, pendingDeprecation: boolean, isShared: any, sync: any, publish: any) {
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
    if (isShared()) sync();
    Object.defineProperty(vars, name, { value: text, writable: true, enumerable: true, configurable: true });
    if (isShared()) publish(name, text);
    if (name === "TZ") setTZ(text);
    return true;
  };
  return new Proxy<any>(vars, {
    ownKeys(target: any) { if (isShared()) sync(); return Reflect.ownKeys(target); },
    getOwnPropertyDescriptor(target: any, name: any) { if (isShared()) sync(); return Reflect.getOwnPropertyDescriptor(target, name); },
    get(target: any, name: any, receiver: any): any {
      if (isShared()) sync();
      if (name === inspect) return () => ({ ...target });
      return typeof name === "symbol" ? undefined : Reflect.get(target, name, receiver);
    },
    set(target: any, name: any, value: any) { return store(name, value); },
    has(target: any, name: any) { if (isShared()) sync(); return typeof name === "symbol" ? false : Reflect.has(target, name); },
    deleteProperty(target: any, name: any) { 
      if (typeof name === "symbol") return true;
      if (isShared()) publish(name);
      delete target[name];
      return true;
    },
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
	obj := v.AsPlainObject()
	if obj != nil {
		if view, ok := obj.InternalSlots().(*sharedEnvView); ok {
			view.sync()
		}
	}
	return obj
}

// sharedEnv is the environment of the threads that use one together: a
// worker started with SHARE_ENV and its parent. Each thread's process.env
// keeps its own object of variables, brought up to date before it is used.
type sharedEnv struct {
	mu      sync.Mutex
	version atomic.Int64
	names   []string
	values  map[string]string
}

type sharedEnvView struct {
	env  *sharedEnv
	seen int64
	vars *vm.PlainObject
}

func (v *sharedEnvView) sync() {
	if v.env.version.Load() == v.seen {
		return
	}
	v.env.mu.Lock()
	defer v.env.mu.Unlock()
	v.seen = v.env.version.Load()
	for _, name := range v.vars.OwnKeys() {
		if _, ok := v.env.values[name]; !ok {
			v.vars.DeleteOwn(name)
		}
	}
	for _, name := range v.env.names {
		v.vars.SetOwn(name, vm.NewString(v.env.values[name]))
	}
}

func (e *sharedEnv) set(name, value string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.values[name]; !ok {
		e.names = append(e.names, name)
	}
	e.values[name] = value
	e.version.Add(1)
}

func (e *sharedEnv) remove(name string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.values[name]; !ok {
		return
	}
	delete(e.values, name)
	e.names = slices.DeleteFunc(e.names, func(n string) bool { return n == name })
	e.version.Add(1)
}

// shareEnv makes this thread's process.env one that others can share.
func shareEnv(vars *vm.PlainObject) *sharedEnv {
	if view, ok := vars.InternalSlots().(*sharedEnvView); ok {
		return view.env
	}
	env := &sharedEnv{values: map[string]string{}}
	for _, name := range vars.OwnKeys() {
		v, _ := vars.GetOwn(name)
		env.set(name, v.ToString())
	}
	joinEnv(vars, env)
	return env
}

func joinEnv(vars *vm.PlainObject, env *sharedEnv) {
	view := &sharedEnvView{env: env, vars: vars}
	vars.SetInternalSlots(view)
	view.sync()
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
	vars := envVal.AsPlainObject()
	view := func() *sharedEnvView {
		v, _ := vars.InternalSlots().(*sharedEnvView)
		return v
	}
	isShared := vm.NewNativeFunction(0, false, "isShared", func([]vm.Value) (vm.Value, error) {
		return vm.BooleanValue(view() != nil), nil
	})
	sync := vm.NewNativeFunction(0, false, "sync", func([]vm.Value) (vm.Value, error) {
		view().sync()
		return vm.Undefined, nil
	})
	publish := vm.NewNativeFunction(2, false, "publish", func(args []vm.Value) (vm.Value, error) {
		if len(args) > 1 {
			view().env.set(args[0].ToString(), args[1].ToString())
		} else {
			view().env.remove(argAt(args, 0).ToString())
		}
		return vm.Undefined, nil
	})
	inWorker := optionsOf(vmInst).worker != nil
	setTZ := vm.NewNativeFunction(1, false, "setTZ", func(args []vm.Value) (vm.Value, error) {
		if inWorker { // the zone is the process's
			return vm.Undefined, nil
		}
		applyTimeZone(argAt(args, 0).ToString())
		return vm.Undefined, nil
	})
	if env, err := vmInst.Call(fn, vm.Undefined, []vm.Value{envVal, setTZ, vm.BooleanValue(pendingDeprecation(vmInst)), isShared, sync, publish}); err == nil {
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
