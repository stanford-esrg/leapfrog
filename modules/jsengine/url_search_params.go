package jsengine

import "github.com/dop251/goja"

// urlSearchParamsProgram implements URLSearchParams as Chrome does: an
// ordered list of name-value pairs built from a query string, record or
// sequence of pairs, using application/x-www-form-urlencoded rules, with size,
// sort and the iterators. Spec fidelity matters: polyfills that detect a
// deviation wrap the native constructor in a Proxy, which breaks instanceof.
var urlSearchParamsProgram = goja.MustCompile("url-search-params", `(function () {
	var lists = new WeakMap();
	function list(self, method) {
		var l = lists.get(self);
		if (!l) throw new TypeError("Failed to execute '" + method + "' on 'URLSearchParams': Illegal invocation");
		return l;
	}
	// A USVString: lone surrogates become U+FFFD.
	function usv(v) {
		var s = String(v);
		if (!/[\uD800-\uDFFF]/.test(s)) return s;
		var out = "";
		for (var i = 0; i < s.length; i++) {
			var c = s.charCodeAt(i);
			if (c >= 0xD800 && c <= 0xDBFF && i + 1 < s.length) {
				var d = s.charCodeAt(i + 1);
				if (d >= 0xDC00 && d <= 0xDFFF) {
					out += s.charAt(i) + s.charAt(i + 1);
					i++;
					continue;
				}
			}
			out += c >= 0xD800 && c <= 0xDFFF ? "�" : s.charAt(i);
		}
		return out;
	}
	function encode(s) {
		return encodeURIComponent(s).replace(/[!'()~]/g, function (c) {
			return "%" + c.charCodeAt(0).toString(16).toUpperCase();
		}).replace(/%20/g, "+");
	}
	function decode(s) {
		s = s.replace(/\+/g, " ");
		try {
			return decodeURIComponent(s);
		} catch (e) {}
		// A stray "%" or a broken escape stays as written, the rest decodes.
		return s.replace(/(?:%[0-9A-Fa-f]{2})+/g, function (run) {
			try {
				return decodeURIComponent(run);
			} catch (e) {
				return run;
			}
		});
	}
	function parse(query) {
		var out = [];
		var parts = query.split("&");
		for (var i = 0; i < parts.length; i++) {
			var part = parts[i];
			if (part === "") continue;
			var eq = part.indexOf("=");
			out.push(eq < 0 ? [decode(part), ""] : [decode(part.slice(0, eq)), decode(part.slice(eq + 1))]);
		}
		return out;
	}

	function URLSearchParams(init) {
		if (!(this instanceof URLSearchParams)) {
			throw new TypeError("Failed to construct 'URLSearchParams': Please use the 'new' operator, this DOM object constructor cannot be called as a function.");
		}
		var l = [];
		if (init !== undefined) {
			if (init !== null && (typeof init === "object" || typeof init === "function")) {
				var iterator = init[Symbol.iterator];
				if (iterator !== undefined && iterator !== null) {
					if (typeof iterator !== "function") {
						throw new TypeError("Failed to construct 'URLSearchParams': The provided value cannot be converted to a sequence.");
					}
					for (var pair of init) {
						var p = Array.from(pair);
						if (p.length !== 2) {
							throw new TypeError("Failed to construct 'URLSearchParams': Sequence initializer must only contain pair elements");
						}
						l.push([usv(p[0]), usv(p[1])]);
					}
				} else {
					var keys = Object.keys(init);
					for (var i = 0; i < keys.length; i++) l.push([usv(keys[i]), usv(init[keys[i]])]);
				}
			} else {
				var s = usv(init);
				l = parse(s.charAt(0) === "?" ? s.slice(1) : s);
			}
		}
		lists.set(this, l);
	}

	var P = URLSearchParams.prototype;
	function method(name, fn) {
		Object.defineProperty(P, name, {value: fn, writable: true, enumerable: true, configurable: true});
	}
	method("append", function (name, value) {
		if (arguments.length < 2) {
			throw new TypeError("Failed to execute 'append' on 'URLSearchParams': 2 arguments required, but only " + arguments.length + " present.");
		}
		list(this, "append").push([usv(name), usv(value)]);
	});
	method("delete", function (name, value) {
		var l = list(this, "delete");
		name = usv(name);
		var byValue = value !== undefined;
		if (byValue) value = usv(value);
		for (var i = l.length - 1; i >= 0; i--) {
			if (l[i][0] === name && (!byValue || l[i][1] === value)) l.splice(i, 1);
		}
	});
	method("get", function (name) {
		var l = list(this, "get");
		name = usv(name);
		for (var i = 0; i < l.length; i++) if (l[i][0] === name) return l[i][1];
		return null;
	});
	method("getAll", function (name) {
		var l = list(this, "getAll"), out = [];
		name = usv(name);
		for (var i = 0; i < l.length; i++) if (l[i][0] === name) out.push(l[i][1]);
		return out;
	});
	method("has", function (name, value) {
		var l = list(this, "has");
		name = usv(name);
		var byValue = value !== undefined;
		if (byValue) value = usv(value);
		for (var i = 0; i < l.length; i++) {
			if (l[i][0] === name && (!byValue || l[i][1] === value)) return true;
		}
		return false;
	});
	method("set", function (name, value) {
		var l = list(this, "set");
		name = usv(name);
		value = usv(value);
		var found = false;
		for (var i = 0; i < l.length;) {
			if (l[i][0] !== name) {
				i++;
			} else if (!found) {
				l[i][1] = value;
				found = true;
				i++;
			} else {
				l.splice(i, 1);
			}
		}
		if (!found) l.push([name, value]);
	});
	method("sort", function () {
		var l = list(this, "sort");
		var keyed = l.map(function (pair, i) { return [pair, i]; });
		keyed.sort(function (a, b) {
			return a[0][0] < b[0][0] ? -1 : a[0][0] > b[0][0] ? 1 : a[1] - b[1];
		});
		for (var i = 0; i < keyed.length; i++) l[i] = keyed[i][0];
	});
	method("forEach", function (callback, thisArg) {
		var l = list(this, "forEach");
		if (typeof callback !== "function") {
			throw new TypeError("Failed to execute 'forEach' on 'URLSearchParams': The callback provided as parameter 1 is not a function.");
		}
		for (var i = 0; i < l.length; i++) callback.call(thisArg, l[i][1], l[i][0], this);
	});
	method("entries", function () {
		return list(this, "entries").map(function (p) { return [p[0], p[1]]; })[Symbol.iterator]();
	});
	method("keys", function () {
		return list(this, "keys").map(function (p) { return p[0]; })[Symbol.iterator]();
	});
	method("values", function () {
		return list(this, "values").map(function (p) { return p[1]; })[Symbol.iterator]();
	});
	method("toString", function () {
		return list(this, "toString").map(function (p) { return encode(p[0]) + "=" + encode(p[1]); }).join("&");
	});
	Object.defineProperty(P, "size", {
		get: function () { return list(this, "size").length; },
		enumerable: true,
		configurable: true
	});
	Object.defineProperty(P, Symbol.iterator, {value: P.entries, writable: true, configurable: true});
	Object.defineProperty(P, Symbol.toStringTag, {value: "URLSearchParams", configurable: true});
	return URLSearchParams;
})()`, false)

// installURLSearchParams defines URLSearchParams and returns its constructor,
// used for URL.searchParams; nil if the program failed.
func installURLSearchParams(runtime *goja.Runtime) *goja.Object {
	value, err := runtime.RunProgram(urlSearchParamsProgram)
	if err != nil {
		return nil
	}
	ctor, ok := value.(*goja.Object)
	if !ok {
		return nil
	}
	_ = runtime.Set("URLSearchParams", ctor)
	return ctor
}

// newURLSearchParams is new URLSearchParams(query) from ctor, or a bare
// object when there is no constructor to call.
func newURLSearchParams(runtime *goja.Runtime, ctor *goja.Object, query string) *goja.Object {
	if ctor != nil {
		if params, err := runtime.New(ctor, runtime.ToValue(query)); err == nil {
			return params
		}
	}
	return runtime.NewObject()
}
