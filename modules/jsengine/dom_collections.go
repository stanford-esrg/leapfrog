package jsengine

import "github.com/dop251/goja"

// domBehaviourProgram gives the interfaces from domInterfacesProgram the
// Chrome behaviour scripts rely on, and adds missing ones:
//
//   - NodeList (from querySelectorAll): indexed, with length, item, and
//     Array.prototype's forEach and iterators, as in Chrome.
//   - DOMTokenList (classList): an ordered, iterable set of the class
//     attribute's tokens, with length, item, value, replace and supports.
//   - DOMException, AbortSignal and AbortController.
//   - document.doctype, a DocumentType.
//
// It runs after installChromeMembers, so its members replace the phantoms
// (callable stand-ins, see newPermissiveFallback) put there. They cannot be
// defined in domInterfacesProgram instead: installChromeMembers skips any
// name that program's prototypes define (stubPrototypeNames) on every
// interface, so a real "item" or "value" there would drop the phantoms for
// those names from every other interface too. It returns the factories the
// element and document stubs use (see domFactories).
var domBehaviourProgram = goja.MustCompile("dom-behaviour", `(function (g) {
	function method(proto, name, fn) {
		Object.defineProperty(proto, name, {value: fn, writable: true, enumerable: true, configurable: true});
	}
	function getter(proto, name, get, set) {
		Object.defineProperty(proto, name, {get: get, set: set, enumerable: true, configurable: true});
	}
	function indexed(target, items, previous) {
		for (var i = 0; i < items.length; i++) {
			Object.defineProperty(target, i, {value: items[i], enumerable: true, configurable: true});
		}
		for (var j = items.length; j < previous; j++) delete target[j];
	}
	var arrayValues = Array.prototype.values;

	var DOMException = g.DOMException;
	if (typeof DOMException !== "function") {
		var codes = {IndexSizeError: 1, HierarchyRequestError: 3, WrongDocumentError: 4,
			InvalidCharacterError: 5, NoModificationAllowedError: 7, NotFoundError: 8,
			NotSupportedError: 9, InvalidStateError: 11, SyntaxError: 12, InvalidModificationError: 13,
			NamespaceError: 14, InvalidAccessError: 15, TypeMismatchError: 17, SecurityError: 18,
			NetworkError: 19, AbortError: 20, URLMismatchError: 21, QuotaExceededError: 22,
			TimeoutError: 23, InvalidNodeTypeError: 24, DataCloneError: 25};
		DOMException = function DOMException(message, name) {
			if (!(this instanceof DOMException)) {
				throw new TypeError("Failed to construct 'DOMException': Please use the 'new' operator, this DOM object constructor cannot be called as a function.");
			}
			var text = message === undefined ? "" : String(message);
			var kind = name === undefined ? "Error" : String(name);
			Object.defineProperty(this, "message", {value: text, writable: true, configurable: true});
			Object.defineProperty(this, "name", {value: kind, writable: true, configurable: true});
			Object.defineProperty(this, "code", {value: codes[kind] || 0, configurable: true});
			Object.defineProperty(this, "stack", {value: new Error(text).stack, writable: true, configurable: true});
		};
		DOMException.prototype = Object.create(Error.prototype);
		Object.defineProperty(DOMException.prototype, "constructor", {value: DOMException, writable: true, configurable: true});
		for (var code in codes) DOMException[code.replace(/([a-z])([A-Z])/g, "$1_$2").toUpperCase().replace(/_ERROR$/, "_ERR")] = codes[code];
		g.DOMException = DOMException;
	}

	var nodeLists = new WeakMap();
	function nodes(self) {
		var a = nodeLists.get(self);
		if (!a) throw new TypeError("Illegal invocation");
		return a;
	}
	var NodeListProto = g.NodeList.prototype;
	getter(NodeListProto, "length", function () { return nodes(this).length; });
	method(NodeListProto, "item", function (i) {
		var a = nodes(this);
		i = i >>> 0;
		return i < a.length ? a[i] : null;
	});
	method(NodeListProto, "forEach", Array.prototype.forEach);
	method(NodeListProto, "entries", Array.prototype.entries);
	method(NodeListProto, "keys", Array.prototype.keys);
	method(NodeListProto, "values", arrayValues);
	Object.defineProperty(NodeListProto, Symbol.iterator, {value: arrayValues, writable: true, configurable: true});
	function makeNodeList(items) {
		var list = Object.create(NodeListProto);
		var a = Array.prototype.slice.call(items);
		nodeLists.set(list, a);
		indexed(list, a, 0);
		return list;
	}

	var tokenLists = new WeakMap();
	function tokenState(self) {
		var st = tokenLists.get(self);
		if (!st) throw new TypeError("Illegal invocation");
		return st;
	}
	// The ordered set of tokens: split on ASCII whitespace, first of each kept.
	function parseTokens(value) {
		var seen = new Set(), out = [];
		String(value).split(/[\t\n\f\r ]+/).forEach(function (t) {
			if (t !== "" && !seen.has(t)) {
				seen.add(t);
				out.push(t);
			}
		});
		return out;
	}
	// sync makes the list's own indexes follow its tokens and returns them.
	function sync(list) {
		var st = tokenState(list);
		var tokens = parseTokens(st.get());
		indexed(list, tokens, st.n);
		st.n = tokens.length;
		return tokens;
	}
	function write(list, tokens) {
		tokenState(list).set(tokens.join(" "));
		sync(list);
	}
	function checked(token, method) {
		token = String(token);
		if (token === "") {
			throw new DOMException("Failed to execute '" + method + "' on 'DOMTokenList': The token provided must not be empty.", "SyntaxError");
		}
		if (/[\t\n\f\r ]/.test(token)) {
			throw new DOMException("Failed to execute '" + method + "' on 'DOMTokenList': The token provided ('" + token + "') contains HTML space characters, which are not valid in tokens.", "InvalidCharacterError");
		}
		return token;
	}
	var TokenProto = g.DOMTokenList.prototype;
	getter(TokenProto, "length", function () { return sync(this).length; });
	getter(TokenProto, "value",
		function () { sync(this); return String(tokenState(this).get()); },
		function (v) { tokenState(this).set(String(v)); sync(this); });
	method(TokenProto, "item", function (i) {
		var tokens = sync(this);
		i = i >>> 0;
		return i < tokens.length ? tokens[i] : null;
	});
	method(TokenProto, "contains", function (token) {
		return sync(this).indexOf(String(token)) >= 0;
	});
	method(TokenProto, "add", function () {
		var adding = Array.prototype.map.call(arguments, function (t) { return checked(t, "add"); });
		var tokens = sync(this);
		adding.forEach(function (t) { if (tokens.indexOf(t) < 0) tokens.push(t); });
		write(this, tokens);
	});
	method(TokenProto, "remove", function () {
		var removing = Array.prototype.map.call(arguments, function (t) { return checked(t, "remove"); });
		write(this, sync(this).filter(function (t) { return removing.indexOf(t) < 0; }));
	});
	method(TokenProto, "toggle", function (token, force) {
		token = checked(token, "toggle");
		var tokens = sync(this);
		if (tokens.indexOf(token) >= 0) {
			if (force === true) return true;
			write(this, tokens.filter(function (t) { return t !== token; }));
			return false;
		}
		if (force === false) return false;
		tokens.push(token);
		write(this, tokens);
		return true;
	});
	method(TokenProto, "replace", function (token, replacement) {
		token = checked(token, "replace");
		replacement = checked(replacement, "replace");
		var tokens = sync(this);
		if (tokens.indexOf(token) < 0) return false;
		// The first of either becomes the replacement; the others go.
		var out = [], placed = false;
		tokens.forEach(function (t) {
			if (t !== token && t !== replacement) {
				out.push(t);
			} else if (!placed) {
				out.push(replacement);
				placed = true;
			}
		});
		write(this, out);
		return true;
	});
	method(TokenProto, "supports", function () {
		throw new TypeError("Failed to execute 'supports' on 'DOMTokenList': DOMTokenList has no supported tokens.");
	});
	method(TokenProto, "toString", function () { sync(this); return String(tokenState(this).get()); });
	method(TokenProto, "forEach", function (callback, thisArg) {
		sync(this);
		return Array.prototype.forEach.call(this, callback, thisArg);
	});
	method(TokenProto, "entries", function () { sync(this); return Array.prototype.entries.call(this); });
	method(TokenProto, "keys", function () { sync(this); return Array.prototype.keys.call(this); });
	method(TokenProto, "values", function () { sync(this); return arrayValues.call(this); });
	Object.defineProperty(TokenProto, Symbol.iterator, {value: TokenProto.values, writable: true, configurable: true});
	// get and set are the owner's attribute: classList is over class.
	function makeTokenList(get, set) {
		var list = Object.create(TokenProto);
		tokenLists.set(list, {get: get, set: set, n: 0});
		sync(list);
		return list;
	}

	var EventTarget = g.EventTarget;
	if (typeof g.AbortController !== "function") {
		var signals = new WeakMap();
		var signalState = function (self) {
			var st = signals.get(self);
			if (!st) throw new TypeError("Illegal invocation");
			return st;
		};
		var AbortSignal = function AbortSignal() {
			throw new TypeError("Illegal constructor");
		};
		AbortSignal.prototype = Object.create(EventTarget.prototype);
		Object.defineProperty(AbortSignal.prototype, "constructor", {value: AbortSignal, writable: true, configurable: true});
		Object.setPrototypeOf(AbortSignal, EventTarget);
		var newSignal = function () {
			var signal = Object.create(AbortSignal.prototype);
			signals.set(signal, {aborted: false, reason: undefined, listeners: [], dependents: []});
			signal.onabort = null;
			return signal;
		};
		var abort = function (signal, reason) {
			var st = signalState(signal);
			if (st.aborted) return;
			st.aborted = true;
			st.reason = reason === undefined ? new DOMException("signal is aborted without reason", "AbortError") : reason;
			var event = {type: "abort", target: signal, currentTarget: signal, defaultPrevented: false,
				preventDefault: function () {}, stopPropagation: function () {}, stopImmediatePropagation: function () {}};
			// A listener's exception is reported, not thrown to abort()'s caller.
			if (typeof signal.onabort === "function") {
				try { signal.onabort.call(signal, event); } catch (e) {}
			}
			st.listeners.filter(function (l) { return l.type === "abort"; }).forEach(function (l) {
				if (l.once) st.listeners.splice(st.listeners.indexOf(l), 1);
				try { l.fn.call(signal, event); } catch (e) {}
			});
			st.dependents.forEach(function (d) { abort(d, st.reason); });
		};
		getter(AbortSignal.prototype, "aborted", function () { return signalState(this).aborted; });
		getter(AbortSignal.prototype, "reason", function () { return signalState(this).reason; });
		method(AbortSignal.prototype, "throwIfAborted", function () {
			var st = signalState(this);
			if (st.aborted) throw st.reason;
		});
		method(AbortSignal.prototype, "addEventListener", function (type, fn, options) {
			if (typeof fn !== "function") return;
			var st = signalState(this);
			type = String(type);
			for (var i = 0; i < st.listeners.length; i++) {
				if (st.listeners[i].type === type && st.listeners[i].fn === fn) return;
			}
			st.listeners.push({type: type, fn: fn, once: !!(options && typeof options === "object" && options.once)});
		});
		method(AbortSignal.prototype, "removeEventListener", function (type, fn) {
			var st = signalState(this);
			st.listeners = st.listeners.filter(function (l) { return !(l.type === String(type) && l.fn === fn); });
		});
		method(AbortSignal.prototype, "dispatchEvent", function (event) {
			var st = signalState(this), self = this;
			st.listeners.filter(function (l) { return l.type === event.type; }).forEach(function (l) {
				try { l.fn.call(self, event); } catch (e) {}
			});
			return true;
		});
		AbortSignal.abort = function (reason) {
			var signal = newSignal();
			abort(signal, reason);
			return signal;
		};
		AbortSignal.timeout = function (ms) {
			var signal = newSignal();
			if (typeof g.setTimeout === "function") {
				g.setTimeout(function () { abort(signal, new DOMException("signal timed out", "TimeoutError")); }, ms);
			}
			return signal;
		};
		AbortSignal.any = function (sources) {
			var signal = newSignal();
			var list = Array.from(sources);
			for (var i = 0; i < list.length; i++) {
				var st = signalState(list[i]);
				if (st.aborted) {
					abort(signal, st.reason);
					return signal;
				}
			}
			list.forEach(function (source) { signalState(source).dependents.push(signal); });
			return signal;
		};
		var AbortController = function AbortController() {
			if (!(this instanceof AbortController)) {
				throw new TypeError("Failed to construct 'AbortController': Please use the 'new' operator, this DOM object constructor cannot be called as a function.");
			}
			Object.defineProperty(this, "signal", {value: newSignal(), enumerable: true, configurable: true});
		};
		method(AbortController.prototype, "abort", function (reason) { abort(this.signal, reason); });
		g.AbortSignal = AbortSignal;
		g.AbortController = AbortController;
	}

	function makeDoctype() {
		var doctype = Object.create(g.DocumentType.prototype);
		doctype.name = "html";
		doctype.publicId = "";
		doctype.systemId = "";
		doctype.nodeType = 10;
		doctype.nodeName = "html";
		return doctype;
	}

	return {nodeList: makeNodeList, tokenList: makeTokenList, doctype: makeDoctype};
})`, false)

