package jsengine

import "testing"

func TestChromeGlobalsArePlaceholders(t *testing.T) {
	result := runInlineScript(t, `
		function check(got, want, what) {
			if (got !== want) throw new Error(what + ": got " + String(got) + ", want " + String(want));
		}
		var threw = "";
		try { notAChromeGlobal; } catch (e) { threw = e.name; }
		check(threw, "ReferenceError", "an undeclared variable");
		check(typeof notAChromeGlobal, "undefined", "typeof an undeclared variable");

		check(typeof MessagePort, "function", "an interface Chrome has");
		check("MessagePort" in window, true, "in window");
		check(MessagePort, window.MessagePort, "built once");
		threw = "";
		try { new MessagePort(); } catch (e) { threw = e.message; }
		check(threw, "Illegal constructor", "an interface no page constructs");
		check(typeof MessagePort.prototype.postMessage, "function", "its members are phantoms");
		check(MessagePort.prototype instanceof EventTarget, true, "its parent");
		check(Object.prototype.toString.call(MessagePort.prototype), "[object MessagePort]", "toStringTag");

		var reader = new FileReader();
		check(reader instanceof FileReader, true, "a constructible one");
		var onload = function () {};
		reader.onload = onload;
		check(reader.onload, onload, "an assigned accessor keeps its value");
		check(typeof new Blob(["a"]).text, "function", "Blob");

		var key = new KeyboardEvent("keydown", {key: "a"});
		check(key.type, "keydown", "an event placeholder is the stubs' Event");
		check(key instanceof KeyboardEvent && key instanceof UIEvent, true, "event chain");

		check(typeof CSS.supports, "function", "a namespace");
		check(NodeFilter.SHOW_ELEMENT + NodeFilter.FILTER_SKIP, 4, "a callback interface's constants");
		check(NodeFilter.prototype, undefined, "a callback interface has no prototype");
		check(typeof XMLHttpRequestEventTarget, "function", "an interface");
		check(GPUBufferUsage.MAP_READ, 1, "a namespace's constants");
		check(typeof MessageChannel, "undefined", "MessageChannel is left to React's setTimeout fallback");
		check(typeof WebAssembly, "undefined", "WebAssembly is left out");
		check(typeof Temporal, "undefined", "language builtins are left out");
	`)
	requireNoErrors(t, result)
}

func TestAPagesOwnGlobalWinsOverAPlaceholder(t *testing.T) {
	result := runInlineScript(t, `
		var ReadableStream = "mine";
		window.Blob = function Blob() { this.own = true; };
		if (ReadableStream !== "mine") throw new Error("a declared global lost to the placeholder");
		if (!new Blob().own) throw new Error("an assigned global lost to the placeholder");
		Notification = 5;
		if (window.Notification !== 5) throw new Error("an implicit global assignment did not land on window");
	`)
	requireNoErrors(t, result)
}

// Code that wraps the browser's accessors takes their getters from the
// descriptors and calls them; those of stubbed members answer with the stub's
// value, and window's own accessors are accessors whatever the stubs made them.
func TestChromeAccessorsHaveChromesDescriptors(t *testing.T) {
	session := NewPageJSSession("https://example.com/", Options{}, nil)
	_ = session.ExecuteInline(Script{Kind: ExternalScript, ScriptURL: "https://cdn.example/tool.js", Source: `
		function check(got, want, what) {
			if (got !== want) throw new Error(what + ": got " + String(got) + ", want " + String(want));
		}
		var current = Object.getOwnPropertyDescriptor(Document.prototype, "currentScript");
		check(typeof current.get, "function", "Document.prototype.currentScript is an accessor");
		check(current.get.call(document), document.currentScript, "its getter answers with the stub's value");
		check(typeof Object.getOwnPropertyDescriptor(window, "document").get, "function", "window.document is an accessor");
		check(Object.getOwnPropertyDescriptor(window, "document").get.call(window), document, "window.document's getter");
		check(typeof Object.getOwnPropertyDescriptor(window, "closed").get, "function", "window.closed, which the stubs leave out");
		check(typeof Reflect.getOwnPropertyDescriptor(HTMLCollection.prototype, "length").get, "function", "HTMLCollection.length");
		check(typeof Object.getOwnPropertyDescriptors(Node.prototype).firstChild.get, "function", "getOwnPropertyDescriptors");
		check("url" in Request.prototype && "responseURL" in XMLHttpRequest.prototype, true, "stubbed interfaces get Chrome's members");
		check(Object.getOwnPropertyDescriptor(Document.prototype, "createElement").value !== undefined, true, "a method stays a value");
		var phantomOnBuiltin = Object.getOwnPropertyNames(Array.prototype).filter(function (k) {
			var v = Array.prototype[k];
			return typeof v === "function" && String(v) === "";
		});
		check(phantomOnBuiltin.join(","), "", "language builtins get no phantom members");
	`}, 1)
	session.Seal()
	requireNoErrors(t, session.Wait())
}
