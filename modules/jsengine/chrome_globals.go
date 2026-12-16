package jsengine

import (
	_ "embed"
	"encoding/json"
	"sync"

	"github.com/dop251/goja"
)

// chromeGlobalsJSON lists every interface object and namespace Chrome puts
// on window, for the Chrome version the crawl's user agent names (see
// internal/genchromenames). A global no stub defines gets a placeholder built
// from its entry (see chromeGlobalsProgram), so feature tests such as
// `typeof ReadableStream` answer as in Chrome.
//
//go:embed assets/chrome_globals.json
var chromeGlobalsJSON []byte

// chromeGlobal is one entry of chromeGlobalsJSON. For an interface it holds
// the parent interface, whether it is constructible, its prototype's methods
// and accessors, its constructor's static members, and its constants. For a
// namespace (namespace set) it holds the namespace's own members and
// constants. A callback interface such as NodeFilter (Callback set) has
// constants and statics but no prototype.
type chromeGlobal struct {
	Parent        string                 `json:"parent"`
	Constructible bool                   `json:"constructible"`
	Methods       []string               `json:"methods"`
	Accessors     []string               `json:"accessors"`
	Statics       []string               `json:"statics"`
	Constants     map[string]interface{} `json:"constants"`
	Callback      bool                   `json:"callback"`
	namespace     bool
}

// chromeGlobals is chromeGlobalsJSON's interfaces and namespaces in one map,
// by name, without ecmascriptGlobals and notPlaceholders. It is nil if the
// asset does not parse.
var chromeGlobals = sync.OnceValue(func() map[string]*chromeGlobal {
	var file struct {
		Interfaces map[string]*chromeGlobal `json:"interfaces"`
		Namespaces map[string]*chromeGlobal `json:"namespaces"`
	}
	if err := json.Unmarshal(chromeGlobalsJSON, &file); err != nil {
		return nil
	}
	all := file.Interfaces
	for name, ns := range file.Namespaces {
		ns.namespace = true
		all[name] = ns
	}
	for name := range all {
		if ecmascriptGlobals[name] || notPlaceholders[name] {
			delete(all, name)
		}
	}
	return all
})

// ecmascriptGlobals are the language's own globals. They get neither a
// placeholder nor phantom members (callable stand-ins, see
// newPermissiveFallback): libraries feature-test them and then rely on what
// they do, and a phantom would pass the test without doing anything.
var ecmascriptGlobals = map[string]bool{
	"AggregateError": true, "Array": true, "ArrayBuffer": true, "AsyncDisposableStack": true,
	"Atomics": true, "BigInt": true, "BigInt64Array": true, "BigUint64Array": true, "Boolean": true,
	"DataView": true, "Date": true, "DisposableStack": true, "Error": true, "EvalError": true,
	"FinalizationRegistry": true, "Float16Array": true, "Float32Array": true, "Float64Array": true,
	"Function": true, "Int16Array": true, "Int32Array": true, "Int8Array": true, "Intl": true,
	"Iterator": true, "JSON": true, "Map": true, "Math": true, "Number": true, "Object": true,
	"Promise": true, "Proxy": true, "RangeError": true, "ReferenceError": true, "Reflect": true,
	"RegExp": true, "Set": true, "SharedArrayBuffer": true, "String": true, "SuppressedError": true,
	"Symbol": true, "SyntaxError": true, "Temporal": true, "TypeError": true, "URIError": true,
	"Uint16Array": true, "Uint32Array": true, "Uint8Array": true, "Uint8ClampedArray": true,
	"WeakMap": true, "WeakRef": true, "WeakSet": true,
}

// notPlaceholders are Web API globals given no placeholder, because code
// that finds them uses them instead of a fallback that works here.
var notPlaceholders = map[string]bool{
	// React's scheduler prefers MessageChannel and falls back to setTimeout,
	// which the engine runs; a placeholder port never delivers.
	"MessageChannel": true,
	// Scripts that find it take a WebAssembly path, which cannot run here.
	"WebAssembly": true,
}

