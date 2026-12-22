package host

import (
	"fmt"
	"path/filepath"
	"strings"

	whatwg "github.com/nlnwa/whatwg-url/url"
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// installImportMeta gives every module Node's import.meta: a null-prototype
// object with dirname and filename (for modules that are files), main,
// resolve and url, in that order.
func installImportMeta(p *driver.Paserati) {
	l := loaderFor(p)
	p.GetVM().SetImportMetaHook(func(modulePath string, meta *vm.DictObject) {
		if l.vm != nil && l.vm.importMeta(modulePath, meta) {
			return
		}
		url := moduleURL(modulePath)
		meta.SetPrototype(vm.Null)
		meta.DeleteOwn("url")
		if file := modulePathOf(url); file != "" {
			meta.SetOwn("dirname", vm.NewString(filepath.Dir(file)))
			meta.SetOwn("filename", vm.NewString(file))
		}
		meta.SetOwn("main", vm.BooleanValue(l.mainURL != "" && url == l.mainURL))
		meta.SetOwn("resolve", l.importMetaResolve(url))
		meta.SetOwn("url", vm.NewString(url))
	})
}

// installShadowRealmImport makes ShadowRealm.prototype.importValue resolve a
// relative specifier against the working directory, as Node does. The engine
// resolves it against the calling module.
func installShadowRealmImport(p *driver.Paserati) {
	vmInst := p.GetVM()
	ctor, ok := vmInst.GetGlobal("ShadowRealm")
	if !ok {
		return
	}
	protoVal, err := vmInst.GetProperty(ctor, "prototype")
	if err != nil || protoVal.AsPlainObject() == nil {
		return
	}
	proto := protoVal.AsPlainObject()
	importValue, ok := proto.GetOwn("importValue")
	if !ok {
		return
	}
	proto.SetOwnNonEnumerable("importValue", vm.NewNativeFunction(2, false, "importValue", func(args []vm.Value) (vm.Value, error) {
		this := vmInst.GetThis()
		if spec := argAt(args, 0); spec.IsString() && isRelativeSpecifier(spec.ToString()) {
			if u, err := whatwg.ParseRef(moduleURL("."), spec.ToString()); err == nil {
				args = append([]vm.Value{vm.NewString(u.Href(false))}, args[1:]...)
			}
		}
		return vmInst.Call(importValue, this, args)
	}))
}

// importMetaResolve is import.meta.resolve for the module at url. The
// optional second argument, another parent URL, is only honoured under
// --experimental-import-meta-resolve.
func (l *cjsLoader) importMetaResolve(url string) vm.Value {
	vmInst := l.p.GetVM()
	return vm.NewNativeFunction(1, false, "resolve", func(args []vm.Value) (vm.Value, error) {
		parent := url
		if l.flags.importMetaResolve && len(args) > 1 && !args[1].IsUndefined() {
			if href, ok := hrefFromURLLike(args[1]); ok {
				parent = href
			} else if args[1].IsString() {
				parent = args[1].ToString()
			} else {
				return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_ARG_TYPE",
					`The "parentURL" argument must be of type string or an instance of URL.`+receivedSuffix(vmInst, args[1]))
			}
			if _, err := whatwg.Parse(parent); err != nil {
				return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_URL", "Invalid URL")
			}
		}
		specifier := argAt(args, 0)
		href, isURL := hrefFromURLLike(specifier)
		if !isURL {
			href = specifier.ToString()
		}
		if l.hooked() {
			return l.callInternal("hookResolve", vm.NewString(href), vm.NewString(parent))
		}
		resolved, err := l.resolveForMeta(href, parent)
		if err != nil {
			return vm.Undefined, jsModuleError(vmInst, err)
		}
		return vm.NewString(resolved), nil
	})
}

// resolveForMeta resolves without requiring that the target exists: a
// missing file still has the URL it would have had.
func (l *cjsLoader) resolveForMeta(specifier, parentURL string) (string, error) {
	if strings.HasPrefix(parentURL, "http") && !isRelativeSpecifier(specifier) && !isBuiltinSpecifier(specifier) {
		if _, err := whatwg.Parse(specifier); err != nil {
			return "", &moduleError{ctor: "TypeError", code: "ERR_INVALID_URL", message: fmt.Sprintf("Invalid URL: %s", specifier)}
		}
	}
	url, err := l.resolveESMURL(specifier, parentURL, importerName(parentURL))
	if me, ok := err.(*moduleError); ok && me.url != "" {
		return me.url, nil
	}
	return url, err
}
