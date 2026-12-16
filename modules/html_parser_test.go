package modules

import (
	"leapfrog/modules/jsengine"
	"strings"
	"testing"
)

func findCandidate(candidates []FetchCandidate, url string) *FetchCandidate {
	for i := range candidates {
		if candidates[i].URL == url {
			return &candidates[i]
		}
	}
	return nil
}

func TestFeedAlternateLinkIsCrawledNotSkipped(t *testing.T) {
	html := `<html><head>
		<link rel="alternate" type="application/rss+xml" href="/feed.xml">
	</head><body></body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	c := findCandidate(candidates, "https://example.com/feed.xml")
	if c == nil {
		t.Fatalf("expected a candidate for the feed link, got %+v", candidates)
	}
	if c.Kind != CandidateLink {
		t.Fatalf("expected feed link to be classified as CandidateLink, got %s", c.Kind)
	}
	if decision, reason := DecideFetch(*c, GoalSet{}); decision != DecisionCrawlPage {
		t.Fatalf("expected feed link to be crawled as a page, got decision %s (%s)",
			decision, reason)
	}
}

func TestFeedAlternateLinkRequiresFeedType(t *testing.T) {
	html := `<html><head>
		<link rel="alternate" type="text/plain" href="/not-a-feed.txt">
	</head><body></body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	c := findCandidate(candidates, "https://example.com/not-a-feed.txt")
	if c == nil {
		t.Fatalf("expected a candidate for the link, got %+v", candidates)
	}
	if c.Kind != CandidateOther {
		t.Fatalf("expected a non-feed alternate link to stay CandidateOther, got %s", c.Kind)
	}
}

func TestStylesheetLinkStillClassifiedCorrectly(t *testing.T) {
	html := `<html><head>
		<link rel="stylesheet" href="/styles.css">
	</head><body></body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	c := findCandidate(candidates, "https://example.com/styles.css")
	if c == nil {
		t.Fatalf("expected a candidate for the stylesheet, got %+v", candidates)
	}
	if c.Kind != CandidateStylesheet {
		t.Fatalf("expected stylesheet link to stay CandidateStylesheet, got %s", c.Kind)
	}
}

func findScript(scripts []jsengine.Script, urlOrSourceSubstr string) *jsengine.Script {
	for i := range scripts {
		if scripts[i].ScriptURL == urlOrSourceSubstr {
			return &scripts[i]
		}
		if scripts[i].Source != "" && scripts[i].Source == urlOrSourceSubstr {
			return &scripts[i]
		}
	}
	return nil
}

func TestExtractScriptsFromHTMLCapturesDeferAttribute(t *testing.T) {
	html := `<html><head>
		<script src="/plain.js"></script>
		<script defer src="/deferred.js"></script>
		<script defer="defer" src="/deferred-explicit-value.js"></script>
		<script defer>notDeferredBecauseInline();</script>
	</head><body></body></html>`

	scripts := ExtractScriptsFromHTML("https://example.com/", html)

	plain := findScript(scripts, "https://example.com/plain.js")
	if plain == nil {
		t.Fatalf("expected a script for plain.js, got %+v", scripts)
	}
	if plain.Defer {
		t.Fatalf("expected plain.js to have Defer=false, got true")
	}

	deferred := findScript(scripts, "https://example.com/deferred.js")
	if deferred == nil {
		t.Fatalf("expected a script for deferred.js, got %+v", scripts)
	}
	if !deferred.Defer {
		t.Fatalf("expected deferred.js (bare `defer` attribute) to have Defer=true, got false")
	}

	deferredExplicit := findScript(scripts, "https://example.com/deferred-explicit-value.js")
	if deferredExplicit == nil {
		t.Fatalf("expected a script for deferred-explicit-value.js, got %+v", scripts)
	}
	if !deferredExplicit.Defer {
		t.Fatalf(`expected deferred-explicit-value.js (defer="defer") to have Defer=true, got false`)
	}

	inline := findScript(scripts, "notDeferredBecauseInline();")
	if inline == nil {
		t.Fatalf("expected an inline script, got %+v", scripts)
	}
	if inline.Kind != jsengine.InlineScript {
		t.Fatalf("expected the inline script to be classified InlineScript, got %s", inline.Kind)
	}
	// Recorded even though defer has no effect on an inline script;
	// orderScriptsForExecution ignores it there.
	if !inline.Defer {
		t.Fatalf("expected the inline script's raw Defer attribute to still be recorded as true")
	}
}

func TestLazyImageDataSrcIsFetchedNotThePlaceholder(t *testing.T) {
	html := `<html><body>
		<img class="lazyload" src="data:image/gif;base64,R0lGODlhAQABAAAAACw="
		     data-src="/img/hero.jpg" width="640" height="360">
	</body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	c := findCandidate(candidates, "https://example.com/img/hero.jpg")
	if c == nil {
		t.Fatalf("expected a candidate for data-src, got %+v", candidates)
	}
	if c.Kind != CandidateImage || c.Source != "img[data-src]" {
		t.Fatalf("expected an image candidate from img[data-src], got kind=%s source=%s", c.Kind, c.Source)
	}
	if !c.Lazy {
		t.Fatalf("expected a data-src candidate to be marked lazy")
	}
	if c.WidthAttr != 640 || c.HeightAttr != 360 {
		t.Fatalf("expected the element's declared size to carry over, got %dx%d", c.WidthAttr, c.HeightAttr)
	}
	for _, cand := range candidates {
		if cand.Kind == CandidateImage && cand.URL != "https://example.com/img/hero.jpg" {
			t.Fatalf("expected only the real image URL, also got %s (%s)", cand.URL, cand.Source)
		}
	}
}

