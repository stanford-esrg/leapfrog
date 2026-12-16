package jsengine

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// runPageWithScript runs one page whose only script is the external script
// at scriptURL, sharing programs through cache, and returns its result.
func runPageWithScript(t *testing.T, cache *ProgramCache, pageURL, scriptURL, source string) Result {
	t.Helper()

	session := NewPageJSSession(pageURL, Options{ScriptWaitTimeoutMs: 10_000, Programs: cache}, nil)
	ticket, err := session.ExpectExternalScript(scriptURL, 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	if err := ticket.Complete(Script{Kind: ExternalScript, ScriptURL: scriptURL, Source: source}, true, nil); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	done := make(chan Result, 1)
	go func() {
		session.Seal()
		done <- session.Wait()
	}()
	select {
	case result := <-done:
		return result
	case <-time.After(10 * time.Second):
		t.Fatalf("page session never finished")
		return Result{}
	}
}

func discovered(result Result, url string) bool {
	for _, u := range result.URLs {
		if u.URL == url {
			return true
		}
	}
	return false
}

func TestProgramCacheCompilesASharedScriptOnce(t *testing.T) {
	cache := NewProgramCache(1 << 20)
	const scriptURL = "https://example.com/app.js"
	const source = `fetch("/seen-by-" + location.pathname.slice(1));`

	for _, page := range []string{"first", "second", "third"} {
		result := runPageWithScript(t, cache, "https://example.com/"+page, scriptURL, source)
		if !discovered(result, "https://example.com/seen-by-"+page) {
			t.Fatalf("the shared program did not run on %s: %v", page, result.URLs)
		}
	}
	if got := cache.Compiles(); got != 1 {
		t.Fatalf("expected one compile for three pages, got %d", got)
	}
}

func TestProgramCacheRecompilesAChangedSource(t *testing.T) {
	cache := NewProgramCache(1 << 20)
	const scriptURL = "https://example.com/app.js"

	runPageWithScript(t, cache, "https://example.com/a", scriptURL, `fetch("/v1");`)
	result := runPageWithScript(t, cache, "https://example.com/b", scriptURL, `fetch("/v2");`)
	if !discovered(result, "https://example.com/v2") || discovered(result, "https://example.com/v1") {
		t.Fatalf("a new source under the same URL must run as itself, got %v", result.URLs)
	}
	if got := cache.Compiles(); got != 2 {
		t.Fatalf("expected a compile per distinct source, got %d", got)
	}
}

func TestProgramCacheRemembersACompileError(t *testing.T) {
	cache := NewProgramCache(1 << 20)
	const scriptURL = "https://example.com/broken.js"
	const source = `var x = ;`

	// The error must read exactly as RunScript's, on the first page and on
	// later ones, which do not re-parse.
	reference := NewPageJSSession("https://example.com/ref", Options{}, nil)
	reference.ensureRuntime() // built lazily, at execution
	_, want := reference.runtime.RunScript(scriptURL, source)
	if want == nil {
		t.Fatalf("expected the source not to compile")
	}

	for _, page := range []string{"a", "b"} {
		result := runPageWithScript(t, cache, "https://example.com/"+page, scriptURL, source)
		found := false
		for _, err := range result.Errors {
			if strings.Contains(err.Error(), want.Error()) {
				found = true
			}
		}
		if !found {
			t.Fatalf("page %s: expected the error %q, got %v", page, want, result.Errors)
		}
	}
	if got := cache.Compiles(); got != 1 {
		t.Fatalf("a failed compile must not be retried for the same source, got %d compiles", got)
	}
}

func TestProgramCacheSharesOneCompileBetweenConcurrentPages(t *testing.T) {
	cache := NewProgramCache(1 << 20)
	const scriptURL = "https://example.com/bundle.js"
	source := strings.Repeat("var filler = [1, 2, 3].map(function (n) { return n * 2; });\n", 2000) +
		`fetch("/bundle-ran");`

	var wg sync.WaitGroup
	results := make([]Result, 8)
	for i := range results {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			results[i] = runPageWithScript(t, cache, "https://example.com/p", scriptURL, source)
		}(i)
	}
	wg.Wait()

	for i, result := range results {
		if !discovered(result, "https://example.com/bundle-ran") {
			t.Fatalf("page %d did not run the bundle: %v", i, result.URLs)
		}
	}
	if got := cache.Compiles(); got != 1 {
		t.Fatalf("expected concurrent first runs to share a compile, got %d", got)
	}
}

func TestProgramCacheEvictsLeastRecentlyUsed(t *testing.T) {
	cache := NewProgramCache(24)
	runPageWithScript(t, cache, "https://example.com/1", "https://example.com/a.js", `fetch("/a");`) // 12 bytes: the cache holds two
	runPageWithScript(t, cache, "https://example.com/2", "https://example.com/b.js", `fetch("/b");`)
	runPageWithScript(t, cache, "https://example.com/3", "https://example.com/a.js", `fetch("/a");`) // a is now the most recent
	runPageWithScript(t, cache, "https://example.com/4", "https://example.com/c.js", `fetch("/c");`) // evicts b

	before := cache.Compiles()
	runPageWithScript(t, cache, "https://example.com/5", "https://example.com/a.js", `fetch("/a");`)
	if cache.Compiles() != before {
		t.Fatalf("the most recently used program should have stayed cached")
	}
	runPageWithScript(t, cache, "https://example.com/6", "https://example.com/b.js", `fetch("/b");`)
	if cache.Compiles() != before+1 {
		t.Fatalf("the least recently used program should have been evicted")
	}
}

func TestInlineScriptsAndANilCacheCompileEachRun(t *testing.T) {
	var cache *ProgramCache
	if cache.Compiles() != 0 || NewProgramCache(0) != nil {
		t.Fatalf("a nil cache shares nothing")
	}
	result := runPageWithScript(t, nil, "https://example.com/n", "https://example.com/x.js", `fetch("/no-cache");`)
	if !discovered(result, "https://example.com/no-cache") {
		t.Fatalf("a script must still run without a cache: %v", result.URLs)
	}

	shared := NewProgramCache(1 << 20)
	session := NewPageJSSession("https://example.com/i", Options{Programs: shared}, nil)
	if err := session.ExecuteInline(Script{Source: `fetch("/inline");`}, 0); err != nil {
		t.Fatalf("ExecuteInline: %v", err)
	}
	if shared.Compiles() != 0 {
		t.Fatalf("inline scripts are page-specific and must not be cached")
	}
}
