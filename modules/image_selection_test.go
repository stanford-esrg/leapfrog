package modules

import (
	"math"
	"reflect"
	"testing"
)

func TestParseSrcsetFollowsTheSpec(t *testing.T) {
	got := parseSrcset(" a.jpg 1x,b.jpg 2x , https://cdn.example/c.jpg?im=Resize,width=480 480w,d.jpg, e.jpg 3q, f.jpg 100w 50h, g.jpg 50h")
	want := []srcsetCandidate{
		{URL: "a.jpg", Density: 1, HasDensity: true},
		{URL: "b.jpg", Density: 2, HasDensity: true},
		{URL: "https://cdn.example/c.jpg?im=Resize,width=480", Width: 480},
		{URL: "d.jpg"},
		{URL: "f.jpg", Width: 100},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseSrcset:\n got %+v\nwant %+v", got, want)
	}
}

func TestSourceSizeIsTheFirstMatchingEntry(t *testing.T) {
	for sizes, want := range map[string]float64{
		"":                                1366,
		"100vw":                           1366,
		"(max-width: 600px) 480px, 800px": 800,
		"(min-width: 1024px) 33vw, 100vw": 1366 * 0.33,
		"(min-width: 1024px) calc(50vw - 32px), 100vw":              651,
		"calc(100vw - 2rem)":                                        1334,
		"min(100vw, 1200px)":                                        1200,
		"clamp(300px, 50vw, 600px)":                                 600,
		"(width >= 1200px) 50vw, 100vw":                             683,
		"(max-width: 767px) 100vw, (max-width: 1279px) 50vw, 400px": 400,
		"auto, 50vw":        1366,
		"auto":              1366,
		"bogus, 70%, 640px": 640,
		"(prefers-color-scheme: dark) 10px, 20em": 320,
	} {
		if got := sourceSizePx(sizes); math.Abs(got-want) > 1e-6 {
			t.Errorf("sourceSizePx(%q) = %v, want %v", sizes, got, want)
		}
	}
}

func TestMediaQueriesMatchTheCrawlsScreen(t *testing.T) {
	for query, want := range map[string]bool{
		"":                                    true,
		"(min-width: 768px)":                  true,
		"(max-width: 767px)":                  false,
		"screen and (min-width: 1024px)":      true,
		"only screen and (max-width: 1365px)": false,
		"print":                               false,
		"not print":                           true,
		"not (max-width: 600px)":              true,
		"(orientation: portrait)":             false,
		"(prefers-color-scheme: dark)":        false,
		"(min-resolution: 2dppx)":             false,
		"(min-resolution: 96dpi)":             true,
		"(-webkit-min-device-pixel-ratio: 1.5), (min-resolution: 144dpi)": false,
		"(max-width: 600px), (min-width: 1200px)":                         true,
		"(400px <= width <= 1400px)":                                      true,
		"(width < 1366px)":                                                false,
		"(min-width: 40em) and (max-width: 90em)":                         true,
		"(hover: hover) and (pointer: fine)":                              true,
		"(unknown-feature: 1)":                                            false,
		"(min-aspect-ratio: 16/9)":                                        true,
	} {
		if got := mediaQueryListMatches(query); got != want {
			t.Errorf("mediaQueryListMatches(%q) = %v, want %v", query, got, want)
		}
	}
}

func TestPickFromSrcsetIsChromes(t *testing.T) {
	for _, tc := range []struct{ srcset, sizes, src, want string }{
		{"a.jpg 1x, b.jpg 2x", "", "", "a.jpg"},
		{"b.jpg 2x", "", "a.jpg", "a.jpg"},                            // src is the 1x candidate
		{"b.jpg 1x", "", "a.jpg", "b.jpg"},                            // the srcset's 1x comes first
		{"s.jpg 400w, m.jpg 800w, l.jpg 1600w", "", "x.jpg", "l.jpg"}, // 100vw: 1600/1366 is the first >= 1
		{"s.jpg 400w, m.jpg 800w, l.jpg 1600w", "(min-width: 1024px) 400px, 100vw", "", "s.jpg"},
		{"s.jpg 320w, m.jpg 1280w", "", "", "m.jpg"},
		{"s.jpg 320w, m.jpg 640w", "", "", "m.jpg"}, // nothing reaches 1: the largest
		{"a.jpg 0.5x, b.jpg 1.5x", "", "", "b.jpg"}, // 1 > 0.5, so the one above
		{"", "", "only.jpg", "only.jpg"},
		{"bad 3q", "", "", ""},
	} {
		if got := pickFromSrcset(tc.srcset, tc.sizes, tc.src); got != tc.want {
			t.Errorf("pickFromSrcset(%q, %q, %q) = %q, want %q", tc.srcset, tc.sizes, tc.src, got, tc.want)
		}
	}
}

func TestChromesImagePickIsFetchedBesideTheFirstCandidates(t *testing.T) {
	page := `<html><body>
		<picture>
			<source media="(max-width: 767px)" srcset="/m-400.webp 400w, /m-800.webp 800w">
			<source type="image/jxl" srcset="/d.jxl">
			<source type="image/webp" srcset="/d-640.webp 640w, /d-1280.webp 1280w, /d-1920.webp 1920w" sizes="100vw">
			<img src="/fallback.jpg" alt="">
		</picture>
		<img src="/hero-480.jpg" srcset="/hero-480.jpg 480w, /hero-1440.jpg 1440w" loading="lazy">
		<img class="lazyload" data-srcset="/lz-300.jpg 300w, /lz-1500.jpg 1500w" data-sizes="auto" src="data:image/gif;base64,R0lGOD">
		<link rel="preload" as="image" imagesrcset="/p-480.jpg 480w, /p-1600.jpg 1600w" imagesizes="100vw">
	</body></html>`
	candidates := ParseHTMLForCandidates("https://example.com/", page)
	for url, source := range map[string]string{
		"https://example.com/d-1920.webp":   "picture>source[srcset] chrome pick",
		"https://example.com/hero-1440.jpg": "img[srcset] chrome pick",
		"https://example.com/lz-1500.jpg":   "img[srcset] chrome pick",
		"https://example.com/p-1600.jpg":    "link[rel=preload][imagesrcset] chrome pick",
	} {
		c := findCandidate(candidates, url)
		if c == nil || c.Source != source || c.Kind != CandidateImage {
			t.Errorf("expected Chrome's pick %s from %s, got %+v", url, source, c)
		}
	}
	if c := findCandidate(candidates, "https://example.com/hero-1440.jpg"); c != nil && !c.Lazy {
		t.Errorf("loading=lazy should carry over to the pick")
	}
	if c := findCandidate(candidates, "https://example.com/lz-1500.jpg"); c != nil && !c.Lazy {
		t.Errorf("a data-srcset pick is lazy")
	}
	// The first candidates are still fetched.
	for _, url := range []string{"/m-400.webp", "/d-640.webp", "/hero-480.jpg", "/lz-300.jpg", "/p-480.jpg", "/fallback.jpg"} {
		if findCandidate(candidates, "https://example.com"+url) == nil {
			t.Errorf("first candidate %s is no longer fetched", url)
		}
	}
}