func TestLazyImageDataSrcsetTakesFirstCandidate(t *testing.T) {
	html := `<html><body>
		<img data-srcset="/img/a-320.jpg 320w, /img/a-640.jpg 640w" data-original="/img/a-orig.jpg">
	</body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	if c := findCandidate(candidates, "https://example.com/img/a-320.jpg"); c == nil || c.Source != "img[data-srcset]" {
		t.Fatalf("expected the first data-srcset candidate from img[data-srcset], got %+v", candidates)
	}
	// As for srcset, the other candidates are not fetched, bar the one Chrome
	// would pick once the library copies the attribute into srcset.
	if c := findCandidate(candidates, "https://example.com/img/a-640.jpg"); c == nil || c.Source != "img[srcset] chrome pick" {
		t.Fatalf("expected Chrome's pick of the data-srcset, got %+v", c)
	}
	if c := findCandidate(candidates, "https://example.com/img/a-orig.jpg"); c == nil || c.Source != "img[data-original]" {
		t.Fatalf("expected a candidate from img[data-original], got %+v", candidates)
	}
}

func TestInlineSVGUseAndImageReferences(t *testing.T) {
	html := `<html><body>
		<svg class="burger_menu"><use xlink:href="/assets/icons/burger.svg#burger"></use></svg>
		<svg><use href="https://cdn.example.com/sprite.svg#close"/></svg>
		<svg><use href="#defined-on-this-page"/></svg>
		<svg><image href="/img/badge.png" width="10" height="10"/></svg>
	</body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	for url, source := range map[string]string{
		"https://example.com/assets/icons/burger.svg": "svg use[href]",
		"https://cdn.example.com/sprite.svg":          "svg use[href]",
		"https://example.com/img/badge.png":           "svg image[href]",
	} {
		if c := findCandidate(candidates, url); c == nil || c.Source != source || c.Kind != CandidateImage {
			t.Errorf("expected an image candidate %s from %s, got %+v", url, source, c)
		}
	}
	if c := findCandidate(candidates, "https://example.com/"); c != nil {
		t.Errorf("a same-page <use href=\"#id\"> must not become a candidate, got %+v", c)
	}
}