// chromeGlobalsProgram builds a placeholder for a Chrome global the stubs do
// not define: an interface whose prototype has Chrome's members, chained to
// its parent's, or a namespace. Members are phantoms (see
// newPermissiveFallback) but constants keep Chrome's values, and accessor
// setters keep what is assigned. Non-constructible interfaces throw
// "Illegal constructor"; others construct as their nearest constructible
// ancestor does (e.g. the stubs' Event, so new KeyboardEvent("keydown") has
// its type).
var chromeGlobalsProgram = goja.MustCompile("chrome-globals", `(function (g, phantom, accessorPair) {
	function members(target, methods, accessors) {
		var own = Object.prototype.hasOwnProperty;
		for (var i = 0; i < methods.length; i++) {
			if (!own.call(target, methods[i])) {
				Object.defineProperty(target, methods[i], {value: phantom, writable: true, configurable: true});
			}
		}
		for (var j = 0; j < accessors.length; j++) {
			if (own.call(target, accessors[j])) continue;
			var pair = accessorPair(accessors[j]);
			Object.defineProperty(target, accessors[j], {get: pair[0], set: pair[1], configurable: true});
		}
	}
	function constantsOn(target, constants) {
		for (var key in constants) {
			Object.defineProperty(target, key, {value: constants[key], enumerable: true});
		}
	}
	return function (name, parent, constructible, namespace, callback, methods, accessors, statics, constants) {
		if (namespace) {
			var ns = {};
			constantsOn(ns, constants);
			members(ns, methods, accessors);
			Object.defineProperty(ns, Symbol.toStringTag, {value: name, configurable: true});
			return ns;
		}
		if (callback) {
			var F = function () {
				throw new TypeError("Illegal constructor");
			};
			Object.defineProperty(F, "name", {value: name, configurable: true});
			F.prototype = undefined;
			constantsOn(F, constants);
			members(F, statics, []);
			return F;
		}
		var Parent = parent ? g[parent] : undefined;
		if (typeof Parent !== "function") Parent = undefined;
		var C = constructible ? function () {
			if (!new.target) {
				throw new TypeError("Failed to construct '" + name + "': Please use the 'new' operator, this DOM object constructor cannot be called as a function.");
			}
			if (Parent) {
				try {
					return Reflect.construct(Parent, arguments, new.target);
				} catch (e) {}
			}
			return Object.create(new.target.prototype);
		} : function () {
			throw new TypeError("Illegal constructor");
		};
		Object.defineProperty(C, "name", {value: name, configurable: true});
		C.prototype = Object.create(Parent ? Parent.prototype : Object.prototype);
		Object.defineProperty(C.prototype, "constructor", {value: C, writable: true, configurable: true});
		Object.defineProperty(C.prototype, Symbol.toStringTag, {value: name, configurable: true});
		if (Parent) Object.setPrototypeOf(C, Parent);
		constantsOn(C, constants);
		constantsOn(C.prototype, constants);
		members(C.prototype, methods, accessors);
		members(C, statics, []);
		return C;
	};
})`, false)

// lazyChromeGlobals is a goja.DynamicObject between window and its
// prototype. A lookup of a Chrome global window lacks builds the placeholder
// and sets it on window; any other name answers nothing, so undeclared
// variables still throw ReferenceError. Definitions on window take precedence.
type lazyChromeGlobals struct {
	runtime *goja.Runtime
	window  *goja.Object
	make    goja.Callable
}

// Get builds the placeholder for a Chrome global and defines it on window,
// where later lookups find it without reaching this layer.
func (l *lazyChromeGlobals) Get(name string) goja.Value {
	desc, ok := chromeGlobals()[name]
	if !ok {
		return nil
	}
	rt := l.runtime
	value, err := l.make(goja.Undefined(),
		rt.ToValue(name), rt.ToValue(desc.Parent), rt.ToValue(desc.Constructible), rt.ToValue(desc.namespace),
		rt.ToValue(desc.Callback), rt.ToValue(desc.Methods), rt.ToValue(desc.Accessors), rt.ToValue(desc.Statics),
		rt.ToValue(desc.Constants))
	if err != nil {
		return nil
	}
	_ = l.window.DefineDataProperty(name, value, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_FALSE)
	UnmodelledReads.note("Window", name, true)
	return value
}

func (l *lazyChromeGlobals) Set(string, goja.Value) bool { return false }

func (l *lazyChromeGlobals) Has(name string) bool {
	_, ok := chromeGlobals()[name]
	return ok
}

func (l *lazyChromeGlobals) Delete(string) bool { return true }

func (l *lazyChromeGlobals) Keys() []string { return nil }

