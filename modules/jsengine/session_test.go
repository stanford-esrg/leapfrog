package jsengine

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// runInlineScript runs source as the page's only inline script through a
// full PageJSSession and returns the result. Every script is treated as
// resource-capturing.
func runInlineScript(t *testing.T, source string) Result {
	t.Helper()
	session := NewPageJSSession("https://example.com/page", Options{}, nil)
	if err := session.ExecuteInline(Script{Source: source}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	return session.Wait()
}

func requireNoErrors(t *testing.T, result Result) {
	t.Helper()
	if len(result.Errors) > 0 {
		t.Fatalf("unexpected script errors: %v", result.Errors)
	}
}

func TestURLSearchParamsStub(t *testing.T) {
	result := runInlineScript(t, `
		var params = new URLSearchParams("a=1&b=hello");
		if (params.get("a") !== "1") throw new Error("get a failed: " + params.get("a"));
		if (params.get("b") !== "hello") throw new Error("get b failed: " + params.get("b"));
		if (params.has("c")) throw new Error("has c should be false");
		params.set("c", "3");
		if (params.toString().indexOf("c=3") === -1) throw new Error("toString missing c=3: " + params.toString());
		fetch("/search?" + params.toString());
	`)
	requireNoErrors(t, result)

	found := false
	for _, u := range result.URLs {
		if strings.Contains(u.URL, "/search?") && strings.Contains(u.URL, "c=3") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a recorded fetch URL containing the rebuilt query string, got %v", result.URLs)
	}
}

func TestServiceWorkerStubDoesNotCrash(t *testing.T) {
	result := runInlineScript(t, `
		if (!navigator.serviceWorker) throw new Error("navigator.serviceWorker missing");
		if (typeof navigator.serviceWorker.ready.then !== "function") throw new Error("ready is not thenable");
		navigator.serviceWorker.ready.then(function(reg) {
			if (typeof reg.setCacheBreakers !== "function") throw new Error("setCacheBreakers missing");
			reg.setCacheBreakers();
		});
	`)
	requireNoErrors(t, result)
}

func TestWorkerGlobalScopeStubDoesNotCrash(t *testing.T) {
	result := runInlineScript(t, `
		if (typeof WorkerGlobalScope === "undefined") throw new Error("WorkerGlobalScope missing");
		if (self instanceof WorkerGlobalScope) throw new Error("self should not be a WorkerGlobalScope instance");
	`)
	requireNoErrors(t, result)
}

func TestDocumentCurrentScriptDuringInlineExecution(t *testing.T) {
	result := runInlineScript(t, `
		if (document.currentScript === null) throw new Error("currentScript should be set while running");
		if (document.currentScript.src !== "") throw new Error("inline script should have empty src, got " + document.currentScript.src);
	`)
	requireNoErrors(t, result)
}

func TestDocumentCurrentScriptDuringExternalExecution(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{}, nil)
	ticket, err := session.ExpectExternalScript("https://example.com/chunk.js", 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	if err := ticket.Complete(Script{
		Source: `
			if (!document.currentScript) throw new Error("currentScript missing for external script");
			if (document.currentScript.src !== "https://example.com/chunk.js") {
				throw new Error("unexpected currentScript.src: " + document.currentScript.src);
			}
		`,
	}, true, nil); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	session.Seal()
	result := session.Wait()
	requireNoErrors(t, result)
}

// TestExternalSourceMapCommentDoesNotFailScript checks that a trailing
// https:// sourceMappingURL comment does not stop the script running; goja's
// default loader only understands file:// and would fail the whole script.
func TestExternalSourceMapCommentDoesNotFailScript(t *testing.T) {
	// goja only checks the literal last line, so no trailing newline.
	source := "var ran = false;\n" +
		"ran = true;\n" +
		"if (!ran) throw new Error(\"script body did not execute\");\n" +
		"//# sourceMappingURL=https://example.com/bundle.js.map"
	result := runInlineScript(t, source)
	requireNoErrors(t, result)
}

func TestDynamicImportIsNeutralized(t *testing.T) {
	result := runInlineScript(t, `import("/chunk.js").then(function(m) {});`)
	requireNoErrors(t, result)

	found := false
	for _, u := range result.URLs {
		if u.API == "dynamic-import" && strings.HasSuffix(u.URL, "/chunk.js") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a recorded dynamic-import URL, got %v", result.URLs)
	}
}

// TestAppendChildRecordsScriptSrc checks that appending a script element
// records its src at the appendChild call, not only at the .src assignment.
func TestAppendChildRecordsScriptSrc(t *testing.T) {
	result := runInlineScript(t, `
		var s = document.createElement("script");
		s.src = "https://example.com/gtm.js";
		document.head.appendChild(s);
	`)
	requireNoErrors(t, result)

	found := false
	for _, u := range result.URLs {
		if u.API == "element.script.appendChild" && u.URL == "https://example.com/gtm.js" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected appendChild to record the script's src, got %v", result.URLs)
	}
}

// TestInsertBeforeRecordsScriptSrc checks that the insertBefore idiom (as in
// the Google Tag Manager snippet) records the same way as appendChild.
func TestInsertBeforeRecordsScriptSrc(t *testing.T) {
	result := runInlineScript(t, `
		var s = document.createElement("script");
		s.src = "https://example.com/gtm.js";
		var ref = document.createElement("div");
		document.head.appendChild(ref);
		document.head.insertBefore(s, ref);
	`)
	requireNoErrors(t, result)

	found := false
	for _, u := range result.URLs {
		if u.API == "element.script.appendChild" && u.URL == "https://example.com/gtm.js" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected insertBefore to record the script's src, got %v", result.URLs)
	}
}

// TestAppendChildTriggersOnDynamicScript is the end-to-end version of
// TestAppendChildRecordsScriptSrc, checking the OnDynamicScript callback the
// crawler relies on.
func TestAppendChildTriggersOnDynamicScript(t *testing.T) {
	var gotURLs []string
	session := NewPageJSSession("https://example.com/page", Options{
		MaxRecursiveScripts: 5,
		OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
			gotURLs = append(gotURLs, scriptURL)
			// Complete must be called from another goroutine (a synchronous
			// call deadlocks) and must be called at all, or Seal/Wait hang.
			go func() {
				if err := ticket.Complete(Script{ScriptURL: scriptURL}, false, nil); err != nil {
					t.Errorf("Complete: %v", err)
				}
			}()
			return true
		},
	}, nil)

	if err := session.ExecuteInline(Script{Source: `
		var s = document.createElement("script");
		s.src = "https://example.com/gtm.js";
		document.head.appendChild(s);
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	result := session.Wait()
	requireNoErrors(t, result)

	found := false
	for _, u := range gotURLs {
		if u == "https://example.com/gtm.js" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected OnDynamicScript to fire for the appended script, got %v", gotURLs)
	}
}

func TestJQueryStaticReadyAndDeferred(t *testing.T) {
	result := runInlineScript(t, `
		if (typeof jQuery.ready !== "function") throw new Error("jQuery.ready missing");
		var readyRan = false;
		jQuery.ready(function() { readyRan = true; });
		if (!readyRan) throw new Error("jQuery.ready callback did not run");

		if (typeof jQuery.Deferred !== "function") throw new Error("jQuery.Deferred missing");
		var resolvedValue = null;
		var dfd = jQuery.Deferred();
		dfd.done(function(v) { resolvedValue = v; });
		dfd.resolve("ok");
		if (resolvedValue !== "ok") throw new Error("Deferred.done did not receive resolved value, got " + resolvedValue);

		// done() registered after resolve() should still fire immediately.
		var lateValue = null;
		dfd.done(function(v) { lateValue = v; });
		if (lateValue !== "ok") throw new Error("Deferred.done after resolve should fire immediately, got " + lateValue);
	`)
	requireNoErrors(t, result)
}

func TestMutationObserverStubDoesNotCrash(t *testing.T) {
	result := runInlineScript(t, `
		var mo = new MutationObserver(function() {});
		mo.observe(document.body, { childList: true });
		mo.disconnect();
	`)
	requireNoErrors(t, result)
}

func TestIntersectionObserverStubFiresLazyLoadWithoutScrolling(t *testing.T) {
	result := runInlineScript(t, `
		var img = document.createElement("img");
		img.setAttribute("data-src", "https://example.com/lazy-hero.jpg");

		var io = new IntersectionObserver(function(entries) {
			entries.forEach(function(entry) {
				if (entry.isIntersecting) {
					entry.target.src = entry.target.getAttribute("data-src");
				}
			});
		});
		io.observe(img);
	`)
	requireNoErrors(t, result)

	found := false
	for _, u := range result.URLs {
		if strings.Contains(u.URL, "lazy-hero.jpg") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected the lazy-loaded image URL to be recorded once IntersectionObserver fired, got %v", result.URLs)
	}
}

func TestIntlStubDoesNotCrash(t *testing.T) {
	result := runInlineScript(t, `
		if (typeof Intl === "undefined") throw new Error("Intl missing");
		var nf = new Intl.NumberFormat("en-US");
		nf.format(1234);
		var dtf = new Intl.DateTimeFormat("en-US");
		dtf.format(new Date());
		var collator = new Intl.Collator("en-US");
		if (typeof collator.compare("a", "b") !== "number") throw new Error("Collator.compare should return a number");
	`)
	requireNoErrors(t, result)
}

func TestQuerySelectorAllReturnsEmptyOnMissRatherThanFabricating(t *testing.T) {
	// Pages read data from <script type="application/json"> tags this way; a
	// fabricated element would make JSON.parse(undefined) throw.
	result := runInlineScript(t, `
		var nodes = document.querySelectorAll('script[type="application/json"]');
		if (nodes.length !== 0) throw new Error("expected empty NodeList, got length " + nodes.length);
		var parsed = Array.from(nodes).map(function(e) { return JSON.parse(e.textContent || e.innerText); });
		if (parsed.length !== 0) throw new Error("expected no parsed entries");

		// A selector asking whether something is on the page still finds
		// nothing (see TestQuerySelectorAnswersMountPointsWithAPlaceholder).
		if (document.querySelector('script[type="application/json"]') !== null) throw new Error("expected null for an attribute selector");

		var el = document.createElement("div");
		if (el.querySelectorAll(".x").length !== 0) throw new Error("expected empty array from element-level querySelectorAll miss");
		if (el.querySelector("script[src]") !== null) throw new Error("expected null from element-level querySelector of an attribute selector");
	`)
	requireNoErrors(t, result)
}

// querySelector answers a plain id/class/tag lookup (a mount point) with a
// stable placeholder until it is removed. Selectors that test whether
// something exists (attributes, pseudo-classes, links, meta) get null, so a
// loader checking for its own tag still injects.
func TestQuerySelectorAnswersMountPointsWithAPlaceholder(t *testing.T) {
	result := runInlineScript(t, `
		var app = document.querySelector("#app .hero img.lazy");
		if (!app) throw new Error("expected a placeholder for a mount-point lookup");
		if (app.tagName !== "IMG" || app.className !== "lazy") throw new Error("placeholder should take the last compound's tag and class, got " + app.tagName + " ." + app.className);
		if (document.querySelector("#app .hero img.lazy") !== app) throw new Error("the same selector should find the same placeholder");
		if (document.querySelector("#main") !== document.getElementById("main")) throw new Error("#id and getElementById should agree");
		app.addEventListener("load", function () {});
		app.getAttribute("data-src");

		var none = ['script[src*="gtm.js"]', 'link[rel=preload]', 'meta[name=viewport]', 'a:hover', 'div, span', 'script.loader', 'iframe.ad', '[data-x]'];
		none.forEach(function (sel) {
			if (document.querySelector(sel) !== null) throw new Error("expected null for " + sel);
		});

		var banner = document.querySelector(".banner");
		banner.remove();
		if (document.querySelector(".banner") !== null) throw new Error("a removed placeholder should not be found again");
		var byId = document.getElementById("modal");
		byId.parentNode.removeChild(byId);
		if (document.getElementById("modal") !== null) throw new Error("a removed getElementById placeholder should not be found again");
		var n = 0;
		while (document.getElementById("loop") && n < 10) { document.getElementById("loop").remove(); n++; }
		if (n !== 1) throw new Error("a remove-until-gone loop should end after one pass, took " + n);
	`)
	requireNoErrors(t, result)
}

// A script selector by attribute finds the page's own script tags, e.g. a
// consent loader reading its site ID from its own data attribute.
func TestScriptSelectorsFindThePagesScriptTags(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{}, nil)
	for i, source := range []string{
		`
		var me = document.querySelector("script[src*='otSDKStub']");
		if (!me) throw new Error("the running script did not find its own tag");
		var id = me.getAttribute("data-domain-script");
		fetch("https://cdn.cookielaw.org/consent/" + id + "/" + id + ".json");
		`,
		`
		function expect(ok, what) { if (!ok) throw new Error(what); }
		expect(document.querySelector('script[data-domain-script="abc-123"]'), "an earlier script's tag, by value");
		expect(document.querySelector("script[data-domain-script]"), "an earlier script's tag, by name");
		expect(document.querySelector("script[src^='https://cdn.cookielaw.org/']"), "^=");
		expect(document.querySelector('script[src$="otSDKStub.js"]'), "$=");
		expect(document.querySelectorAll("SCRIPT[src*=cookielaw]").length === 1, "querySelectorAll");
		expect(document.querySelectorAll("script[src]").length === 2, "both scripts by src");
		expect(document.querySelector("script[src*='gtm.js']") === null, "a script the page lacks");
		expect(document.querySelector("script[data-domain-script='other']") === null, "another value");
		fetch("/second-ok");
		`,
	} {
		url := []string{"https://cdn.cookielaw.org/scripttemplates/otSDKStub.js", "https://example.com/app.js"}[i]
		ticket, err := session.ExpectExternalScript(url, i)
		if err != nil {
			t.Fatalf("ExpectExternalScript: %v", err)
		}
		attrs := map[string]string{"src": url}
		if i == 0 {
			attrs["data-domain-script"] = "abc-123"
		}
		if err := ticket.Complete(Script{Source: source, Attrs: attrs}, true, nil); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}
	session.Seal()
	result := session.Wait()
	requireNoErrors(t, result)
	for _, want := range []string{"https://cdn.cookielaw.org/consent/abc-123/abc-123.json", "https://example.com/second-ok"} {
		if !discovered(result, want) {
			t.Errorf("not requested: %s (urls %v)", want, result.URLs)
		}
	}
}

func TestParseScriptSelector(t *testing.T) {
	attrs := map[string]string{"src": "https://cdn.example.com/a/loader.js", "class": "x cmp", "lang": "en-US"}
	for selector, want := range map[string]bool{
		"script[src]": true, "script[ src ]": true, "script[data-x]": false,
		`script[src="https://cdn.example.com/a/loader.js"]`: true, "script[src='x']": false,
		"script[src*=loader]": true, "script[src^=https]": true, "script[src$='.js']": true,
		"script[class~=cmp]": true, "script[class~=cm]": false, "script[lang|=en]": true,
		"script[src*='']": false,
	} {
		match, ok := parseScriptSelector(selector)
		if !ok {
			t.Errorf("%s: not parsed", selector)
			continue
		}
		if got := match(attrs); got != want {
			t.Errorf("%s: %v, want %v", selector, got, want)
		}
	}
	for _, selector := range []string{"script", "div[src]", "script[src][async]", "script[src*=a b]", "[src]", "script.loader"} {
		if _, ok := parseScriptSelector(selector); ok {
			t.Errorf("%s: parsed, want left to the other lookups", selector)
		}
	}
}

// Elements are instances of their DOM interfaces, which exist as globals.
func TestElementsAreInstancesOfTheirInterfaces(t *testing.T) {
	result := runInlineScript(t, `
		var s = document.createElement("script"), img = new Image(), div = document.createElement("div");
		if (!(s instanceof HTMLScriptElement) || !(s instanceof HTMLElement) || !(s instanceof Element) || !(s instanceof Node)) throw new Error("script element chain");
		if (!(img instanceof HTMLImageElement)) throw new Error("Image() should be an HTMLImageElement");
		if (!(div instanceof HTMLDivElement) || div instanceof HTMLScriptElement) throw new Error("div element chain");
		if (!(document.createElement("x-widget") instanceof HTMLElement)) throw new Error("a custom element is an HTMLElement");
		if (!(document.createTextNode("t") instanceof Text)) throw new Error("text node");
		if (!(document instanceof Document)) throw new Error("document");
		if (Node.ELEMENT_NODE !== 1 || Node.DOCUMENT_NODE !== 9) throw new Error("Node constants");
		[HTMLTemplateElement, HTMLIFrameElement, HTMLLinkElement, HTMLVideoElement, SVGElement, DocumentFragment].forEach(function (C) {
			if (typeof C !== "function") throw new Error("missing interface");
		});
		Element.prototype.polyfilled = function () { return 42; };
		if (div.polyfilled() !== 42) throw new Error("a prototype polyfill should reach element stubs");
		class Widget extends HTMLElement { constructor() { super(); this.ready = true; } }
		if (!new Widget().ready) throw new Error("a custom element constructor should run");
	`)
	requireNoErrors(t, result)
}

// The stub jQuery provides the statics pages commonly call.
func TestJQueryStubStatics(t *testing.T) {
	result := runInlineScript(t, `
		var seen = [];
		$.each([10, 20], function (i, v) { seen.push(i + ":" + v); });
		$.each({a: 1}, function (k, v) { seen.push(k + "=" + v); });
		if (seen.join(",") !== "0:10,1:20,a=1") throw new Error("$.each: " + seen.join(","));
		var merged = $.extend(true, {a: {b: 1}}, {a: {c: 2}}, {d: 3});
		if (merged.a.b !== 1 || merged.a.c !== 2 || merged.d !== 3) throw new Error("$.extend deep");
		if (!$.isFunction(function () {}) || $.inArray(2, [1, 2]) !== 1 || $.trim("  x ") !== "x") throw new Error("helpers");
		if ($.map([1, 2], function (v) { return v * 2; }).join() !== "2,4") throw new Error("$.map");
		$.fn.carousel = function () { return "plugin"; };
		if ($(".slides").carousel() !== "plugin") throw new Error("a $.fn plugin should be callable on a selection");
		$.getJSON("/api/items", function (data) {});
		$.ajax({url: "/api/feed", data: {page: 2}});
		$.getScript("/widget.js");
	`)
	requireNoErrors(t, result)
	for _, url := range []string{"https://example.com/api/items", "https://example.com/api/feed?page=2", "https://example.com/widget.js"} {
		if !discovered(result, url) {
			t.Errorf("%s was not discovered (urls %v)", url, result.URLs)
		}
	}
}

// requestIdleCallback, postMessage, history, the observers and the text
// codecs exist and behave.
func TestIdleMessageHistoryObserverAndCodecStubs(t *testing.T) {
	result := runInlineScript(t, `
		requestIdleCallback(function (deadline) {
			if (deadline.timeRemaining() <= 0) throw new Error("no idle time");
			fetch("/idle-ran");
		});
		window.addEventListener("message", function (e) {
			if (e.data === "tick" && e.origin === "https://example.com") fetch("/message-ran");
		});
		window.postMessage("tick", "*");
		history.pushState({a: 1}, "", "/next");
		if (history.state.a !== 1) throw new Error("history.state");
		new ResizeObserver(function () {}).observe(document.body);
		new PerformanceObserver(function () {}).observe({type: "paint"});
		var bytes = new TextEncoder().encode("é");
		if (bytes.length !== 2 || new TextDecoder().decode(bytes) !== "é") throw new Error("text codecs");
	`)
	requireNoErrors(t, result)
	for _, url := range []string{"https://example.com/idle-ran", "https://example.com/message-ran"} {
		if !discovered(result, url) {
			t.Errorf("%s was not discovered (urls %v)", url, result.URLs)
		}
	}
}

func TestCryptoStubDoesNotCrash(t *testing.T) {
	result := runInlineScript(t, `
		if (typeof crypto === "undefined") throw new Error("crypto missing");
		var arr = new Uint8Array(16);
		crypto.getRandomValues(arr);
		var allZero = true;
		for (var i = 0; i < arr.length; i++) if (arr[i] !== 0) allZero = false;
		if (allZero) throw new Error("getRandomValues left the array all zeros");

		if (typeof crypto.randomUUID() !== "string") throw new Error("randomUUID should return a string");

		crypto.subtle.digest("SHA-256", arr.buffer).then(function(buf) {});
	`)
	requireNoErrors(t, result)
}

func TestNodeAndHTMLElementStubsDoNotCrash(t *testing.T) {
	result := runInlineScript(t, `
		if (typeof Node === "undefined") throw new Error("Node missing");
		if (typeof HTMLElement === "undefined") throw new Error("HTMLElement missing");
		if (self instanceof Node) throw new Error("self should not be a Node instance");
		if (Node.ELEMENT_NODE !== 1) throw new Error("Node.ELEMENT_NODE should be 1, got " + Node.ELEMENT_NODE);

		var el = document.createElement("div");
		if (el.scrollTop !== 0) throw new Error("scrollTop should default to 0");
		el.scrollTop = 50; // real elements allow assignment even if it's a no-op here
	`)
	requireNoErrors(t, result)
}

func TestCustomElementsAndJQueryScrollStubsDoNotCrash(t *testing.T) {
	result := runInlineScript(t, `
		if (typeof customElements === "undefined") throw new Error("customElements missing");
		customElements.define("x-widget", function() {});
		customElements.whenDefined("x-widget").then(function() {});

		jQuery(window).scrollTop();
		jQuery(window).scrollTop(100);
	`)
	requireNoErrors(t, result)
}

func TestMissingConstructorArgumentsDoNotProduceLiteralUndefinedStrings(t *testing.T) {
	result := runInlineScript(t, `
		var ev = new Event();
		if (ev.type !== "") throw new Error("Event() with no args should default type to empty string, got " + JSON.stringify(ev.type));

		var req = new Request();
		if (req.url.indexOf("undefined") !== -1) throw new Error("Request() with no args leaked literal 'undefined' into url: " + req.url);

		var url = new URL("", "https://example.com/base");
		if (url.href.indexOf("undefined") !== -1) throw new Error("URL() with empty arg leaked literal 'undefined': " + url.href);
	`)
	requireNoErrors(t, result)
}

func positions(cs []classifiedScript) []int {
	var out []int
	for _, c := range cs {
		out = append(out, c.position)
	}
	return out
}

func TestComputeExecutionClosureNoCapturers(t *testing.T) {
	collected := []classifiedScript{
		{position: 0, capturesResources: false},
		{position: 1, capturesResources: false},
	}

	if closure := computeExecutionClosure(collected); closure != nil {
		t.Fatalf("expected nil closure when nothing captures resources, got %v", closure)
	}
}

func TestComputeExecutionClosureIncludesEarlierDependencies(t *testing.T) {
	// Shuffled, as external scripts arrive out of document order. Only 2
	// captures: 0 and 1 precede it and are kept, 3 follows and is dropped.
	collected := []classifiedScript{
		{position: 3, capturesResources: false},
		{position: 0, capturesResources: false},
		{position: 2, capturesResources: true},
		{position: 1, capturesResources: false},
	}

	closure := computeExecutionClosure(collected)

	got := positions(closure)
	want := []int{0, 1, 2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("closure positions = %v, want %v", got, want)
	}
}

func TestComputeExecutionClosureLastScriptCaptures(t *testing.T) {
	collected := []classifiedScript{
		{position: 0, capturesResources: false},
		{position: 1, capturesResources: false},
		{position: 2, capturesResources: true},
	}

	closure := computeExecutionClosure(collected)

	got := positions(closure)
	want := []int{0, 1, 2}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("closure positions = %v, want %v (whole page included)", got, want)
	}
}

func TestComputeExecutionClosureEmptyInput(t *testing.T) {
	if closure := computeExecutionClosure(nil); closure != nil {
		t.Fatalf("expected nil closure for empty input, got %v", closure)
	}
}

// TestSafeDrainRecoversFromPanic checks that a panic in a queued callback
// during the post-script drain is returned as an error rather than crashing
// the process.
func TestSafeDrainRecoversFromPanic(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{}, nil)
	session.ensureRuntime() // built lazily, at execution
	session.drain = func(func() bool, bool) []error {
		panic("simulated drain panic")
	}

	errs := session.safeDrain(false)
	if len(errs) != 1 {
		t.Fatalf("expected exactly one error from safeDrain, got %v", errs)
	}
	if !strings.Contains(errs[0].Error(), "simulated drain panic") {
		t.Fatalf("expected panic message in the returned error, got %v", errs[0])
	}
}

// TestSafeDrainInterruptsRunawayCallback checks that DrainTimeoutMs stops a
// queued callback that never returns; the drain otherwise bounds only the
// number of tasks, not wall-clock time.
func TestSafeDrainInterruptsRunawayCallback(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{DrainTimeoutMs: 50}, nil)
	if err := session.ExecuteInline(Script{Source: `
		setTimeout(function () {
			while (true) {}
		}, 0);
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()

	done := make(chan Result, 1)
	go func() { done <- session.Wait() }()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("session did not finish within 2s of a 50ms DrainTimeoutMs -- runaway callback was not interrupted")
	}
}

// TestSafeDrainStopsAfterTheFirstInterruptedCallback: goja clears an
// interrupt after unwinding a top-level call, and each callback is one, so the
// drain must stop the remaining callbacks too, not just the interrupted one.
func TestSafeDrainStopsAfterTheFirstInterruptedCallback(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{DrainTimeoutMs: 50}, nil)
	if err := session.ExecuteInline(Script{Source: `
		window.addEventListener("load", function () { while (true) {} });
		window.addEventListener("load", function () { while (true) {} });
		setTimeout(function () { while (true) {} }, 0);
		setTimeout(function () { while (true) {} }, 0);
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}

	// Seal blocks until the session, drain included, has finished, so call it
	// off the test goroutine.
	done := make(chan Result, 1)
	go func() {
		session.Seal()
		done <- session.Wait()
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("the drain ran on past its budget: a callback after the interrupted one was not stopped")
	}
}

// newSessionStuckOnDynamicScript builds a session whose inline script injects
// a dynamic script that is accepted for fetch but never completed. The
// channel yields that ticket only after Seal, so callers must call Seal (on
// another goroutine, since it blocks) before reading from it.
func newSessionStuckOnDynamicScript(t *testing.T, waitMs int) (*PageJSSession, <-chan *ExternalScriptTicket) {
	t.Helper()

	tickets := make(chan *ExternalScriptTicket, 1)
	session := NewPageJSSession("https://example.com/page", Options{
		ScriptWaitTimeoutMs: waitMs,
		MaxRecursiveScripts: 5,
		OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
			select {
			case tickets <- ticket:
			default:
			}
			return true // accepted for fetch, then never completed
		},
	}, nil)

	if err := session.ExecuteInline(Script{Source: `
		var s = document.createElement("script");
		s.src = "https://example.com/chunk.js";
		document.head.appendChild(s);
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}

	return session, tickets
}

// TestSealReturnsWhenDynamicScriptNeverCompletes: Seal must not pin its crawl
// worker waiting on a fetch that itself needs a crawl worker.
func TestSealReturnsWhenDynamicScriptNeverCompletes(t *testing.T) {
	session, tickets := newSessionStuckOnDynamicScript(t, 150)

	sealed := make(chan struct{})
	go func() {
		session.Seal()
		close(sealed)
	}()

	<-tickets // the dynamic fetch has been handed out and will never complete

	select {
	case <-sealed:
	case <-time.After(5 * time.Second):
		t.Fatal("Seal did not return: the worker is pinned on a script fetch that will never land")
	}

	result := session.Wait()
	if !hasErrorContaining(result.Errors, "gave up waiting") {
		t.Fatalf("expected an abandoned-fetch error explaining the timeout, got %v", result.Errors)
	}
}

// TestLateCompleteDoesNotBlockAfterDeadline: a Complete arriving after the
// session gave up must return rather than block on a channel nobody reads.
func TestLateCompleteDoesNotBlockAfterDeadline(t *testing.T) {
	session, tickets := newSessionStuckOnDynamicScript(t, 150)

	go session.Seal()
	ticket := <-tickets
	session.Wait() // owner has now given up and returned

	done := make(chan struct{})
	go func() {
		// Ignore the error: ErrSessionClosed is the expected outcome here.
		_ = ticket.Complete(Script{ScriptURL: "https://example.com/chunk.js", Source: "var x = 1;"}, true, nil)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Complete blocked after the session finished; the worker would be pinned for the rest of the crawl")
	}
}

func hasErrorContaining(errs []error, substr string) bool {
	for _, err := range errs {
		if strings.Contains(err.Error(), substr) {
			return true
		}
	}
	return false
}

// TestAbandonRacingCompletionDoesNotPanic races completions against the
// deadline for injected scripts in Phase 2, checking that a completer that
// settles after abandonPending cannot panic (e.g. by sending on a closed
// channel). The page queues timers to widen the window by slowing the drain.
func TestAbandonRacingCompletionDoesNotPanic(t *testing.T) {
	const (
		iterations = 6
		scripts    = 16
		deadlineMs = 40
	)

	for iter := 0; iter < iterations; iter++ {
		tickets := make(chan *ExternalScriptTicket, scripts)
		session := NewPageJSSession("https://example.com/page", Options{
			ScriptWaitTimeoutMs: deadlineMs,
			DrainTimeoutMs:      2000,
			MaxRecursiveScripts: scripts,
			OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
				tickets <- ticket
				return true
			},
		}, nil)

		var src strings.Builder
		for i := 0; i < scripts; i++ {
			fmt.Fprintf(&src, "var s%d=document.createElement(\"script\");"+
				"s%d.src=\"https://example.com/c%d.js\";document.head.appendChild(s%d);\n",
				i, i, i, i)
		}
		// Slow the post-script drain so s.done stays open.
		src.WriteString(`for (var k = 0; k < 60; k++) {
			setTimeout(function () { var t = 0; for (var j = 0; j < 2000; j++) { t += j; } }, 0);
		}`)
		if err := session.ExecuteInline(Script{Source: src.String()}, 0); err != nil {
			t.Fatalf("ExecuteInline: %v", err)
		}

		sealed := make(chan struct{})
		go func() { session.Seal(); close(sealed) }()

		var wg sync.WaitGroup
		for i := 0; i < scripts; i++ {
			ticket := <-tickets
			wg.Add(1)
			go func(i int, ticket *ExternalScriptTicket) {
				defer wg.Done()
				// Spread completions across the deadline.
				time.Sleep(time.Duration(i*deadlineMs*2/scripts) * time.Millisecond)
				_ = ticket.Complete(Script{
					ScriptURL: fmt.Sprintf("https://example.com/c%d.js", i),
					Source:    "var x = 1;",
				}, true, nil)
			}(i, ticket)
		}

		wg.Wait()
		<-sealed
		session.Wait()
	}
}