func TestLazyPictureSourceDataSrcset(t *testing.T) {
	html := `<html><body>
		<picture>
			<source type="image/webp" data-srcset="/img/b.webp">
			<img data-src="/img/b.jpg">
		</picture>
		<video><source data-src="/v/clip.mp4"></video>
	</body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	if c := findCandidate(candidates, "https://example.com/img/b.webp"); c == nil || c.Source != "source[data-srcset]" || c.Kind != CandidateImage {
		t.Fatalf("expected an image candidate from source[data-srcset], got %+v", candidates)
	}
	if c := findCandidate(candidates, "https://example.com/v/clip.mp4"); c != nil && c.Kind == CandidateImage {
		t.Fatalf("a <video> source's data-src must not be treated as an image, got %+v", c)
	}
}

func TestFirstSrcsetURLKeepsCommasInsideTheURL(t *testing.T) {
	cases := map[string]string{
		"/img/a.jpg 1x, /img/b.jpg 2x":                             "/img/a.jpg",
		"/img/a.jpg 1x,/img/b.jpg 2x":                              "/img/a.jpg",
		"https://cdn.example/i.jpg?im=Resize,width=480 480w, x 2x": "https://cdn.example/i.jpg?im=Resize,width=480",
		"/img/a.jpg, /img/b.jpg 2x":                                "/img/a.jpg",
		"  ,, /img/a.jpg":                                          "/img/a.jpg",
		"":                                                         "",
	}
	for in, want := range cases {
		if got := firstSrcsetURL(in); got != want {
			t.Errorf("firstSrcsetURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestSrcsetCandidateWithCommaInURLIsNotTruncated(t *testing.T) {
	html := `<html><body>
		<img srcset="https://img.example/p.jpg?im=RegionOfInterestCrop=(48,96),regionOfInterest=(1,2) 480w, https://img.example/q.jpg 960w">
	</body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	for _, c := range candidates {
		if c.Source == "img[srcset]" && c.URL == "https://img.example/p.jpg?im=RegionOfInterestCrop=(48" {
			t.Fatalf("srcset URL was truncated at a comma: %s", c.URL)
		}
	}
	found := false
	for _, c := range candidates {
		if c.Source == "img[srcset]" && strings.HasPrefix(c.URL, "https://img.example/p.jpg?im=RegionOfInterestCrop=") &&
			strings.Contains(c.URL, "regionOfInterest") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected the full first srcset URL, got %+v", candidates)
	}
}

// A page's own CSS is parsed for URLs: a <style> block's @imports as
// stylesheets, in their place in the document, and the url() references of
// <style> blocks and style attributes after the page's other candidates.
func TestInlineCSSReferencesAreCandidates(t *testing.T) {
	html := `<html><head>
		<style>
			@import "https://cdn.example.com/base.css?rr=1";
			@font-face { font-family: x; src: url(/fonts/a.woff2) format("woff2"); }
			.logo { background: url('data:image/png;base64,AAAA') }
			.grad { fill: url(#g) }
		</style>
		<link rel="stylesheet" href="/site.css">
	</head><body>
		<div style="background-image:url(//img.example.net/hero.jpg)"></div>
		<img src="/photo.jpg">
	</body></html>`

	candidates := ParseHTMLForCandidates("https://example.com/", html)

	at := map[string]int{}
	for i, c := range candidates {
		at[c.URL] = i
		if strings.HasPrefix(c.URL, "data:") || strings.Contains(c.URL, "#") || c.URL == "https://example.com/" {
			t.Errorf("unexpected candidate from an inline reference: %+v", c)
		}
	}
	for url, want := range map[string]struct {
		kind   CandidateKind
		source string
	}{
		"https://cdn.example.com/base.css?rr=1": {CandidateStylesheet, "style:@import"},
		"https://example.com/fonts/a.woff2":     {CandidateFont, "style:url"},
		"https://img.example.net/hero.jpg":      {CandidateImage, "[style]:url"},
	} {
		c := findCandidate(candidates, url)
		if c == nil {
			t.Fatalf("no candidate for %s in %+v", url, candidates)
		}
		if c.Kind != want.kind || c.Source != want.source {
			t.Errorf("%s: kind=%s source=%s, want %s %s", url, c.Kind, c.Source, want.kind, want.source)
		}
	}

	if at["https://cdn.example.com/base.css?rr=1"] > at["https://example.com/site.css"] {
		t.Errorf("the @import lost its place ahead of the <link> after it: %+v", candidates)
	}
	for _, ref := range []string{"https://example.com/fonts/a.woff2", "https://img.example.net/hero.jpg"} {
		if at[ref] < at["https://example.com/photo.jpg"] {
			t.Errorf("%s came before the page's <img>, so it could take one of the page's first-lane slots", ref)
		}
	}
}

