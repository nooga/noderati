package host

import (
	"slices"

	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// sessionOptions is what a session is started with besides process.argv: the
// command line's options for the main thread, the Worker constructor's for a
// worker.
type sessionOptions struct {
	execArgv    []string // process.execArgv
	nodeOptions []string // from NODE_OPTIONS: act alike, but do not show up
	worker      *workerState
	channel     *inheritedChannel // to the process that forked this one
}

// optionsOf returns the options the VM's session was started with.
func optionsOf(vmInst *vm.VM) *sessionOptions {
	if s, ok := processStates.Load(vmInst); ok && s.(*processState).options != nil {
		return s.(*processState).options
	}
	return &sessionOptions{execArgv: ExecArgv, nodeOptions: NodeOptions}
}

func hasExecArg(vmInst *vm.VM, flag string) bool {
	o := optionsOf(vmInst)
	return slices.Contains(o.execArgv, flag) || slices.Contains(o.nodeOptions, flag)
}

// all are the options in the order they apply.
func (o *sessionOptions) all() []string {
	return append(append([]string(nil), o.nodeOptions...), o.execArgv...)
}

// preloads are the modules the options say to load before the program.
func (o *sessionOptions) preloads() (requires, loaders, imports []string) {
	all := o.all()
	for i := 0; i < len(all); i++ {
		name, value, hasValue := cutOption(all[i])
		var list *[]string
		switch name {
		case "-r", "--require":
			list = &requires
		case "--loader", "--experimental-loader":
			list = &loaders
		case "--import":
			list = &imports
		default:
			continue
		}
		if !hasValue {
			if i++; i == len(all) {
				break
			}
			value = all[i]
		}
		*list = append(*list, value)
	}
	return requires, loaders, imports
}

func cutOption(arg string) (name, value string, hasValue bool) {
	for i := 0; i < len(arg); i++ {
		if arg[i] == '=' {
			return arg[:i], arg[i+1:], true
		}
	}
	return arg, "", false
}

// New builds a Paserati session with Node-like process, timers, and builtins.
func New(argv []string) *driver.Paserati {
	return newSession(argv, &sessionOptions{execArgv: ExecArgv, nodeOptions: NodeOptions})
}

// knownNodeOption reports whether name is an option of Node's.
func knownNodeOption(name string) bool {
	return name == "-r" || name == "-C" || slices.Contains(nodeEnvironmentFlags, name)
}