// TestAbandonThenCancelledDynamicScriptDoesNotPanic: after the Phase 1
// deadline abandons the initial scripts, a rejected dynamic script is
// cancelled, and the abandoned fetches then complete. None of this may send on
// a closed channel.
func TestAbandonThenCancelledDynamicScriptDoesNotPanic(t *testing.T) {
	const iterations = 10

	for iter := 0; iter < iterations; iter++ {
		rejected := make(chan struct{}, 1)
		session := NewPageJSSession("https://example.com/page", Options{
			ScriptWaitTimeoutMs: 60,
			MaxRecursiveScripts: 4,
			OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
				select {
				case rejected <- struct{}{}:
				default:
				}
				return false // ad/tracker: not enqueued, so the ticket is cancelled
			},
		}, nil)

		if err := session.ExecuteInline(Script{Source: `
			var s = document.createElement("script");
			s.src = "https://tracker.example.com/px.js";
			document.head.appendChild(s);
		`}, 0); err != nil {
			t.Fatalf("ExecuteInline: %v", err)
		}

		// Outstanding at Seal, so run() sits on the Phase 1 deadline.
		var stragglers []*ExternalScriptTicket
		for i := 0; i < 3; i++ {
			ticket, err := session.ExpectExternalScript(
				fmt.Sprintf("https://example.com/initial%d.js", i), i)
			if err != nil {
				t.Fatalf("ExpectExternalScript: %v", err)
			}
			stragglers = append(stragglers, ticket)
		}

		session.Seal()
		<-rejected
		session.Wait()

		for i, ticket := range stragglers {
			_ = ticket.Complete(Script{
				ScriptURL: fmt.Sprintf("https://example.com/initial%d.js", i),
				Source:    "var x = 1;",
			}, true, nil)
		}
	}
}

