package jsengine

import (
	"strings"
	"testing"
)

func TestChromeNamesAreChrome151s(t *testing.T) {
	set := chromeNames()
	if !strings.HasPrefix(set.version, "151.") {
		t.Fatalf("names are from Chrome %q; regenerate with the Chrome the user agent claims", set.version)
	}
	for _, c := range []struct {
		iface, prop string
		want        bool
	}{
		{"HTMLScriptElement", "noModule", true},
		{"HTMLScriptElement", "appendChild", true}, // inherited from Node
		{"HTMLDivElement", "noModule", false},
		{chromeDocument, "location", true},
		{chromeDocument, "createElement", true},
		{chromeDocument, "attachEvent", false},
		{chromeDocument, "all", false},
		{chromeDocument, "hasPrivateToken", true}, // [SecureContext], as a crawled https page is
		{chromeConsole, "timeLog", true},
		{chromeConsole, "attachEvent", false},
	} {
		if got := chromeHas(c.iface, c.prop); got != c.want {
			t.Errorf("chromeHas(%s, %s) = %v, want %v", c.iface, c.prop, got, c.want)
		}
	}
}

// Each element stub's interface (tagInterfaces) is Chrome's for its tag, or
// an ancestor of it.
func TestStubInterfacesAgreeWithChromes(t *testing.T) {
	for tag, stub := range tagInterfaces {
		chain := []string{}
		for iface := chromeInterfaceFor(tag); iface != ""; iface = chromeNames().interfaces[iface].parent {
			chain = append(chain, iface)
			if iface == stub {
				break
			}
		}
		if chain[len(chain)-1] != stub {
			t.Errorf("<%s> is a %s in the stubs; Chrome's chain is %v", tag, stub, chain)
		}
	}
}

// Unmodelled properties answer as in Chrome: a phantom for a member Chrome
// has, undefined for any other name.
func TestUnmodelledPropertiesAnswerAsInChrome(t *testing.T) {
	result := runInlineScript(t, `
		function expect(ok, what) { if (!ok) throw new Error(what); }

		// Chrome's own members, which the stubs don't model.
		expect(typeof document.startViewTransition === "function", "document.startViewTransition");
		document.startViewTransition(function () {}).finished;
		expect(typeof document.createElement("script").noModule !== "undefined", "script.noModule");
		expect(typeof console.timeLog === "function", "console.timeLog");

		// Not Chrome's.
		expect(document.attachEvent === undefined, "document.attachEvent");
		expect(document.documentMode === undefined, "document.documentMode");
		expect(!document.all, "document.all");
		expect(document.createElement("div").noModule === undefined, "div.noModule");
		expect(document.createElement("div")["jQuery36001234"] === undefined, "a jQuery expando");
		expect(console.attachEvent === undefined, "console.attachEvent");
		expect(document.then === undefined, "document.then");
		expect(document[Symbol.iterator] === undefined, "document[Symbol.iterator]");

		// Feature tests with "in", on the object and on its prototype.
		expect("noModule" in HTMLScriptElement.prototype, "noModule in HTMLScriptElement.prototype");
		expect("loading" in HTMLImageElement.prototype, "loading in HTMLImageElement.prototype");
		expect("loading" in document.createElement("img"), "loading in an <img>");
		expect("startViewTransition" in document, "startViewTransition in document");
		expect(!("loading" in document.createElement("div")), "loading in a <div>");
		expect(!("attachEvent" in document), "attachEvent in document");
		expect(!("createElementOrig" in document), "createElementOrig in document");
		expect(!Object.keys(HTMLScriptElement.prototype).length, "Chrome's members enumerable on a stub prototype");
		String(document.createElement("a"));

		// A name a page sets is there when it reads it back, Chrome's or not.
		var sc = document.createElement("script");
		sc.noModule = true;
		expect(sc.noModule === true, "script.noModule set by the page");
		expect(document.createElement("script").noModule !== true, "one script's noModule on another");
		document.myLib = {v: 1};
		expect(document.myLib.v === 1, "document expando");
		var el = document.createElement("div");
		el.__cache = 2;
		expect(el.__cache === 2, "element expando");
	`)
	requireNoErrors(t, result)
}

// Cookiebot's loader saves createElement under its own name only if that
// name is unset, so a phantom for every unknown name would hide its banner.
func TestALoaderSavingCreateElementGetsItsScript(t *testing.T) {
	result := runInlineScript(t, `
		if (void 0 === document.createElementOrig) {
			document.createElementOrig = document.createElement;
			document.createElement = function (tag) {
				return document.createElementOrig.call(document, tag);
			};
		}
		var s = document.createElementOrig("script");
		s.src = "/cc.js";
		document.head.appendChild(s);
	`)
	requireNoErrors(t, result)
	if !discovered(result, "https://example.com/cc.js") {
		t.Fatalf("the banner script was not requested (urls %v)", result.URLs)
	}
}

func TestUnmodelledReadsAreCounted(t *testing.T) {
	requireNoErrors(t, runInlineScript(t, `
		document.elementFromPoint;
		document.notAChromeName1234;
	`))
	has := func(reads []UnmodelledRead, name string) bool {
		for _, r := range reads {
			if r.Name == name && r.Count > 0 {
				return true
			}
		}
		return false
	}
	if !has(UnmodelledReads.Top(1<<20, true), "document.elementFromPoint") {
		t.Errorf("a read of an unmodelled Chrome member was not counted as Chrome's")
	}
	if !has(UnmodelledReads.Top(1<<20, false), "document.notAChromeName1234") {
		t.Errorf("a read of an invented name was not counted as one")
	}
}

// Didomi's consent loader fetches its legacy build unless all of these
// checks (from its loader.js) pass, as they do in Chrome.
func TestDidomiSeesAModernBrowser(t *testing.T) {
	result := runInlineScript(t, `
		var legacy = function () { try {
			return !("noModule" in HTMLScriptElement.prototype) || "function" != typeof Set ||
				"function" != typeof Symbol || "function" != typeof Object.assign ||
				"function" != typeof [].find || "function" != typeof [].flatMap ||
				"function" != typeof Array.from || "function" != typeof Promise ||
				"function" != typeof [].includes || "function" != typeof Number.isInteger ||
				"function" != typeof "".repeat || "function" != typeof WeakSet ||
				"function" != typeof Object.values || "function" != typeof Object.entries ||
				"function" != typeof "".includes || "function" != typeof "".startsWith ||
				!(1 === new Map([["key", "value"]]).size) ||
				function () { try { return !Array.from(new Set) } catch (t) { return !0 } }() ||
				"function" != typeof Object.defineProperty || "function" != typeof Object.hasOwn ||
				"function" != typeof "".replaceAll ||
				function () { try { return !new RegExp("\\p{L}", "u").test("a") } catch (t) { return !0 } }();
		} catch (t) { return !0 } }();
		if (legacy) throw new Error("Didomi would load its legacy build");
	`)
	requireNoErrors(t, result)
}