// domFactories are domBehaviourProgram's factories: a NodeList of an array
// of nodes, a DOMTokenList over an attribute's getter and setter, and a
// DocumentType.
type domFactories struct {
	nodeList  goja.Callable
	tokenList goja.Callable
	doctype   goja.Callable
}

// installDOMBehaviour runs domBehaviourProgram. The factories are nil if it
// failed, and the stubs then fall back to plain values.
func installDOMBehaviour(runtime *goja.Runtime) domFactories {
	var f domFactories
	value, err := runtime.RunProgram(domBehaviourProgram)
	if err != nil {
		return f
	}
	define, ok := goja.AssertFunction(value)
	if !ok {
		return f
	}
	result, err := define(goja.Undefined(), runtime.GlobalObject())
	if err != nil {
		return f
	}
	obj, ok := result.(*goja.Object)
	if !ok {
		return f
	}
	f.nodeList, _ = goja.AssertFunction(obj.Get("nodeList"))
	f.tokenList, _ = goja.AssertFunction(obj.Get("tokenList"))
	f.doctype, _ = goja.AssertFunction(obj.Get("doctype"))
	return f
}

// nodeList returns items as a NodeList, or as a plain array when there is no
// factory.
func (s *browserStubState) nodeList(items ...interface{}) *goja.Object {
	array := s.runtime.NewArray(items...)
	if s.dom.nodeList == nil {
		return array
	}
	if list, err := s.dom.nodeList(goja.Undefined(), array); err == nil {
		if obj, ok := list.(*goja.Object); ok {
			return obj
		}
	}
	return array
}