// requireExecutionsOpen asserts that s.executions was never closed: a late
// completeExternal sends on it, and a send on a closed channel panics.
func requireExecutionsOpen(t *testing.T, s *PageJSSession) {
	t.Helper()
	select {
	case _, ok := <-s.executions:
		if !ok {
			t.Fatal("s.executions was closed: any late Complete can now panic the process")
		}
	default:
	}
}

// TestExecutionsChannelStaysOpen covers both ways a session can finish --
// every ticket settling normally, and the deadline abandoning them.
func TestExecutionsChannelStaysOpen(t *testing.T) {
	// A dynamic script completing during run()'s read loop settles the last
	// ticket from inside completeExternal.
	t.Run("last dynamic ticket settles", func(t *testing.T) {
		session := NewPageJSSession("https://example.com/page", Options{
			MaxRecursiveScripts: 5,
			OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
				go func() {
					_ = ticket.Complete(Script{ScriptURL: scriptURL, Source: "var x = 1;"}, true, nil)
				}()
				return true
			},
		}, nil)
		if err := session.ExecuteInline(Script{Source: `
			var s = document.createElement("script");
			s.src = "https://example.com/chunk.js";
			document.head.appendChild(s);
		`}, 0); err != nil {
			t.Fatalf("ExecuteInline: %v", err)
		}
		session.Seal()
		session.Wait()
		requireExecutionsOpen(t, session)
	})

	t.Run("deadline abandons tickets", func(t *testing.T) {
		session, tickets := newSessionStuckOnDynamicScript(t, 150)
		go session.Seal()
		<-tickets
		session.Wait()
		requireExecutionsOpen(t, session)
	})
}

