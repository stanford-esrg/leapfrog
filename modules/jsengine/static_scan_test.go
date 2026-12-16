package jsengine

import (
	"sort"
	"strconv"
	"strings"
	"testing"
)

func chunkURLSet(source, scriptURL string) map[string]bool {
	got := map[string]bool{}
	for _, u := range findWebpackChunks(source).urls(scriptURL) {
		got[u] = true
	}
	return got
}

func requireURLs(t *testing.T, got map[string]bool, want ...string) {
	t.Helper()
	for _, u := range want {
		if !got[u] {
			keys := make([]string, 0, len(got))
			for k := range got {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			t.Fatalf("missing %s; got %v", u, keys)
		}
	}
}

// A runtime that inlines each chunk's name in an if-chain, with a literal
// public path and a CSS filename function.
func TestWebpackChunksFromInlinedNamesAndCSSMap(t *testing.T) {
	source := `(()=>{var i={};i.u=e=>{if(78180===e)return"ui-9e2ef754.mjs";if(91601===e)return"91601-efb3d71e.mjs";return""+e+"-"+{17380:"f635e3b1",62813:"302ac040"}[e]+".mjs"},
		i.miniCssF=e=>""+(({10185:"Header"})[e]||e)+"-"+{10185:"34926aef",555:"aa11"}[e]+".css",
		i.p="https://static.example.net/webapp/";var t=new Error("Loading chunk "+e+" failed.");t.name="ChunkLoadError"})();`
	got := chunkURLSet(source, "https://static.example.net/webapp/runtime-92b9.mjs")
	requireURLs(t, got,
		"https://static.example.net/webapp/ui-9e2ef754.mjs",
		"https://static.example.net/webapp/91601-efb3d71e.mjs",
		"https://static.example.net/webapp/17380-f635e3b1.mjs",
		"https://static.example.net/webapp/62813-302ac040.mjs",
		"https://static.example.net/webapp/Header-34926aef.css",
		"https://static.example.net/webapp/555-aa11.css",
	)
	for u := range got {
		if strings.Contains(u, "undefined") {
			t.Errorf("an id the function does not know must be dropped: %s", u)
		}
	}
}

// A bundle with its runtime inside, chunk names only in a lazy context map
// and require.e calls, and no literal public path (the shape of Didomi's
// SDK, whose consent UI is a chunk per language).
func TestWebpackChunksFromContextMapWithAutoPublicPath(t *testing.T) {
	source := `!function(){var i={};i.u=function(e){return e+".5515abcd.js"};
		var r={"./fr/web/":[68849,"ui-web-fr-web"],"./en-GB/web/":[44159,"ui-web-en-GB-web"]};
		function load(n){return i.e("consent-string").then(function(){return Promise.all([i.e(4521)])})}
		var t=new Error("Loading chunk x");t.name="ChunkLoadError";
		var cfg={sizes:[16,32,64]}}();`
	got := chunkURLSet(source, "https://sdk.privacy-center.org/sdk/5515abcd/modern/sdk.5515abcd.js?x=1")
	requireURLs(t, got,
		"https://sdk.privacy-center.org/sdk/5515abcd/modern/ui-web-fr-web.5515abcd.js",
		"https://sdk.privacy-center.org/sdk/5515abcd/modern/ui-web-en-GB-web.5515abcd.js",
		"https://sdk.privacy-center.org/sdk/5515abcd/modern/consent-string.5515abcd.js",
		"https://sdk.privacy-center.org/sdk/5515abcd/modern/4521.5515abcd.js",
	)
	if got["https://sdk.privacy-center.org/sdk/5515abcd/modern/32.5515abcd.js"] {
		t.Errorf("an array that is not a context map must not supply chunk ids")
	}
}

// A relative public path is left relative, for the recorder to resolve
// against the page (the shape of Next.js's).
func TestWebpackChunksWithRelativePublicPath(t *testing.T) {
	source := `r.u=function(e){return"static/chunks/"+(({7:"framework"})[e]||e)+"."+({7:"aa11",12:"bb22"})[e]+".js"},r.p="/_next/";
		throw Object.assign(new Error("Loading chunk 7 failed."),{name:"ChunkLoadError"});`
	got := chunkURLSet(source, "https://cdn.example.com/_next/static/chunks/webpack-1.js")
	requireURLs(t, got, "/_next/static/chunks/framework.aa11.js", "/_next/static/chunks/12.bb22.js")
}

func TestWebpackChunksNeedARuntimeAndASelfContainedFunction(t *testing.T) {
	if got := chunkURLSet(`x.u=function(e){return e+".js"};x.e(12);`, "https://example.com/a.js"); len(got) != 0 {
		t.Errorf("without a chunk-loading runtime nothing is a chunk: %v", got)
	}
	closure := `var m={1:"a"};i.u=function(e){return m[e]+".js"};i.e(1);var t="ChunkLoadError";`
	if got := chunkURLSet(closure, "https://example.com/a.js"); len(got) != 0 {
		t.Errorf("a function reading the runtime's state cannot be evaluated alone: %v", got)
	}
}

func TestScanExpressionEndSkipsStringsAndComments(t *testing.T) {
	src := `function(e){/* a, b */ return "x,y;" + '}' + e // c, d
	},next=1`
	end := scanExpressionEnd(src, 0, 1<<10)
	if end < 0 || src[end:] != ",next=1" {
		t.Fatalf("expression ended at %d: %q", end, src[max(end, 0):])
	}
}

// A script that ran to completion still has its text scanned: a webpack
// chunk only registers module factories, which run once the app renders.
func TestScriptThatRanIsStillScanned(t *testing.T) {
	result := runPageWithScript(t, nil, "https://www.example.com/", "https://static.example.net/webapp/17466-9c79.mjs", `
		(self.webpackChunk = self.webpackChunk || []).push([[17466], {
			9001: function (e, t, n) {
				var tI = {"474x": "https://images.example.net/474x/8c/32/33/8c32334f.jpg"};
			}
		}]);`)
	requireNoErrors(t, result)
	var api string
	for _, u := range result.URLs {
		if u.URL == "https://images.example.net/474x/8c/32/33/8c32334f.jpg" {
			api = u.API
		}
	}
	if api != "static-scan" {
		t.Fatalf("image named in an unrun module factory: api %q, urls %v", api, result.URLs)
	}
}

// Scanned URLs have their own budget: a runtime naming more chunks than the
// page's URL cap leaves room for what scripts do.
func TestScannedURLsDoNotCrowdOutWhatScriptsDo(t *testing.T) {
	var chain strings.Builder
	chain.WriteString(`var i={};i.u=e=>"c"+e+"."+{`)
	for id := 0; id < 1100; id++ {
		chain.WriteString(strconv.Itoa(id) + `:"h",`)
	}
	// The fetch runs in the drain, after the runtime's text is scanned.
	chain.WriteString(`}[e]+".js";i.p="/static/";var t="ChunkLoadError";
		setTimeout(function () { fetch("/api/after-chunks"); }, 0);`)
	result := runPageWithScript(t, nil, "https://example.com/", "https://example.com/runtime.js", chain.String())
	requireNoErrors(t, result)
	chunks, sawFetch := 0, false
	for _, u := range result.URLs {
		if u.API == "webpack-chunk" {
			chunks++
		}
		if u.URL == "https://example.com/api/after-chunks" {
			sawFetch = true
		}
	}
	if chunks != 1100 || !sawFetch {
		t.Fatalf("chunks=%d (want 1100), fetch recorded=%v", chunks, sawFetch)
	}
}

// A literal public path without a trailing slash is replaced at runtime (as
// contentpass.net's runtime does), so chunks load from the script's directory.
func TestWebpackPublicPathWithoutTrailingSlashFallsBackToTheScriptDirectory(t *testing.T) {
	source := `var i={};i.u=e=>"chunks/cp-chunk-"+{9:"cmp-usercentrics-sdk"}[e]+".97f7.js";i.p="https://static.contentpass.net";var t="ChunkLoadError";`
	got := chunkURLSet(source, "https://cpass.example.com/cp-runtime.js")
	requireURLs(t, got, "https://cpass.example.com/chunks/cp-chunk-cmp-usercentrics-sdk.97f7.js")
	for u := range got {
		if strings.Contains(u, "contentpass.netchunks") {
			t.Errorf("concatenated a slashless public path: %s", u)
		}
	}
}

// The request headers a script sets go with its real fetch: OneTrust's
// geolocation API answers JSONP unless asked for application/json, and its
// stub stops on the parse error.
func TestScriptRequestHeadersReachTheRealFetch(t *testing.T) {
	seen := map[string]map[string]string{}
	fetch := func(u string, headers map[string]string) (RealFetchResult, bool) {
		seen[u] = headers
		return RealFetchResult{StatusCode: 200, ContentType: "application/json", Body: []byte(`{"ok":true}`)}, true
	}
	result := runInlineScriptWith(t, Options{FetchResource: fetch}, `
		var x = new XMLHttpRequest();
		x.open("GET", "/geo/location");
		x.setRequestHeader("Accept", "application/json");
		x.onload = function () { JSON.parse(this.responseText); };
		x.send();
		fetch("/plain", {headers: {"X-Api-Key": "k"}});
		fetch("/headers", {headers: new Headers({"Accept": "application/json"})});
		fetch(new Request("/request", {headers: [["x-requested-with", "XMLHttpRequest"]]}));
	`)
	requireNoErrors(t, result)
	for u, want := range map[string][2]string{
		"https://example.com/geo/location": {"accept", "application/json"},
		"https://example.com/plain":        {"x-api-key", "k"},
		"https://example.com/headers":      {"accept", "application/json"},
		"https://example.com/request":      {"x-requested-with", "XMLHttpRequest"},
	} {
		if got := seen[u][want[0]]; got != want[1] {
			t.Errorf("%s: %s = %q, want %q (headers %v)", u, want[0], got, want[1], seen[u])
		}
	}
}

// An ES module that reaches the classic-script path is not run and not an
// error; its text is still scanned. Also checks what looksLikeESModule counts
// as module syntax.
func TestModuleScriptIsScannedNotReportedAsAnError(t *testing.T) {
	result := runPageWithScript(t, nil, "https://www.example.com/", "https://static.example.net/sdk.js",
		`import{a as b}from"./dep.js";const u="https://static.example.net/img/logo.png";export{b as A};`)
	requireNoErrors(t, result)
	if !discovered(result, "https://static.example.net/img/logo.png") {
		t.Fatalf("module text not scanned: %v", result.URLs)
	}
	// Recorded as executed, the module would be dropped by post-parse
	// filtering as a script that did nothing.
	for _, n := range result.Necessity {
		if n.ScriptURL == "https://static.example.net/sdk.js" && n.Executed {
			t.Fatalf("a module goja cannot run was recorded as executed: %+v", n)
		}
	}
	for src, want := range map[string]bool{
		`export{Rv as A,Ag as B}`:           true,
		`import x from "./a.js"`:            true,
		`if (import.meta.url) {}`:           true,
		`import("./lazy.js").then(f)`:       false,
		`var important = 1; exports.x = 2;`: false,
	} {
		if got := looksLikeESModule(src); got != want {
			t.Errorf("%q: %v, want %v", src, got, want)
		}
	}
}

// A cross-origin loader's root-relative path in its own directory is also
// resolved on the loader's host (Transcend's airgap.js naming its ui.js); one
// outside that directory, or in a same-origin script, only on the page.
func TestRootRelativePathInTheScriptsDirectoryResolvesOnTheScriptsHost(t *testing.T) {
	result := runPageWithScript(t, nil, "https://www.example.com/", "https://transcend-cdn.com/cm/8dec/airgap.js", `
		var cfg = {ui: "/cm/8dec/ui.js", logo: "/images/logo.png"};`)
	requireNoErrors(t, result)
	got := map[string]bool{}
	for _, u := range result.URLs {
		got[u.URL] = true
	}
	requireURLs(t, got,
		"https://transcend-cdn.com/cm/8dec/ui.js",
		"https://www.example.com/cm/8dec/ui.js",
		"https://www.example.com/images/logo.png")
	if got["https://transcend-cdn.com/images/logo.png"] {
		t.Fatalf("path outside the script's directory resolved on its host: %v", result.URLs)
	}
}

func TestOnScriptHost(t *testing.T) {
	for _, c := range []struct{ script, page, raw, want string }{
		{"https://cdn.example/cm/1/a.js", "https://site.example/", "/cm/1/ui.js", "https://cdn.example/cm/1/ui.js"},
		{"https://cdn.example/cm/1/a.js", "https://site.example/", "/img/x.png", ""},
		{"https://site.example/cm/1/a.js", "https://site.example/", "/cm/1/ui.js", ""},
		{"https://cdn.example/a.js", "https://site.example/", "/a/ui.js", ""},
		{"https://cdn.example/cm/1/a.js", "https://site.example/", "//cdn.example/cm/1/ui.js", ""},
		{"", "https://site.example/", "/cm/1/ui.js", ""},
	} {
		if got := onScriptHost(c.script, c.page, c.raw); got != c.want {
			t.Errorf("onScriptHost(%q, %q, %q) = %q, want %q", c.script, c.page, c.raw, got, c.want)
		}
	}
}