// An @import names a stylesheet whatever its URL looks like.
func TestCSSImportIsAStylesheetWhateverItsURL(t *testing.T) {
	css := `@import url("https://fonts.googleapis.com/css2?family=Inter:wght@400;700&display=swap");
		.x { background: url(/bg) }`

	got := ExtractCSSCandidates("https://example.com/site.css", "https://example.com/", css)

	c := findCandidate(got, "https://fonts.googleapis.com/css2?family=Inter:wght@400;700&display=swap")
	if c == nil {
		t.Fatalf("no candidate for the import in %+v", got)
	}
	if c.Kind != CandidateStylesheet {
		t.Fatalf("an extensionless @import came out %s", c.Kind)
	}
	if bg := findCandidate(got, "https://example.com/bg"); bg == nil || bg.Kind != CandidateImage {
		t.Fatalf("an extensionless url() outside @font-face should be an image: %+v", bg)
	}
}

// A script keeps its tag's attributes, for document.currentScript.
func TestScriptsKeepTheirTagAttributes(t *testing.T) {
	html := `<html><head>
		<script id="Cookiebot" src="https://consent.example.com/uc.js" data-cbid="abc-123" type="text/javascript"></script>
		<script data-config="x">var a = 1;</script>
	</head></html>`

	scripts := ExtractScriptsFromHTML("https://example.com/", html)
	if len(scripts) != 2 {
		t.Fatalf("expected 2 scripts, got %+v", scripts)
	}
	if got := scripts[0].Attrs; got["data-cbid"] != "abc-123" || got["id"] != "Cookiebot" || got["src"] != "https://consent.example.com/uc.js" {
		t.Errorf("external script attributes: %v", got)
	}
	if got := scripts[1].Attrs; got["data-config"] != "x" {
		t.Errorf("inline script attributes: %v", got)
	}
}

// A data- attribute holding an image URL is a lazy image candidate, whatever
// its name; one holding anything else is not.
func TestDataAttributeImagesAreCandidates(t *testing.T) {
	page := `<html><body>
		<img src="/placeholder.gif" data-srcm="/m/photo.jpg" data-desktop="https://cdn.example.com/d.webp?w=1200">
		<div class="hero" data-src="/hero.png" data-bg="url('/bg.avif')"></div>
		<picture><source data-mobile="/s.jpg 1x, /s2.jpg 2x"></picture>
		<div data-href="/next-page" data-props='{"img":"/z.jpg"}' data-id="42" data-label="photo.jpg is here"></div>
		<script data-src="/not-an-image.jpg"></script>
	</body></html>`
	got := ParseHTMLForCandidates("https://example.com/", page)
	for _, want := range []string{
		"https://example.com/m/photo.jpg", "https://cdn.example.com/d.webp?w=1200",
		"https://example.com/hero.png", "https://example.com/bg.avif", "https://example.com/s.jpg",
	} {
		c := findCandidate(got, want)
		if c == nil || c.Kind != CandidateImage || !c.Lazy {
			t.Errorf("%s: want a lazy image candidate, got %+v", want, c)
		}
	}
	for _, unwanted := range []string{
		"https://example.com/next-page", "https://example.com/z.jpg", "https://example.com/s2.jpg",
		"https://example.com/not-an-image.jpg", "https://example.com/photo.jpg",
	} {
		if c := findCandidate(got, unwanted); c != nil && strings.Contains(c.Source, "data-") {
			t.Errorf("%s should not come from a data- attribute: %+v", unwanted, c)
		}
	}
}