func TestSetTimeoutWithOnlyACallbackRuns(t *testing.T) {
	// setTimeout(fn) with no delay argument must not panic.
	result := runInlineScript(t, `
		setTimeout(function () { fetch("/after-timeout"); });
		setTimeout(function (a, b) {
			if (a !== 1 || b !== "two") throw new Error("extra arguments not forwarded");
			fetch("/with-args");
		}, 0, 1, "two");
	`)
	requireNoErrors(t, result)

	seen := map[string]bool{}
	for _, u := range result.URLs {
		seen[u.URL] = true
	}
	for _, want := range []string{"https://example.com/after-timeout", "https://example.com/with-args"} {
		if !seen[want] {
			t.Fatalf("expected %s to be recorded, got %v", want, result.URLs)
		}
	}
}

func TestAtobBtoa(t *testing.T) {
	result := runInlineScript(t, `
		if (btoa("hello") !== "aGVsbG8=") throw new Error("btoa: " + btoa("hello"));
		if (atob("aGVsbG8=") !== "hello") throw new Error("atob padded: " + atob("aGVsbG8="));
		if (atob("aGVsbG8") !== "hello") throw new Error("atob unpadded");
		if (atob(" aGVs\nbG8= ") !== "hello") throw new Error("atob whitespace");
		if (atob(btoa("ÿ\u0000a")) !== "ÿ\u0000a") throw new Error("latin1 round trip");
		if (window.atob !== atob) throw new Error("window.atob missing");
		var threw = false;
		try { btoa("☃"); } catch (e) { threw = e.name === "InvalidCharacterError"; }
		if (!threw) throw new Error("btoa of a non-Latin1 string must throw InvalidCharacterError");
		threw = false;
		try { atob("a"); } catch (e) { threw = e.name === "InvalidCharacterError"; }
		if (!threw) throw new Error("atob of a malformed string must throw InvalidCharacterError");
		fetch("/" + atob("cGF0aA=="));
	`)
	requireNoErrors(t, result)
	found := false
	for _, u := range result.URLs {
		if u.URL == "https://example.com/path" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected the URL built with atob to be recorded, got %v", result.URLs)
	}
}