// installChromeGlobals gives window chromeGlobalsProgram placeholders for the
// Chrome globals no stub defines (ReadableStream, FontFace, Blob, ...), built
// on first use (see lazyChromeGlobals). Call it once the stubs are installed.
func installChromeGlobals(runtime *goja.Runtime, window *goja.Object, phantom goja.Value) {
	if phantom == nil || chromeGlobals() == nil {
		return
	}
	value, err := runtime.RunProgram(chromeGlobalsProgram)
	if err != nil {
		return
	}
	factory, ok := goja.AssertFunction(value)
	if !ok {
		return
	}
	made, err := factory(goja.Undefined(), window, phantom, accessorPairs(runtime, phantom))
	if err != nil {
		return
	}
	makePlaceholder, ok := goja.AssertFunction(made)
	if !ok {
		return
	}
	layer := runtime.NewDynamicObject(&lazyChromeGlobals{runtime: runtime, window: window, make: makePlaceholder})
	_ = layer.SetPrototype(window.Prototype())
	_ = window.SetPrototype(layer)
}

// accessorPairProgram makes the getter and setter of a placeholder accessor.
// The getter returns the instance's own value when a stub models the member
// and the phantom otherwise; the setter keeps what is assigned. Called
// explicitly, as wrappers of Chrome's accessors do, the pair behaves like
// Chrome's. Each name's pair is made once, so repeated descriptor lookups
// return the same functions.
var accessorPairProgram = goja.MustCompile("accessor-pair", `(function (phantom) {
	var own = Object.prototype.hasOwnProperty;
	var made = Object.create(null);
	return function (name) {
		if (made[name]) return made[name];
		return made[name] = [function () {
			if (this !== null && this !== undefined && own.call(Object(this), name)) return this[name];
			return phantom;
		}, function (v) {
			if (this !== null && this !== undefined && own.call(Object(this), name)) {
				this[name] = v;
				return;
			}
			Object.defineProperty(this, name, {value: v, writable: true, enumerable: true, configurable: true});
		}];
	};
})`, false)

// accessorPairs runs accessorPairProgram and returns the function that makes
// a pair for a name, or undefined if the program failed.
func accessorPairs(runtime *goja.Runtime, phantom goja.Value) goja.Value {
	value, err := runtime.RunProgram(accessorPairProgram)
	if err != nil {
		return goja.Undefined()
	}
	factory, ok := goja.AssertFunction(value)
	if !ok {
		return goja.Undefined()
	}
	pairs, err := factory(goja.Undefined(), phantom)
	if err != nil {
		return goja.Undefined()
	}
	return pairs
}

// chromeWindowAccessors are window's own members that Chrome has as
// accessors (closed, document, name, ...). They sit on the window object
// itself, the Web IDL [Global], rather than on a prototype.
var chromeWindowAccessors = sync.OnceValue(func() map[string]bool {
	var file struct {
		Window struct {
			Accessors []string `json:"accessors"`
		} `json:"window"`
	}
	out := make(map[string]bool)
	if json.Unmarshal(chromeGlobalsJSON, &file) == nil {
		for _, name := range file.Window.Accessors {
			out[name] = true
		}
	}
	return out
})

// chromeAccessors are, by interface, the members Chrome has as accessors.
var chromeAccessors = sync.OnceValue(func() map[string]map[string]bool {
	out := make(map[string]map[string]bool)
	for name, desc := range chromeGlobals() {
		if len(desc.Accessors) == 0 {
			continue
		}
		set := make(map[string]bool, len(desc.Accessors))
		for _, accessor := range desc.Accessors {
			set[accessor] = true
		}
		out[name] = set
	}
	return out
})