func TestIconsAndResponsivePreloadsAreImages(t *testing.T) {
	page := `<html><head>
		<link rel="icon" href="/favicon.ico">
		<link rel="apple-touch-icon" href="/apple-touch-icon.png">
		<link rel="preload" as="image" imagesrcset="/hero-480.jpg 480w, /hero-960.jpg 960w" imagesizes="100vw">
	</head></html>`
	got := ParseHTMLForCandidates("https://example.com/", page)
	for _, want := range []string{"https://example.com/favicon.ico", "https://example.com/apple-touch-icon.png", "https://example.com/hero-480.jpg"} {
		if c := findCandidate(got, want); c == nil || c.Kind != CandidateImage {
			t.Errorf("%s: want an image candidate, got %+v", want, c)
		}
	}
}

// What a page hydrates its modules from, when no <script src> names it: an
// Astro island's component and renderer, an inline module's imports, and an
// import map's targets.
func TestModuleURLsOutsideScriptSrcAreCandidates(t *testing.T) {
	page := `<html><head>
		<script type="importmap">{"imports": {"react": "https://esm.sh/react@18", "lib/": "/lib/"},
			"scopes": {"/admin/": {"chart": "/vendor/chart.js"}}}</script>
		<script type="module">import {start} from "./app/main.js"; import "/polyfills.js"; start();</script>
	</head><body>
		<astro-island component-url="/_astro/Counter.abc123.js" renderer-url="/_astro/client.def456.js"></astro-island>
	</body></html>`
	got := ParseHTMLForCandidates("https://example.com/news/", page)
	for _, want := range []string{
		"https://esm.sh/react@18", "https://example.com/vendor/chart.js",
		"https://example.com/news/app/main.js", "https://example.com/polyfills.js",
		"https://example.com/_astro/Counter.abc123.js", "https://example.com/_astro/client.def456.js",
	} {
		if c := findCandidate(got, want); c == nil || c.Kind != CandidateScript {
			t.Errorf("%s: want a script candidate, got %+v", want, c)
		}
	}
	if c := findCandidate(got, "https://example.com/lib/"); c != nil {
		t.Errorf("an import map's prefix mapping is not one module: %+v", c)
	}
}

// A CSS url() with no telling extension is a font inside @font-face and an
// image elsewhere; url(#id) points into the document and is no fetch.
func TestExtensionlessCSSURLsTakeTheirKindFromWhereTheyAre(t *testing.T) {
	css := `@font-face { font-family: X; src: url(https://fonts.gstatic.com/l/font?kit=abc&skey=1) format("woff2"); }
		.hero { background-image: url("https://img.example.com/render?id=7"); }
		.clip { clip-path: url(#round); }
		.logo { background: url(/logo.svg); }`
	got := ExtractCSSCandidates("https://example.com/site.css", "https://example.com/", css)
	for url, want := range map[string]CandidateKind{
		"https://fonts.gstatic.com/l/font?kit=abc&skey=1": CandidateFont,
		"https://img.example.com/render?id=7":             CandidateImage,
		"https://example.com/logo.svg":                    CandidateImage,
	} {
		if c := findCandidate(got, url); c == nil || c.Kind != want {
			t.Errorf("%s: want %s, got %+v", url, want, c)
		}
	}
	for _, c := range got {
		if strings.Contains(c.URL, "round") || c.URL == "https://example.com/site.css" {
			t.Errorf("url(#round) became a candidate: %+v", c)
		}
	}
}