func TestScriptThatRunsOutItsBudgetIsMarkedTimedOut(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{TimeoutMs: 100}, nil)
	ticket, err := session.ExpectExternalScript("https://example.com/spin.js", 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	_ = ticket.Complete(Script{ScriptURL: "https://example.com/spin.js", Source: "while (true) {}"}, true, nil)
	session.Seal()
	result := session.Wait()

	for _, entry := range result.Necessity {
		if entry.ScriptURL == "https://example.com/spin.js" {
			if !entry.Failed || !entry.TimedOut {
				t.Fatalf("expected a failed, timed-out script, got %+v", entry)
			}
			return
		}
	}
	t.Fatalf("no necessity entry for the script: %+v", result.Necessity)
}

func TestSessionStopsAtTheCrawlDeadline(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	// A budget far longer than the test: only the deadline can stop this.
	session := NewPageJSSession("https://example.com/page", Options{TimeoutMs: 30_000, Context: ctx}, nil)
	first, err := session.ExpectExternalScript("https://example.com/spin.js", 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	second, err := session.ExpectExternalScript("https://example.com/after.js", 1)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	_ = first.Complete(Script{ScriptURL: "https://example.com/spin.js", Source: "fetch('/before'); while (true) {}"}, true, nil)
	_ = second.Complete(Script{ScriptURL: "https://example.com/after.js", Source: "fetch('/after-deadline');"}, true, nil)

	done := make(chan Result, 1)
	go func() {
		session.Seal()
		done <- session.Wait()
	}()

	time.Sleep(300 * time.Millisecond)
	cancel()

	select {
	case result := <-done:
		for _, u := range result.URLs {
			if strings.HasSuffix(u.URL, "/after-deadline") {
				t.Fatalf("a script after the deadline still ran: %v", result.URLs)
			}
		}
		for _, entry := range result.Necessity {
			if entry.ScriptURL == "https://example.com/spin.js" && entry.TimedOut {
				t.Fatalf("a script cut off by the crawl deadline must not count as timed out")
			}
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the session kept running past the crawl deadline")
	}
}

func TestTimedOutScriptIsSkippedOnLaterPages(t *testing.T) {
	const url = "https://example.com/spin.js"
	var mu sync.Mutex
	slow := map[string]bool{}
	opts := Options{
		TimeoutMs:       100,
		OnScriptTimeout: func(u string) { mu.Lock(); slow[u] = true; mu.Unlock() },
		SkipScript:      func(u string) bool { mu.Lock(); defer mu.Unlock(); return slow[u] },
	}
	run := func(page string) (Result, time.Duration) {
		started := time.Now()
		session := NewPageJSSession(page, opts, nil)
		ticket, err := session.ExpectExternalScript(url, 0)
		if err != nil {
			t.Fatalf("ExpectExternalScript: %v", err)
		}
		_ = ticket.Complete(Script{ScriptURL: url, Source: "while (true) {}"}, true, nil)
		session.Seal()
		return session.Wait(), time.Since(started)
	}
	entry := func(result Result) ScriptNecessity {
		for _, e := range result.Necessity {
			if e.ScriptURL == url {
				return e
			}
		}
		return ScriptNecessity{}
	}

	first, _ := run("https://example.com/a")
	if e := entry(first); !e.Executed || !e.TimedOut {
		t.Fatalf("expected the first page to run the script and time out, got %+v", e)
	}
	second, took := run("https://example.com/b")
	if e := entry(second); e.Executed {
		t.Fatalf("expected the later page to skip a script that already timed out, got %+v", e)
	}
	if took > 90*time.Millisecond {
		t.Fatalf("a skipped script should cost nothing, the page took %s", took)
	}
}

// runInline runs one inline script on a fresh page and returns the session's
// result and how long the page took.
func runInline(t *testing.T, source string) (Result, time.Duration) {
	t.Helper()
	session := NewPageJSSession("https://example.com/page", Options{TimeoutMs: 1500}, nil)
	start := time.Now()
	if err := session.ExecuteInline(Script{Source: source}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	done := make(chan Result, 1)
	go func() {
		session.Seal()
		done <- session.Wait()
	}()
	select {
	case result := <-done:
		return result, time.Since(start)
	case <-time.After(10 * time.Second):
		t.Fatal("page session never finished")
		return Result{}, 0
	}
}

func recordedURL(result Result, url string) bool {
	for _, u := range result.URLs {
		if u.URL == url {
			return true
		}
	}
	return false
}

// Runaway recursion ends at the call-depth cap, like a browser's stack
// overflow, rather than at the script timeout after growing a huge stack.
func TestRunawayRecursionStopsAtTheCallDepthCap(t *testing.T) {
	result, took := runInline(t, `
		function down(n) { return down(n + 1) + 1; }
		down(0);
	`)
	if took > 500*time.Millisecond {
		t.Fatalf("runaway recursion ran for %v; the depth cap should end it well before the 1.5 s timeout", took)
	}
	for _, err := range result.Errors {
		if strings.Contains(err.Error(), "timeout") {
			t.Fatalf("expected a stack overflow, not a timeout: %v", err)
		}
	}
	if len(result.Errors) == 0 {
		t.Fatalf("expected the recursion to fail")
	}
}

// Ordinary recursion well within the cap is untouched.
func TestModerateRecursionStillRuns(t *testing.T) {
	result, _ := runInline(t, `
		function depth(n) { return n === 0 ? 0 : 1 + depth(n - 1); }
		if (depth(2000) === 2000) fetch("/deep-ok");
	`)
	if !recordedURL(result, "https://example.com/deep-ok") {
		t.Fatalf("recursion 2,000 deep must still run: %v", result.Errors)
	}
}

// offsetParent and parentElement answer as a detached element's do, so the
// usual position and upward walks end instead of spinning on phantoms.
func TestLayoutAndParentWalksEnd(t *testing.T) {
	result, took := runInline(t, `
		var el = document.createElement("div"), top = 0;
		while (el) { top += el.offsetTop; el = el.offsetParent; }
		if (top === 0) fetch("/offset-ok");

		var parent = document.createElement("div");
		var child = document.createElement("span");
		parent.appendChild(child);
		if (child.parentElement === parent) fetch("/parent-ok");
		var up = child, hops = 0;
		while (up.parentElement) { up = up.parentElement; hops++; }
		if (hops === 1) fetch("/walk-ok");
		if (document.body.parentElement === document.documentElement || document.body.parentElement) fetch("/body-ok");
	`)
	if took > 500*time.Millisecond {
		t.Fatalf("layout/parent walks took %v; they should end at once", took)
	}
	for _, want := range []string{"/offset-ok", "/parent-ok", "/walk-ok", "/body-ok"} {
		if !recordedURL(result, "https://example.com"+want) {
			t.Fatalf("expected %s; errors: %v", want, result.Errors)
		}
	}
}

// Children, siblings and content writes answer as in Chrome, so the loops
// pages build on firstChild end, and the page is visible.
func TestChildListsAndVisibilityAnswerAsInChrome(t *testing.T) {
	result, took := runInline(t, `
		function expect(ok, what) { if (!ok) throw new Error(what); }
		var d = document.createElement("div");
		expect(d.firstChild === null && d.lastChild === null && !d.hasChildNodes(), "an empty <div>");
		var a = document.createElement("span"), b = document.createElement("b");
		d.appendChild(a);
		d.appendChild(b);
		expect(d.firstChild === a && d.lastChild === b && a.nextSibling === b && b.previousSibling === a, "sibling links");
		var n = 0;
		while (d.firstChild && n < 10) { d.removeChild(d.firstChild); n++; }
		expect(n === 2 && d.childNodes.length === 0 && a.parentNode === null, "a remove-every-child loop");

		var src = document.createElement("div"), dst = document.createElement("div");
		src.appendChild(a);
		src.appendChild(b);
		var moved = 0;
		while (src.firstChild && moved < 10) { dst.appendChild(src.firstChild); moved++; }
		expect(moved === 2 && dst.childNodes.length === 2 && a.parentNode === dst, "a move-every-child loop");
		b.remove();
		expect(dst.lastChild === a && a.nextSibling === null, "remove()");
		var walked = 0;
		for (var c = dst.firstChild; c && walked < 10; c = c.nextSibling) walked++;
		expect(walked === 1, "a sibling walk");

		var p = document.createElement("p");
		p.textContent = "hello";
		expect(p.firstChild && p.firstChild.nodeType === 3 && p.firstChild.nodeName === "#text" && p.firstChild.data === "hello", "the text node textContent makes");
		p.innerHTML = '<a href="/x">x</a><b>y</b>';
		expect(p.firstChild.tagName === "A" && p.childNodes.length === 1 && p.firstChild.parentNode === p, "the element innerHTML makes");
		p.innerHTML = "";
		expect(p.firstChild === null, "innerHTML cleared");
		var style = document.createElement("style");
		style.textContent = ".a{}";
		expect(style.firstChild.nodeValue === ".a{}", "a <style>'s text node");
		expect(document.documentElement.firstChild === document.head && document.head.nextSibling === document.body, "<html>'s children");

		var text = document.createTextNode("x");
		expect(text.nodeType === 3 && text.tagName === undefined && text.data === "x", "a text node");
		expect(document.createComment("c").nodeType === 8 && document.createDocumentFragment().nodeType === 11, "comment and fragment");

		expect(document.visibilityState === "visible" && document.hidden === false && document.prerendering === false, "visibility");
	`)
	requireNoErrors(t, result)
	if took > 500*time.Millisecond {
		t.Fatalf("took %v; every loop here should end at once", took)
	}
}

// fetchGate is a FetchResource that records how many sessions are inside it
// at once, and can hold each caller until released.
type fetchGate struct {
	current, peak atomic.Int32
	hold          chan struct{}
}

func (g *fetchGate) fetch(string, map[string]string) (RealFetchResult, bool) {
	n := g.current.Add(1)
	for {
		p := g.peak.Load()
		if n <= p || g.peak.CompareAndSwap(p, n) {
			break
		}
	}
	if g.hold != nil {
		<-g.hold
	} else {
		time.Sleep(50 * time.Millisecond)
	}
	g.current.Add(-1)
	return RealFetchResult{}, false
}

// Sessions sharing slots run their scripts at most that many at a time; the
// rest wait their turn rather than all running at once.
func TestExecutionSlotsBoundConcurrentSessions(t *testing.T) {
	slots := NewExecutionSlots(2, 2)
	gate := &fetchGate{}
	_, _, runningBefore := SessionCounts()

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			session := NewPageJSSession(fmt.Sprintf("https://example.com/%d", i),
				Options{TimeoutMs: 5000, Slots: slots, FetchResource: gate.fetch}, nil)
			_ = session.ExecuteInline(Script{Source: `fetch("/x");`}, 0)
			session.Seal()
			session.Wait()
		}(i)
	}
	wg.Wait()

	if got := gate.peak.Load(); got > 2 {
		t.Fatalf("%d sessions ran scripts at once with 2 slots", got)
	}
	if got := gate.peak.Load(); got < 1 {
		t.Fatalf("no session ran its script")
	}
	if _, _, running := SessionCounts(); running != runningBefore {
		t.Fatalf("slots not given back: %d sessions still counted as running", running-runningBefore)
	}
}

// A session queued for a slot when the crawl ends finishes without running
// anything, and without building a runtime, rather than waiting for the slot.
func TestSessionWaitingForASlotStopsAtTheDeadline(t *testing.T) {
	slots := NewExecutionSlots(1, 1)
	gate := &fetchGate{hold: make(chan struct{})}
	defer close(gate.hold)

	holder := NewPageJSSession("https://example.com/holder",
		Options{TimeoutMs: 10_000, Slots: slots, FetchResource: gate.fetch}, nil)
	_ = holder.ExecuteInline(Script{Source: `fetch("/hold");`}, 0)
	go holder.Seal()
	deadline := time.Now().Add(2 * time.Second)
	for gate.current.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if gate.current.Load() == 0 {
		t.Fatalf("the first session never took the slot")
	}

	ctx, cancel := context.WithCancel(context.Background())
	completed := make(chan Result, 1)
	waiter := NewPageJSSession("https://example.com/waiter",
		Options{TimeoutMs: 1500, Slots: slots, Context: ctx},
		func(result Result) { completed <- result })
	_ = waiter.ExecuteInline(Script{Source: `fetch("/should-not-run");`}, 0)
	go waiter.Seal()

	time.Sleep(100 * time.Millisecond)
	cancel()
	select {
	case result := <-completed:
		if recordedURL(result, "https://example.com/should-not-run") {
			t.Fatalf("a session that never got a slot ran its script")
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the session waiting for a slot did not finish at the deadline")
	}
	waiter.Wait()
	if waiter.runtime != nil {
		t.Fatalf("a session that never ran should never have built a runtime")
	}
}

// The runtime exists only while the session runs: not while it waits for its
// scripts, and not once it has finished.
func TestRuntimeLivesOnlyWhileTheSessionRuns(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{TimeoutMs: 1500}, nil)
	ticket, err := session.ExpectExternalScript("https://example.com/app.js", 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	if session.runtime != nil {
		t.Fatalf("runtime built before the session ran")
	}
	session.Seal() // returns at once: the script is still pending

	_ = ticket.Complete(Script{ScriptURL: "https://example.com/app.js", Source: `fetch("/ran");`}, true, nil)
	result := session.Wait()
	if !recordedURL(result, "https://example.com/ran") {
		t.Fatalf("the script did not run: %v", result.Errors)
	}
	if session.runtime != nil {
		t.Fatalf("runtime still held after the session finished")
	}
}

// The crawl's deadline can fire while sessions are finishing: a session's
// deadline watch must not touch the runtime its session has already let go.
func TestDeadlineWhileSessionsFinish(t *testing.T) {
	for round := 0; round < 20; round++ {
		ctx, cancel := context.WithCancel(context.Background())
		var wg sync.WaitGroup
		for i := 0; i < 50; i++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				session := NewPageJSSession("https://example.com/", Options{TimeoutMs: 1500, Context: ctx}, nil)
				_ = session.ExecuteInline(Script{Source: `var x = 1;`}, 0)
				session.Seal()
				session.Wait()
			}()
		}
		time.Sleep(time.Duration(round%5) * time.Millisecond)
		cancel()
		wg.Wait()
	}
}

