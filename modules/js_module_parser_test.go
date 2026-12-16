package modules

import "testing"

func TestExtractJSModuleCandidatesStaticFromImport(t *testing.T) {
	js := `import { render } from "./chunk-render.mjs";`
	candidates := ExtractJSModuleCandidates("https://example.com/webapp/entry.mjs", "https://page.test/", js)

	c := findCandidate(candidates, "https://example.com/webapp/chunk-render.mjs")
	if c == nil {
		t.Fatalf("expected a candidate for the static import, got %+v", candidates)
	}
	if c.Kind != CandidateScript {
		t.Fatalf("expected CandidateScript, got %s", c.Kind)
	}
}

func TestExtractJSModuleCandidatesExportFrom(t *testing.T) {
	js := `export * from "./polyfills-abc123.mjs";`
	candidates := ExtractJSModuleCandidates("https://example.com/webapp/entry.mjs", "https://page.test/", js)

	if findCandidate(candidates, "https://example.com/webapp/polyfills-abc123.mjs") == nil {
		t.Fatalf("expected a candidate for the re-export, got %+v", candidates)
	}
}

func TestExtractJSModuleCandidatesBareImport(t *testing.T) {
	js := `import "./side-effect-init.mjs";`
	candidates := ExtractJSModuleCandidates("https://example.com/webapp/entry.mjs", "https://page.test/", js)

	if findCandidate(candidates, "https://example.com/webapp/side-effect-init.mjs") == nil {
		t.Fatalf("expected a candidate for the bare import, got %+v", candidates)
	}
}

func TestExtractJSModuleCandidatesDynamicImport(t *testing.T) {
	js := `button.onclick = function() { import("./lazy-panel.mjs").then(function(m) { m.open(); }); };`
	candidates := ExtractJSModuleCandidates("https://example.com/webapp/entry.mjs", "https://page.test/", js)

	if findCandidate(candidates, "https://example.com/webapp/lazy-panel.mjs") == nil {
		t.Fatalf("expected a candidate for the dynamic import, got %+v", candidates)
	}
}

func TestExtractJSModuleCandidatesMinifiedNoWhitespace(t *testing.T) {
	// Real bundler output commonly has no space between `import`/`export`
	// and the following token.
	js := `import{a as b}from"./vendor-react-abc.mjs";export*from"./ui-xyz.mjs";`
	candidates := ExtractJSModuleCandidates("https://example.com/webapp/entry.mjs", "https://page.test/", js)

	if findCandidate(candidates, "https://example.com/webapp/vendor-react-abc.mjs") == nil {
		t.Fatalf("expected a candidate for the minified static import, got %+v", candidates)
	}
	if findCandidate(candidates, "https://example.com/webapp/ui-xyz.mjs") == nil {
		t.Fatalf("expected a candidate for the minified re-export, got %+v", candidates)
	}
}

func TestExtractJSModuleCandidatesIgnoresPlainScript(t *testing.T) {
	// A classic script must be a no-op, so ExtractJSModuleCandidates can run on
	// every JS fetch without knowing whether it is a module.
	js := `var x = 1; function importantThing() { return x; } console.log(importantThing());`
	candidates := ExtractJSModuleCandidates("https://example.com/webapp/entry.js", "https://page.test/", js)

	if len(candidates) != 0 {
		t.Fatalf("expected no candidates from a plain script, got %+v", candidates)
	}
}

func TestExtractJSModuleCandidatesDeduplicates(t *testing.T) {
	js := `
		import { a } from "./shared.mjs";
		import { b } from "./shared.mjs";
	`
	candidates := ExtractJSModuleCandidates("https://example.com/webapp/entry.mjs", "https://page.test/", js)

	count := 0
	for _, c := range candidates {
		if c.URL == "https://example.com/webapp/shared.mjs" {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("expected exactly one deduplicated candidate for shared.mjs, got %d (%+v)", count, candidates)
	}
}
