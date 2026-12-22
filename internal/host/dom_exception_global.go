package host

import (
	"github.com/nooga/paserati/pkg/driver"
	"github.com/nooga/paserati/pkg/vm"
)

// dom_exception_global.go implements the WHATWG `DOMException` global -
// found missing while probing real undici (round 74, docs/real-node-plan.md):
// real undici's lib/web/websocket/util.js, eventsource.js, and
// websocket.js all do `throw new DOMException(message, name)` directly,
// and lib/web/websocket/stream/websocketerror.js does
// `class Test extends DOMException { get reason() {...} }` at its own
// module top level (a real Node bug workaround check - nodejs/node#59677)
// before ever constructing a real WebSocketError. A missing DOMException
// throws "DOMException is not defined" immediately, before any of that
// runs.
//
// Built with the real legacy numeric `.code` table the WHATWG spec still
// defines (an instance whose `name` matches one of the 25 legacy names
// gets the matching code, everything else gets 0) - a real, if small,
// static lookup, not a stand-in. As in Node, an instance is a real error: its
// prototype chain goes through Error.prototype and it has a stack, while
// name, message and code are accessors on DOMException.prototype. Native Go
// constructor with a real `.prototype`, not JS run through
// EvalCode/RunCode, for the same reason file_global.go is (see its own doc
// comment - paserati#298).
const domExceptionName, domExceptionMessage = "[[DOMExceptionName]]", "[[DOMExceptionMessage]]"

var domExceptionLegacyCodes = map[string]int{
	"IndexSizeError":             1,
	"DOMStringSizeError":         2,
	"HierarchyRequestError":      3,
	"WrongDocumentError":         4,
	"InvalidCharacterError":      5,
	"NoDataAllowedError":         6,
	"NoModificationAllowedError": 7,
	"NotFoundError":              8,
	"NotSupportedError":          9,
	"InUseAttributeError":        10,
	"InvalidStateError":          11,
	"SyntaxError":                12,
	"InvalidModificationError":   13,
	"NamespaceError":             14,
	"InvalidAccessError":         15,
	"ValidationError":            16,
	"TypeMismatchError":          17,
	"SecurityError":              18,
	"NetworkError":               19,
	"AbortError":                 20,
	"URLMismatchError":           21,
	"QuotaExceededError":         22,
	"TimeoutError":               23,
	"InvalidNodeTypeError":       24,
	"DataCloneError":             25,
	"EncodingError":              0,
	"NotReadableError":           0,
	"UnknownError":               0,
	"ConstraintError":            0,
	"DataError":                  0,
	"TransactionInactiveError":   0,
	"ReadOnlyError":              0,
	"VersionError":               0,
	"OperationError":             0,
	"NotAllowedError":            0,
}