// A session waiting for a script it injected gives up its running slot, so
// another page can run meanwhile; it takes one back when the script arrives.
func TestWaitingForInjectedScriptsFreesTheRunningSlot(t *testing.T) {
	slots := NewExecutionSlots(1, 2)

	tickets := make(chan *ExternalScriptTicket, 1)
	waiter := NewPageJSSession("https://example.com/a", Options{
		TimeoutMs:           1500,
		ScriptWaitTimeoutMs: 10_000,
		MaxRecursiveScripts: 5,
		Slots:               slots,
		OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
			tickets <- ticket
			return true
		},
	}, nil)
	_ = waiter.ExecuteInline(Script{Source: `
		var s = document.createElement("script");
		s.src = "https://example.com/chunk.js";
		document.head.appendChild(s);
	`}, 0)
	go waiter.Seal()

	var ticket *ExternalScriptTicket
	select {
	case ticket = <-tickets:
	case <-time.After(5 * time.Second):
		t.Fatalf("the injected script was never requested")
	}

	// With the only running slot, this page can run only if the first one
	// gave it up while waiting.
	other := NewPageJSSession("https://example.com/b", Options{TimeoutMs: 1500, Slots: slots}, nil)
	_ = other.ExecuteInline(Script{Source: `fetch("/b-ran");`}, 0)
	done := make(chan Result, 1)
	go func() {
		other.Seal()
		done <- other.Wait()
	}()
	select {
	case result := <-done:
		if !recordedURL(result, "https://example.com/b-ran") {
			t.Fatalf("the other page did not run: %v", result.Errors)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("another page could not run while the first waited for its injected script")
	}

	go func() {
		_ = ticket.Complete(Script{ScriptURL: "https://example.com/chunk.js", Source: `fetch("/chunk-ran");`}, true, nil)
	}()
	result := waiter.Wait()
	if !recordedURL(result, "https://example.com/chunk-ran") {
		t.Fatalf("the injected script did not run once it arrived: %v", result.Errors)
	}
}