// installChromeDescriptors makes Object.getOwnPropertyDescriptor(s) and
// Reflect.getOwnPropertyDescriptor describe phantom prototype members, and
// Chrome's window accessors (document, closed, ...), as accessors, as Chrome
// does. The stubs and installChromeMembers define them as data properties,
// which is enough for reading them, but code that wraps a browser accessor
// takes the getter from its descriptor and calls it. The accessor
// descriptors are built on request from accessorPairProgram.
func installChromeDescriptors(runtime *goja.Runtime, phantom goja.Value) {
	pairsValue := accessorPairs(runtime, phantom)
	pairs, ok := goja.AssertFunction(pairsValue)
	if !ok {
		return
	}
	global := runtime.GlobalObject()
	accessor := func(enumerable, configurable goja.Value, key goja.Value) goja.Value {
		pair, err := pairs(goja.Undefined(), key)
		if err != nil {
			return nil
		}
		both, ok := pair.(*goja.Object)
		if !ok {
			return nil
		}
		out := runtime.NewObject()
		_ = out.Set("get", both.Get("0"))
		_ = out.Set("set", both.Get("1"))
		_ = out.Set("enumerable", enumerable)
		_ = out.Set("configurable", configurable)
		return out
	}
	reshape := func(target, key, desc goja.Value) goja.Value {
		obj, ok := target.(*goja.Object)
		if !ok {
			return desc
		}
		if obj.SameAs(global) {
			// window's accessors, whether stubbed as data or not: window.document is a
			// getter in Chrome.
			if !chromeWindowAccessors()[key.String()] {
				return desc
			}
			enumerable, configurable := runtime.ToValue(true), runtime.ToValue(true)
			if d, ok := desc.(*goja.Object); ok {
				if d.Get("get") != nil && !goja.IsUndefined(d.Get("get")) {
					return desc
				}
				enumerable, configurable = d.Get("enumerable"), d.Get("configurable")
			}
			if made := accessor(enumerable, configurable, key); made != nil {
				return made
			}
			return desc
		}
		// Elsewhere, only a phantom is reshaped, and only if Chrome has it as an
		// accessor on the interface the object's constructor names.
		if desc == nil || goja.IsUndefined(desc) {
			return desc
		}
		d, ok := desc.(*goja.Object)
		if !ok {
			return desc
		}
		if value := d.Get("value"); value == nil || !value.SameAs(phantom) {
			return desc
		}
		ctor, ok := obj.Get("constructor").(*goja.Object)
		if !ok {
			return desc
		}
		if name := ctor.Get("name"); name == nil || !chromeAccessors()[name.String()][key.String()] {
			return desc
		}
		if made := accessor(d.Get("enumerable"), d.Get("configurable"), key); made != nil {
			return made
		}
		return desc
	}
	wrapOne := func(holder *goja.Object) {
		original, ok := goja.AssertFunction(holder.Get("getOwnPropertyDescriptor"))
		if !ok {
			return
		}
		_ = holder.Set("getOwnPropertyDescriptor", func(call goja.FunctionCall) goja.Value {
			desc, err := original(holder, call.Arguments...)
			if err != nil {
				panic(err)
			}
			if _, isSymbol := call.Argument(1).(*goja.Symbol); isSymbol {
				return desc
			}
			return reshape(call.Argument(0), call.Argument(1), desc)
		})
	}
	object, _ := runtime.Get("Object").(*goja.Object)
	reflect, _ := runtime.Get("Reflect").(*goja.Object)
	if object == nil || reflect == nil {
		return
	}
	wrapOne(object)
	wrapOne(reflect)
	all, ok := goja.AssertFunction(object.Get("getOwnPropertyDescriptors"))
	if !ok {
		return
	}
	_ = object.Set("getOwnPropertyDescriptors", func(call goja.FunctionCall) goja.Value {
		descs, err := all(object, call.Arguments...)
		if err != nil {
			panic(err)
		}
		if result, ok := descs.(*goja.Object); ok {
			for _, key := range result.Keys() {
				_ = result.Set(key, reshape(call.Argument(0), runtime.ToValue(key), result.Get(key)))
			}
		}
		return descs
	})
}

// installChromeGlobalMembers puts Chrome's members, as phantoms, on the
// prototypes of stub-defined interfaces missing from chrome_names.json
// (HTMLCollection, Request, XMLHttpRequest, Event, ...), as
// installChromeMembers does for the rest. Call it once the stubs are in.
func installChromeGlobalMembers(window *goja.Object, phantom goja.Value) {
	if phantom == nil {
		return
	}
	for _, name := range window.GetOwnPropertyNames() {
		if _, listed := chromeNames().interfaces[name]; listed {
			continue
		}
		desc, ok := chromeGlobals()[name]
		if !ok || desc.namespace || desc.Callback {
			continue
		}
		ctor, ok := window.Get(name).(*goja.Object)
		if !ok {
			continue
		}
		proto, ok := ctor.Get("prototype").(*goja.Object)
		if !ok {
			continue
		}
		own := make(map[string]bool)
		for _, member := range proto.GetOwnPropertyNames() {
			own[member] = true
		}
		for _, list := range [][]string{desc.Methods, desc.Accessors} {
			for _, member := range list {
				if !own[member] {
					_ = proto.DefineDataProperty(member, phantom, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_FALSE)
				}
			}
		}
	}
}