func installDOMExceptionGlobal(p *driver.Paserati) {
	vmInst := p.GetVM()
	if vmInst == nil {
		return
	}
	gt, ok := vmInst.GetGlobal("globalThis")
	if !ok {
		return
	}
	gobj := gt.AsPlainObject()
	if gobj == nil {
		return
	}
	if _, exists := gobj.GetOwn("DOMException"); exists {
		return
	}

	errorCtor := mustGlobal(vmInst, "Error")
	errorProto, _ := vmInst.GetProperty(errorCtor, "prototype")
	proto := vm.NewObject(errorProto).AsPlainObject()

	ctor := vm.NewConstructorWithProps(0, false, "DOMException", func(args []vm.Value) (vm.Value, error) {
		text := func(i int, def string) (string, error) {
			v := argAt(args, i)
			if v.IsUndefined() {
				return def, nil
			}
			if v.Type() == vm.TypeSymbol {
				return "", vmInst.NewTypeError("Cannot convert a Symbol value to a string")
			}
			s, err := vmInst.Call(mustGlobal(vmInst, "String"), vm.Undefined, []vm.Value{v})
			return s.ToString(), err
		}
		message, err := text(0, "")
		if err != nil {
			return vm.Undefined, err
		}
		name, cause := "Error", vm.Undefined
		if options := argAt(args, 1); options.IsObject() {
			n, err := vmInst.GetProperty(options, "name")
			if err != nil {
				return vm.Undefined, err
			}
			if !n.IsUndefined() {
				name = n.ToString()
			}
			if c, ok := objOption(options, "cause"); ok {
				cause = c
			}
		} else if name, err = text(1, "Error"); err != nil {
			return vm.Undefined, err
		}
		self, err := vmInst.Construct(errorCtor, []vm.Value{vm.NewString(message)})
		if err != nil {
			return vm.Undefined, err
		}
		obj := self.AsPlainObject()
		obj.DeleteOwn("message")
		obj.SetInternal(domExceptionMessage, vm.NewString(message))
		obj.SetInternal(domExceptionName, vm.NewString(name))
		obj.SetPrototype(vm.NewValueFromPlainObject(proto))
		if !cause.IsUndefined() {
			obj.SetOwnNonEnumerable("cause", cause)
		}
		return self, nil
	})
	accessor := func(name string, get func(obj *vm.PlainObject) (vm.Value, bool)) {
		yes := true
		proto.DefineAccessorProperty(name, vm.NewNativeFunction(0, false, "get "+name, func([]vm.Value) (vm.Value, error) {
			if this := vmInst.GetThis(); this.Type() == vm.TypeObject {
				if v, ok := get(this.AsPlainObject()); ok {
					return v, nil
				}
			}
			return vm.Undefined, newNodeTypeError(vmInst, "ERR_INVALID_THIS", `Value of "this" must be of type DOMException`)
		}), true, vm.Undefined, false, &yes, &yes)
	}
	accessor("name", func(obj *vm.PlainObject) (vm.Value, bool) { return obj.GetInternal(domExceptionName) })
	accessor("message", func(obj *vm.PlainObject) (vm.Value, bool) { return obj.GetInternal(domExceptionMessage) })
	accessor("code", func(obj *vm.PlainObject) (vm.Value, bool) {
		name, ok := obj.GetInternal(domExceptionName)
		return vm.NumberValue(float64(domExceptionLegacyCodes[name.ToString()])), ok
	})
	if tag, err := vmInst.GetProperty(mustGlobal(vmInst, "Symbol"), "toStringTag"); err == nil {
		_ = jsDefineHidden(vmInst, vm.NewValueFromPlainObject(proto), tag, vm.NewString("DOMException"))
	}
	if props := ctor.AsNativeFunctionWithProps(); props != nil && props.Properties != nil {
		props.Properties.DefineFixedProperty("prototype", vm.NewValueFromPlainObject(proto))
		// Legacy static/instance code constants (DOMException.SYNTAX_ERR
		// === 12, etc.) - real, spec-defined names, not made up.
		legacyConstantNames := map[string]int{
			"INDEX_SIZE_ERR": 1, "DOMSTRING_SIZE_ERR": 2, "HIERARCHY_REQUEST_ERR": 3,
			"WRONG_DOCUMENT_ERR": 4, "INVALID_CHARACTER_ERR": 5, "NO_DATA_ALLOWED_ERR": 6,
			"NO_MODIFICATION_ALLOWED_ERR": 7, "NOT_FOUND_ERR": 8, "NOT_SUPPORTED_ERR": 9,
			"INUSE_ATTRIBUTE_ERR": 10, "INVALID_STATE_ERR": 11, "SYNTAX_ERR": 12,
			"INVALID_MODIFICATION_ERR": 13, "NAMESPACE_ERR": 14, "INVALID_ACCESS_ERR": 15,
			"VALIDATION_ERR": 16, "TYPE_MISMATCH_ERR": 17, "SECURITY_ERR": 18,
			"NETWORK_ERR": 19, "ABORT_ERR": 20, "URL_MISMATCH_ERR": 21,
			"QUOTA_EXCEEDED_ERR": 22, "TIMEOUT_ERR": 23, "INVALID_NODE_TYPE_ERR": 24,
			"DATA_CLONE_ERR": 25,
		}
		for constName, code := range inOrder(legacyConstantNames) {
			props.Properties.DefineFixedProperty(constName, vm.NumberValue(float64(code)))
			proto.DefineFixedProperty(constName, vm.NumberValue(float64(code)))
		}
	}
	proto.SetOwnNonEnumerable("constructor", ctor)
	// paserati's Error.prototype.toString does not see accessors.
	proto.SetOwnNonEnumerable("toString", vm.NewNativeFunction(0, false, "toString", func([]vm.Value) (vm.Value, error) {
		this := vmInst.GetThis()
		name, err := vmInst.GetProperty(this, "name")
		if err != nil {
			return vm.Undefined, err
		}
		message, err := vmInst.GetProperty(this, "message")
		if err != nil || message.ToString() == "" {
			return name, err
		}
		return vm.NewString(name.ToString() + ": " + message.ToString()), nil
	}))

	gobj.SetOwn("DOMException", ctor)
}