// document.currentScript exposes the running script's tag and attributes, and
// the tag stays findable by id afterwards (as consent loaders rely on).
func TestCurrentScriptCarriesItsTagAttributes(t *testing.T) {
	session := NewPageJSSession("https://www.example.com/", Options{}, nil)
	ticket, err := session.ExpectExternalScript("https://cdn.example.net/uc.js", 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	ticket.SetAttributes(map[string]string{
		"id": "Cookiebot", "src": "//cdn.example.net/uc.js", "data-cbid": "abc-123",
		"data-cb-ignore-dynamic-children": "true", "async": "",
	})
	if err := ticket.Complete(Script{Source: `
		var me = document.currentScript;
		function check(cond, what) { if (!cond) throw new Error(what); }
		check(me.hasAttribute("data-cbid") && !me.hasAttribute("data-mode"), "hasAttribute");
		check(me.getAttribute("data-cbid") === "abc-123", "getAttribute: " + me.getAttribute("data-cbid"));
		check(me.getAttribute("data-mode") === null, "a missing attribute should be null");
		check(me.dataset.cbid === "abc-123" && me.dataset.cbIgnoreDynamicChildren === "true", "dataset");
		check(me.id === "Cookiebot" && me.async === true, "id/async");
		check(me.src === "https://cdn.example.net/uc.js", "src should be the absolute URL: " + me.src);
		check(me.parentNode && typeof me.parentNode.insertBefore === "function", "parentNode");
		var scripts = document.getElementsByTagName("script");
		check(scripts[scripts.length - 1] === me, "the running script should be the last script");
		setTimeout(function () {
			var later = document.getElementById("Cookiebot");
			if (later.getAttribute("data-cbid") === "abc-123") fetch("/found-again");
		}, 0);
	`}, true, nil); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	session.Seal()
	result := session.Wait()
	requireNoErrors(t, result)
	if !recordedURL(result, "https://www.example.com/found-again") {
		t.Fatalf("the tag was not found by its id after the script ran: %+v", result.URLs)
	}
}

func TestInlineScriptCurrentScriptHasNoSrc(t *testing.T) {
	session := NewPageJSSession("https://example.com/page", Options{}, nil)
	if err := session.ExecuteInline(Script{
		Attrs: map[string]string{"id": "boot", "data-config": "x"},
		Source: `
			var me = document.currentScript;
			if (me.src !== "" || me.hasAttribute("src")) throw new Error("inline script has a src");
			if (me.dataset.config !== "x" || me.id !== "boot") throw new Error("attributes missing");
		`,
	}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	requireNoErrors(t, session.Wait())
}

// document.cookie behaves like a browser's: a write sets one cookie, an
// expired write deletes it, and a read lists name=value pairs.
func TestDocumentCookieBehavesLikeAJar(t *testing.T) {
	result := runInlineScript(t, `
		function check(want) { if (document.cookie !== want) throw new Error("cookie " + JSON.stringify(document.cookie) + ", want " + JSON.stringify(want)); }
		check("");
		document.cookie = "a=1; path=/; secure";
		document.cookie = "b=2;expires=Thu, 01 Jan 2060 00:00:00 GMT";
		check("a=1; b=2");
		document.cookie = "a=1;expires=Thu, 01 Jan 1970 00:00:00 GMT";
		check("b=2");
		document.cookie = "b=3";
		check("b=3");
		document.cookie = "b=; max-age=0";
		check("");
	`)
	requireNoErrors(t, result)
}

func TestLegacyDateMethods(t *testing.T) {
	result := runInlineScript(t, `
		var d = new Date(Date.UTC(2026, 9, 23));
		if (d.toGMTString() !== d.toUTCString()) throw new Error("toGMTString");
		if (d.getYear() !== 126) throw new Error("getYear " + d.getYear());
		d.setYear(99);
		if (d.getFullYear() !== 1999) throw new Error("setYear " + d.getFullYear());
	`)
	requireNoErrors(t, result)
}

// A placeholder from getElementById has a parent, so the common
// el.parentNode.removeChild(el) does not throw.
func TestPlaceholderElementCanBeRemoved(t *testing.T) {
	result := runInlineScript(t, `
		var el = document.getElementById("not-on-the-page");
		el && el.parentNode.removeChild(el);
	`)
	requireNoErrors(t, result)
}

func TestNavigatorLanguagesFollowTheCrawlsLanguage(t *testing.T) {
	saved := NavigatorLanguages
	t.Cleanup(func() { NavigatorLanguages = saved })
	NavigatorLanguages = []string{"fr-FR", "fr"}
	result := runInlineScript(t, `
		if (navigator.language !== "fr-FR") throw new Error("language " + navigator.language);
		if (navigator.languages.join(",") !== "fr-FR,fr") throw new Error("languages " + navigator.languages.join(","));
	`)
	requireNoErrors(t, result)
}

// A script the page inserts sees the element it inserted as currentScript,
// with the attributes the page set: OneTrust's stub, injected by a site's
// code, finds its domain ID only there.
func TestInsertedScriptSeesItsElementAsCurrentScript(t *testing.T) {
	const stubURL = "https://cdn.cookielaw.org/scripttemplates/otSDKStub.js"
	session := NewPageJSSession("https://example.com/page", Options{
		MaxRecursiveScripts: 5,
		OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
			go func() {
				source := `var id = document.currentScript && document.currentScript.getAttribute("data-domain-script");
					fetch("https://cdn.cookielaw.org/consent/" + id + "/" + id + ".json");`
				if err := ticket.Complete(Script{Kind: ExternalScript, ScriptURL: scriptURL, Source: source}, true, nil); err != nil {
					t.Errorf("Complete: %v", err)
				}
			}()
			return true
		},
	}, nil)
	if err := session.ExecuteInline(Script{Source: `
		var s = document.createElement("script");
		s.src = "` + stubURL + `";
		s.setAttribute("data-domain-script", "cdf660e8");
		document.head.appendChild(s);
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	result := session.Wait()
	requireNoErrors(t, result)
	if !discovered(result, "https://cdn.cookielaw.org/consent/cdf660e8/cdf660e8.json") {
		t.Fatalf("the inserted stub did not see its data-domain-script: %v", result.URLs)
	}
}

// A script the page inserted is a tag in the document while and after it
// runs, found by id or selector even when the page set the id as a property:
// OpenCMP's stub throws unless querySelector("script#open-cmp-stub") finds it.
func TestInsertedScriptCanBeFoundBySelector(t *testing.T) {
	const stubURL = "https://cdn.opencmp.net/tcf-v2/cmp-stub-latest.js"
	session := NewPageJSSession("https://www.example.de/", Options{
		MaxRecursiveScripts: 5,
		OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
			go func() {
				source := `var e = document.querySelector("script#open-cmp-stub");
					if (e == null) throw new Error("missing the id open-cmp-stub");
					fetch("https://cdn.opencmp.net/tcf-v2/" + e.getAttribute("data-domain") + "/config.json");
					setTimeout(function () {
						if (document.getElementById("open-cmp-stub") !== e) throw new Error("not found again later");
					}, 0);`
				if err := ticket.Complete(Script{Kind: ExternalScript, ScriptURL: scriptURL, Source: source}, true, nil); err != nil {
					t.Errorf("Complete: %v", err)
				}
			}()
			return true
		},
	}, nil)
	if err := session.ExecuteInline(Script{Source: `
		var s = document.createElement("script");
		s.id = "open-cmp-stub";
		s.setAttribute("data-domain", "example.de");
		s.src = "` + stubURL + `";
		document.head.appendChild(s);
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	result := session.Wait()
	requireNoErrors(t, result)
	if !discovered(result, "https://cdn.opencmp.net/tcf-v2/example.de/config.json") {
		t.Fatalf("the inserted stub did not find its tag: %v", result.URLs)
	}
}

func TestScriptSelectorByID(t *testing.T) {
	match, ok := parseScriptSelector("script#open-cmp-stub")
	if !ok || !match(map[string]string{"id": "open-cmp-stub"}) || match(map[string]string{"id": "other"}) {
		t.Fatalf("script#id: ok=%v", ok)
	}
	if _, ok := parseScriptSelector("script#a .b"); ok {
		t.Fatalf("a compound selector is not a script selector")
	}
}

// Scripts injected from a load listener, and from a timer one of those
// queues, run too: sites load consent tools and tag managers from onload.
func TestScriptsInjectedDuringTheDrainRun(t *testing.T) {
	sources := map[string]string{
		"https://example.com/onload.js": `fetch("/from-onload");
			setTimeout(function () {
				var s = document.createElement("script");
				s.src = "https://example.com/from-timer.js";
				document.head.appendChild(s);
			}, 0);`,
		"https://example.com/from-timer.js": `fetch("/from-timer");`,
	}
	session := NewPageJSSession("https://example.com/page", Options{
		MaxRecursiveScripts: 5,
		OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
			go func() {
				if err := ticket.Complete(Script{Kind: ExternalScript, ScriptURL: scriptURL, Source: sources[scriptURL]}, true, nil); err != nil {
					t.Errorf("Complete %s: %v", scriptURL, err)
				}
			}()
			return true
		},
	}, nil)
	if err := session.ExecuteInline(Script{Source: `
		window.addEventListener("load", function () {
			var s = document.createElement("script");
			s.src = "https://example.com/onload.js";
			document.head.appendChild(s);
		});
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	done := make(chan Result, 1)
	go func() { done <- session.Wait() }()
	select {
	case result := <-done:
		requireNoErrors(t, result)
		for _, u := range []string{"https://example.com/from-onload", "https://example.com/from-timer"} {
			if !discovered(result, u) {
				t.Errorf("%s: the script injected during the drain did not run: %v", u, result.URLs)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("session never finished")
	}
}

// An id names at most one element, so querySelectorAll('#x') and the
// attribute form [id="x"] answer with getElementById's element, which scripts
// then index with [0].
func TestIDSelectorsFindTheSameElementAsGetElementById(t *testing.T) {
	result := runInlineScript(t, `
		var footer = document.querySelectorAll('[id="menu-footer-contacts"]')[0];
		footer.appendChild(document.createElement("li"));
		if (footer !== document.getElementById("menu-footer-contacts")) throw new Error("not getElementById's element");
		if (document.querySelector("[id='menu-footer-contacts']") !== footer) throw new Error("querySelector disagrees");
		if (document.querySelectorAll("#menu-footer-contacts").length !== 1) throw new Error("#id list");
		if (document.querySelectorAll('[data-role="x"]').length !== 0) throw new Error("other attribute selectors stay empty");
	`)
	requireNoErrors(t, result)
}

func TestAudioConstructor(t *testing.T) {
	result := runInlineScript(t, `
		var a = new Audio("/sounds/ping.mp3");
		if (a.tagName !== "AUDIO") throw new Error("tagName " + a.tagName);
		if (typeof a.play !== "function") throw new Error("no play()");
		var b = new Audio();
	`)
	requireNoErrors(t, result)
	if !discovered(result, "https://example.com/sounds/ping.mp3") {
		t.Fatalf("new Audio(url) did not record its src: %v", result.URLs)
	}
}

func TestOptionConstructor(t *testing.T) {
	result := runInlineScript(t, `
		var select = document.createElement("select");
		var o = new Option("Label", "v", false, true);
		if (o.tagName !== "OPTION") throw new Error("tagName " + o.tagName);
		if (o.text !== "Label" || o.value !== "v") throw new Error("text/value " + o.text + "/" + o.value);
		if (o.selected !== true || o.defaultSelected !== false) throw new Error("selected flags");
		if (new Option("Only").value !== "Only") throw new Error("value defaults to text");
		select.appendChild(o);
	`)
	requireNoErrors(t, result)
}

// webpack's chunk loader: inject the chunk, arm a 120 s timeout, and clear it
// from the script's load event. The chunk loads in the drain after the one
// that injected it, so the timeout must neither fire first nor fire at all
// once cleared.
func TestLoaderTimeoutWaitsForTheInjectedScriptAndCanBeCleared(t *testing.T) {
	sources := map[string]string{
		"https://example.com/chunk.js": `window.chunkRan = true; fetch("/from-chunk");`,
	}
	session := NewPageJSSession("https://example.com/page", Options{
		MaxRecursiveScripts: 5,
		OnDynamicScript: func(scriptURL string, ticket *ExternalScriptTicket) bool {
			go func() {
				if err := ticket.Complete(Script{Kind: ExternalScript, ScriptURL: scriptURL, Source: sources[scriptURL]}, true, nil); err != nil {
					t.Errorf("Complete %s: %v", scriptURL, err)
				}
			}()
			return true
		},
	}, nil)
	if err := session.ExecuteInline(Script{Source: `
		window.addEventListener("load", function () {
			var s = document.createElement("script");
			s.src = "https://example.com/chunk.js";
			var timeout = setTimeout(function () {
				throw new Error("ChunkLoadError: timed out, chunkRan=" + !!window.chunkRan);
			}, 120000);
			s.onload = function () { clearTimeout(timeout); fetch("/chunk-loaded"); };
			document.head.appendChild(s);
			var cancelled = setTimeout(function () { throw new Error("cleared short timer ran"); }, 0);
			clearTimeout(cancelled);
			setTimeout(function () { fetch("/late-timer"); }, 30000);
		});
	`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	session.Seal()
	done := make(chan Result, 1)
	go func() { done <- session.Wait() }()
	select {
	case result := <-done:
		requireNoErrors(t, result)
		for _, u := range []string{"https://example.com/from-chunk", "https://example.com/chunk-loaded", "https://example.com/late-timer"} {
			if !discovered(result, u) {
				t.Errorf("%s not discovered: %v", u, result.URLs)
			}
		}
	case <-time.After(10 * time.Second):
		t.Fatal("session never finished")
	}
}
