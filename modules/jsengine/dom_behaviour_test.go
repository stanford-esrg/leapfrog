package jsengine

import (
	"errors"
	"strings"
	"testing"
)

// fetchedURLs are the URLs a session's scripts asked for with fetch().
func fetchedURLs(result Result) map[string]bool {
	urls := map[string]bool{}
	for _, u := range result.URLs {
		if u.API == "fetch" {
			urls[u.URL] = true
		}
	}
	return urls
}

func TestDOMContentLoadedReachesWindowAndWindowOnloadRuns(t *testing.T) {
	result := runInlineScript(t, `
		document.addEventListener("DOMContentLoaded", function () { fetch("/document-ready"); });
		window.addEventListener("DOMContentLoaded", function (e) {
			fetch("/window-ready?" + (e.target === document) + (e.currentTarget === window));
		});
		window.onload = function () { fetch("/onload"); };
	`)
	requireNoErrors(t, result)
	got := fetchedURLs(result)
	for _, want := range []string{"/document-ready", "/window-ready?truetrue", "/onload"} {
		if !got["https://example.com"+want] {
			t.Errorf("%s was not fetched; fetched %v", want, got)
		}
	}
}

// A script the page injects gets its load event once it has run, and its
// error event when it could not be fetched; what the handlers inject runs too.
func TestInjectedScriptsGetLoadAndErrorEvents(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{
		MaxRecursiveScripts: 5,
		OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
			go func() {
				switch {
				case strings.HasSuffix(scriptURL, "/loader.js"):
					_ = ticket.Complete(Script{ScriptURL: scriptURL, Source: `window.cp = function (id) { fetch("/config/" + id + ".json"); };`}, true, nil)
				case strings.HasSuffix(scriptURL, "/missing.js"):
					_ = ticket.Complete(Script{ScriptURL: scriptURL}, false, errors.New("404"))
				default:
					_ = ticket.Complete(Script{ScriptURL: scriptURL, Source: `fetch("/fallback-ran");`}, true, nil)
				}
			}()
			return true
		},
	}, nil)
	if err := session.ExecuteInline(Script{Source: `
		var loader = document.createElement("script");
		loader.onload = function () { cp("d14d2899"); };
		loader.addEventListener("load", function (e) { fetch("/listener?" + (e.type === "load")); });
		loader.src = "https://example.com/loader.js";
		document.head.appendChild(loader);

		var missing = document.createElement("script");
		missing.onerror = function () {
			var fallback = document.createElement("script");
			fallback.src = "https://example.com/fallback.js";
			document.head.appendChild(fallback);
		};
		missing.src = "https://example.com/missing.js";
		document.head.appendChild(missing);
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	result := session.Wait()
	got := fetchedURLs(result)
	for _, want := range []string{"/config/d14d2899.json", "/listener?true", "/fallback-ran"} {
		if !got["https://example.com"+want] {
			t.Errorf("%s was not fetched; fetched %v (errors %v)", want, got, result.Errors)
		}
	}
}

func TestURLSearchParamsIsChromes(t *testing.T) {
	result := runInlineScript(t, `
		function check(got, want, what) {
			if (got !== want) throw new Error(what + ": got " + JSON.stringify(got) + ", want " + JSON.stringify(want));
		}
		check(new URLSearchParams({a: 1, b: "x y"}).toString(), "a=1&b=x+y", "record");
		check(new URLSearchParams([["a", "1"], ["b", "2"], ["a", "3"]]).toString(), "a=1&b=2&a=3", "sequence keeps order");
		check(new URLSearchParams("?b=2&a=1&b=3").toString(), "b=2&a=1&b=3", "string keeps order");
		check(new URLSearchParams("s=%2B&t=a+b").get("s") + "|" + new URLSearchParams("t=a+b").get("t"), "+|a b", "decoding");
		var amp = new URLSearchParams();
		amp.append("s", " &");
		check(amp.toString(), "s=+%26", "encoding");
		check(new URLSearchParams("q=!'()~*").toString(), "q=%21%27%28%29%7E*", "form-urlencoded set");
		var p = new URLSearchParams("a=1&b=2&a=3");
		check(p.size, 3, "size");
		check(p.getAll("a").join(","), "1,3", "getAll");
		check(p.has("a", "3") && !p.has("a", "9"), true, "has(name, value)");
		p.set("a", "x");
		check(p.toString(), "a=x&b=2", "set keeps the first and drops the rest");
		p.append("c", "4");
		p.delete("b", "nope");
		check(p.toString(), "a=x&b=2&c=4", "delete(name, value) matches the value");
		var sorted = new URLSearchParams("c=1&a=2&b=3&a=1");
		sorted.sort();
		check(sorted.toString(), "a=2&a=1&b=3&c=1", "sort is stable");
		check([...new URLSearchParams("a=1&b=2")].map(function (e) { return e.join("="); }).join("&"), "a=1&b=2", "iterable");
		check("size" in URLSearchParams.prototype, true, "size on the prototype");
		check(new URLSearchParams(new URLSearchParams("x=1")).get("x"), "1", "copy");
		check(new URL("https://example.com/?a=1&b=2").searchParams.get("b"), "2", "URL.searchParams");
		check(Object.prototype.toString.call(p), "[object URLSearchParams]", "toStringTag");
	`)
	requireNoErrors(t, result)
}

func TestQuerySelectorAllReturnsANodeList(t *testing.T) {
	result := runInlineScript(t, `
		var list = document.querySelectorAll("div.none");
		if (!(list instanceof NodeList)) throw new Error("not a NodeList");
		if (list.length !== 0 || list.item(0) !== null) throw new Error("empty list: " + list.length);
		if (typeof list.forEach !== "function" || typeof list[Symbol.iterator] !== "function") throw new Error("not iterable");
		if (NodeList.prototype.forEach !== Array.prototype.forEach) throw new Error("forEach is not Array's, as in Chrome");
		var n = 0;
		for (var node of list) n++;
		list.forEach(function () { n++; });
		if (n !== 0) throw new Error("iterated an empty list");
	`)
	requireNoErrors(t, result)
}

func TestClassListIsADOMTokenList(t *testing.T) {
	result := runInlineScript(t, `
		function check(got, want, what) {
			if (got !== want) throw new Error(what + ": got " + JSON.stringify(got) + ", want " + JSON.stringify(want));
		}
		var el = document.createElement("div");
		var list = el.classList;
		check(list instanceof DOMTokenList, true, "instanceof");
		list.add("b", "a", "b");
		check(el.className, "b a", "order as added, no duplicates");
		check(el.getAttribute("class"), "b a", "class attribute follows");
		check(list.length + ":" + list.item(1) + ":" + list[0], "2:a:b", "length, item, index");
		check([...list].join(","), "b,a", "iterable");
		var seen = [];
		list.forEach(function (t) { seen.push(t); });
		check(seen.join(","), "b,a", "forEach");
		check(list.replace("b", "c") && el.className === "c a", true, "replace");
		check(list.toggle("a") === false && el.className === "c", true, "toggle off");
		check(list.toggle("a", true) === true && list.toggle("a", true) === true && el.className === "c a", true, "toggle force");
		el.className = "x  y x";
		check(list.contains("y") && list.length === 2 && list.value === "x  y x", true, "follows className");
		el.setAttribute("class", "z");
		check(list.contains("z") && !list.contains("x"), true, "follows setAttribute");
		list.value = "p q";
		check(el.className + "|" + String(list), "p q|p q", "value and toString");
		var threw = false;
		try { list.add(""); } catch (e) { threw = e.name === "SyntaxError"; }
		check(threw, true, "an empty token is a SyntaxError");
		threw = false;
		try { list.supports("a"); } catch (e) { threw = e instanceof TypeError; }
		check(threw, true, "classList has no supported tokens");
	`)
	requireNoErrors(t, result)
}

func TestAbortControllerAndTheMissingInterfaces(t *testing.T) {
	result := runInlineScript(t, `
		function check(got, want, what) {
			if (got !== want) throw new Error(what + ": got " + JSON.stringify(got) + ", want " + JSON.stringify(want));
		}
		var controller = new AbortController();
		var signal = controller.signal;
		var heard = [];
		signal.onabort = function () { heard.push("onabort"); };
		signal.addEventListener("abort", function (e) { heard.push(e.type); });
		check(signal instanceof AbortSignal && signal instanceof EventTarget && !signal.aborted, true, "signal");
		controller.abort();
		controller.abort();
		check(heard.join(","), "onabort,abort", "abort fires once");
		check(signal.aborted && signal.reason instanceof DOMException && signal.reason.name === "AbortError", true, "reason");
		var threw = false;
		try { signal.throwIfAborted(); } catch (e) { threw = e === signal.reason; }
		check(threw, true, "throwIfAborted");
		check(AbortSignal.abort("why").reason, "why", "AbortSignal.abort");
		var any = AbortSignal.any([new AbortController().signal, AbortSignal.abort("first")]);
		check(any.aborted && any.reason === "first", true, "AbortSignal.any");
		check(new DOMException("m", "NotFoundError").code, 8, "DOMException code");
		check(DOMException.ABORT_ERR, 20, "DOMException constants");
		check(new DOMException("m") instanceof Error, true, "DOMException is an Error");
		check(typeof Attr === "function" && typeof DocumentType === "function" && typeof HTMLCollection === "function", true, "interfaces");
		check(document.doctype instanceof DocumentType && document.doctype.name === "html" && document.doctype.nodeType === 10, true, "doctype");
		var timed = AbortSignal.timeout(10);
		timed.onabort = function () { fetch("/timed-out?" + timed.reason.name); };
	`)
	requireNoErrors(t, result)
	if !fetchedURLs(result)["https://example.com/timed-out?TimeoutError"] {
		t.Errorf("AbortSignal.timeout did not abort during the drain: %v", fetchedURLs(result))
	}
}

func TestStaticFallbackSkipsURLsTheScriptCompletes(t *testing.T) {
	got := extractStaticURLFallback(`
		var a = "https://sdk.privacy-center.org/abc/loader.js?target=" + document.domain;
		var b = 'https://cdn.example.com/' + path;
		var c = "https://cdn.example.com/lib.js";
		var d = "https://api.example.com/v1?key=&";
		load("https://example.com/app.js?v=3", "//static.example.com/a.css");
	`)
	want := map[string]bool{
		"https://cdn.example.com/lib.js": true,
		"https://example.com/app.js?v=3": true,
		"//static.example.com/a.css":     true,
	}
	found := map[string]bool{}
	for _, u := range got {
		found[u] = true
	}
	if len(found) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for u := range found {
		if !want[u] {
			t.Fatalf("got %v, want %v", got, want)
		}
	}
}

func TestSourceTextDecodesWhatIsNotUTF8(t *testing.T) {
	// "Přijmout" in windows-1250: ř is 0xF8.
	cp1250 := "var label = \"P\xf8ijmout\";"
	if got := SourceText(cp1250, "windows-1250"); got != `var label = "Přijmout";` {
		t.Errorf("windows-1250: %q", got)
	}
	// Unlabelled, it is windows-1252, where 0xF8 is ø.
	if got := SourceText(cp1250, ""); got != `var label = "Pøijmout";` {
		t.Errorf("unlabelled: %q", got)
	}
	const utf = `var label = "Přijmout";`
	if got := SourceText(utf, "windows-1250"); got != utf {
		t.Errorf("UTF-8 source must be left alone, got %q", got)
	}

	result := runInlineScript(t, "var s = \"caf\xe9\"; if (s.length !== 4) throw new Error(\"length \" + s.length);")
	requireNoErrors(t, result)
}
