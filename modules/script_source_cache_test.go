package modules

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"leapfrog/modules/jsengine"
)

func TestScriptSourceCacheClaimTakePut(t *testing.T) {
	c := NewScriptSourceCache(1 << 20)
	const url = "https://example.com/app.js"

	if _, status := c.Take(url, nil); status != ScriptSourceUnknown {
		t.Fatalf("expected an unknown script before any claim, got %v", status)
	}
	if !c.Claim(url) {
		t.Fatalf("expected the first claim to succeed")
	}
	if c.Claim(url) {
		t.Fatalf("expected a second claim of an in-flight script to fail")
	}

	got := make(chan string, 1)
	if _, status := c.Take(url, func(source string) { got <- source }); status != ScriptSourceAwaited {
		t.Fatalf("expected Take on an in-flight script to wait, got %v", status)
	}

	c.Put(url, "var a = 1;")
	select {
	case source := <-got:
		if source != "var a = 1;" {
			t.Fatalf("waiter got %q", source)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("waiter was never called")
	}

	if source, status := c.Take(url, nil); status != ScriptSourceCached || source != "var a = 1;" {
		t.Fatalf("expected the cached source, got %q (%v)", source, status)
	}
	if c.Claim(url) {
		t.Fatalf("expected no claim on a cached script")
	}
}

func TestScriptSourceCacheFailReleasesWaiters(t *testing.T) {
	c := NewScriptSourceCache(1 << 20)
	const url = "https://example.com/broken.js"

	c.Claim(url)
	got := make(chan string, 1)
	c.Take(url, func(source string) { got <- source })
	c.Fail(url)

	select {
	case source := <-got:
		if source != "" {
			t.Fatalf("a failed fetch must hand its waiters no source, got %q", source)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("Fail did not release the waiter")
	}

	// Settled: nothing in flight, nothing cached, and Fail again is a no-op.
	if _, status := c.Take(url, nil); status != ScriptSourceUnknown {
		t.Fatalf("expected an unknown script after a failed fetch, got %v", status)
	}
	c.Fail(url)
}

func TestScriptSourceCacheKeysLikeTheFrontier(t *testing.T) {
	c := NewScriptSourceCache(1 << 20)
	raw := "https://Example.com/app.js#v1"
	canonical, ok := CanonicalizeURL(raw)
	if !ok {
		t.Fatalf("CanonicalizeURL(%q) failed", raw)
	}

	// A page names the raw URL; the worker fetches the canonical one.
	c.Claim(raw)
	got := make(chan string, 1)
	c.Take(raw, func(source string) { got <- source })
	c.Put(canonical, "x();")

	select {
	case source := <-got:
		if source != "x();" {
			t.Fatalf("waiter got %q", source)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("a Put under the canonical URL did not reach a waiter on the raw one")
	}
}

func TestScriptSourceCacheEvictsLeastRecentlyUsed(t *testing.T) {
	c := NewScriptSourceCache(10)
	c.Put("https://example.com/a.js", "aaaa")
	c.Put("https://example.com/b.js", "bbbb")
	c.Take("https://example.com/a.js", nil) // a is now the most recent
	c.Put("https://example.com/c.js", "cccc")

	if _, status := c.Take("https://example.com/b.js", nil); status != ScriptSourceUnknown {
		t.Fatalf("expected the least recently used script to be evicted")
	}
	for _, url := range []string{"https://example.com/a.js", "https://example.com/c.js"} {
		if _, status := c.Take(url, nil); status != ScriptSourceCached {
			t.Fatalf("expected %s to stay cached", url)
		}
	}
	if c.Bytes() > 10 {
		t.Fatalf("cache holds %d bytes, over its 10-byte bound", c.Bytes())
	}

	// A source bigger than the whole bound is handed to waiters, not kept.
	c.Claim("https://example.com/huge.js")
	got := make(chan string, 1)
	c.Take("https://example.com/huge.js", func(source string) { got <- source })
	c.Put("https://example.com/huge.js", strings.Repeat("x", 11))
	if source := <-got; len(source) != 11 {
		t.Fatalf("waiter should still get an uncacheable source")
	}
	if _, status := c.Take("https://example.com/huge.js", nil); status != ScriptSourceUnknown {
		t.Fatalf("a source larger than the bound must not be cached")
	}
}

// With KeepOnDisk, a script evicted from memory -- or too big for it -- is
// still served, from disk, instead of being missed.
func TestScriptSourceCacheServesEvictedScriptsFromDisk(t *testing.T) {
	c := NewScriptSourceCache(10)
	c.KeepOnDisk(t.TempDir())
	c.Put("https://example.com/a.js", "aaaa")
	c.Put("https://example.com/b.js", "bbbb")
	c.Put("https://example.com/c.js", "cccc") // evicts a from memory
	c.Put("https://example.com/huge.js", strings.Repeat("x", 11))

	if source, status := c.Take("https://example.com/a.js", nil); status != ScriptSourceCached || source != "aaaa" {
		t.Fatalf("an evicted script must come back from disk, got %q (%v)", source, status)
	}
	if source, status := c.Take("https://example.com/huge.js", nil); status != ScriptSourceCached || len(source) != 11 {
		t.Fatalf("a script bigger than the memory bound must still be served from disk, got %d bytes (%v)", len(source), status)
	}
	if c.DiskReads() != 2 {
		t.Fatalf("expected 2 disk reads, got %d", c.DiskReads())
	}
	if n, bytes := c.OnDisk(); n != 4 || bytes != 23 {
		t.Fatalf("expected 4 sources, 23 bytes on disk, got %d, %d", n, bytes)
	}
	if c.Claim("https://example.com/a.js") {
		t.Fatalf("a script on disk must not be claimed for another fetch")
	}
	if c.Bytes() > 10 {
		t.Fatalf("cache holds %d bytes in memory, over its 10-byte bound", c.Bytes())
	}
}

// A directory that cannot be written leaves the cache working from memory.
func TestScriptSourceCacheWithAnUnwritableDirectory(t *testing.T) {
	c := NewScriptSourceCache(10)
	c.KeepOnDisk(t.TempDir() + "/missing")
	c.Put("https://example.com/a.js", "aaaa")
	if source, status := c.Take("https://example.com/a.js", nil); status != ScriptSourceCached || source != "aaaa" {
		t.Fatalf("expected the source from memory, got %q (%v)", source, status)
	}
	if n, _ := c.OnDisk(); n != 0 {
		t.Fatalf("nothing could be written, yet %d sources are recorded on disk", n)
	}
}

func TestNilScriptSourceCacheCachesNothing(t *testing.T) {
	var c *ScriptSourceCache
	if c.Claim("https://example.com/a.js") {
		t.Fatalf("a nil cache must not claim")
	}
	c.Put("https://example.com/a.js", "a")
	c.Fail("https://example.com/a.js")
	if _, status := c.Take("https://example.com/a.js", nil); status != ScriptSourceUnknown {
		t.Fatalf("a nil cache must report unknown")
	}
	if NewScriptSourceCache(0) != nil {
		t.Fatalf("a zero bound disables the cache")
	}
}

// pageRunningScript runs one page whose only script is external, settling its
// ticket (the session's placeholder for that script's source) through
// settleSkippedScript. It returns the session's result and whether
// settleSkippedScript took the ticket.
func pageRunningScript(
	t *testing.T,
	cache *ScriptSourceCache,
	slow *SlowScripts,
	queue *CrawlQueue,
	pageURL string,
	scriptURL string,
	afterSettle func(),
) (jsengine.Result, bool) {
	t.Helper()

	session := jsengine.NewPageJSSession(pageURL, jsengine.Options{ScriptWaitTimeoutMs: 10_000}, nil)
	ticket, err := session.ExpectExternalScript(scriptURL, 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}

	took := settleSkippedScript(cache, slow, queue, ticket, pageURL, scriptURL, false)
	if afterSettle != nil {
		afterSettle()
	}

	done := make(chan jsengine.Result, 1)
	go func() {
		session.Seal()
		done <- session.Wait()
	}()

	select {
	case result := <-done:
		return result, took
	case <-time.After(15 * time.Second):
		t.Fatalf("page session never finished")
		return jsengine.Result{}, took
	}
}

func recordedURL(result jsengine.Result, url string) bool {
	for _, u := range result.URLs {
		if u.URL == url {
			return true
		}
	}
	return false
}

func TestSkippedScriptRunsFromTheCacheOnALaterPage(t *testing.T) {
	queue := NewCrawlQueue(context.Background(), 10)
	cache := NewScriptSourceCache(1 << 20)
	const scriptURL = "https://example.com/app.js"
	cache.Put(scriptURL, `fetch("/seen-by-" + location.pathname.slice(1));`)

	result, took := pageRunningScript(t, cache, nil, queue, "https://example.com/second", scriptURL, nil)
	if !took {
		t.Fatalf("expected the cache to take the ticket")
	}
	if !recordedURL(result, "https://example.com/seen-by-second") {
		t.Fatalf("expected the cached script to run on the second page, got %v", result.URLs)
	}
}

func TestSkippedScriptWaitsForAFetchInFlight(t *testing.T) {
	queue := NewCrawlQueue(context.Background(), 10)
	cache := NewScriptSourceCache(1 << 20)
	const scriptURL = "https://example.com/bundle.js"

	// Another page's task is fetching it.
	if !cache.Claim(scriptURL) {
		t.Fatalf("claim failed")
	}

	var deliver sync.WaitGroup
	deliver.Add(1)
	result, took := pageRunningScript(t, cache, nil, queue, "https://example.com/other", scriptURL, func() {
		// The worker's Put arrives after this page has sealed.
		go func() {
			defer deliver.Done()
			time.Sleep(200 * time.Millisecond)
			cache.Put(scriptURL, `fetch("/after-wait");`)
		}()
	})
	deliver.Wait()

	if !took {
		t.Fatalf("expected the cache to take the ticket")
	}
	if !recordedURL(result, "https://example.com/after-wait") {
		t.Fatalf("expected the awaited script to run, got %v", result.URLs)
	}

	// The wait held the queue open; once it has settled the queue can close.
	closed := make(chan struct{})
	go func() {
		queue.WaitAndClose()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatalf("the queue never closed: a script-cache hold was not released")
	}
}

func TestSkippedScriptWithNothingToRun(t *testing.T) {
	queue := NewCrawlQueue(context.Background(), 10)
	cache := NewScriptSourceCache(1 << 20)

	// Initial scripts: the ticket is settled empty, and the page still finishes.
	result, took := pageRunningScript(t, cache, nil, queue, "https://example.com/p", "https://example.com/gone.js", nil)
	if !took {
		t.Fatalf("an initial script's ticket must always be settled")
	}
	if len(result.URLs) != 0 {
		t.Fatalf("nothing should have run, got %v", result.URLs)
	}

	// Dynamic scripts: left to the session to cancel.
	session := jsengine.NewPageJSSession("https://example.com/q", jsengine.Options{}, nil)
	ticket, err := session.ExpectExternalScript("https://example.com/gone.js", 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	if settleSkippedScript(cache, nil, queue, ticket, "https://example.com/q", "https://example.com/gone.js", true) {
		t.Fatalf("an async settle with nothing to run must hand the ticket back")
	}
	_ = ticket.Complete(jsengine.Script{}, false, nil)
	session.Seal()
	session.Wait()

	closed := make(chan struct{})
	go func() {
		queue.WaitAndClose()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatalf("a hold leaked on the nothing-to-run path")
	}
}

func TestSkippedScriptAsyncCompletesOffTheCaller(t *testing.T) {
	queue := NewCrawlQueue(context.Background(), 10)
	cache := NewScriptSourceCache(1 << 20)
	const scriptURL = "https://example.com/lib.js"
	cache.Put(scriptURL, `fetch("/async-ran");`)

	session := jsengine.NewPageJSSession("https://example.com/r", jsengine.Options{ScriptWaitTimeoutMs: 10_000}, nil)
	ticket, err := session.ExpectExternalScript(scriptURL, 0)
	if err != nil {
		t.Fatalf("ExpectExternalScript: %v", err)
	}
	if !settleSkippedScript(cache, nil, queue, ticket, "https://example.com/r", scriptURL, true) {
		t.Fatalf("expected the cache to take the ticket")
	}

	done := make(chan jsengine.Result, 1)
	go func() {
		session.Seal()
		done <- session.Wait()
	}()
	select {
	case result := <-done:
		if !recordedURL(result, "https://example.com/async-ran") {
			t.Fatalf("expected the script to run, got %v", result.URLs)
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("page session never finished")
	}
}

// Adblock is turned off, since only then is an ad script fetched, and so
// cached, at all.
func TestAdAndSlowScriptsAreNotReRunFromTheCache(t *testing.T) {
	defer func(was bool) { AdblockEnabled = was }(AdblockEnabled)
	AdblockEnabled = false
	queue := NewCrawlQueue(context.Background(), 10)
	cache := NewScriptSourceCache(1 << 20)

	const adScript = "https://securepubads.g.doubleclick.net/tag/js/gpt.js"
	cache.Put(adScript, `fetch("/ad-ran");`)
	slow := NewSlowScripts()
	result, took := pageRunningScript(t, cache, slow, queue, "https://example.com/news", adScript, nil)
	if !took || recordedURL(result, "https://example.com/ad-ran") {
		t.Fatalf("a third-party ad script must not be re-run from the cache (took=%v urls=%v)", took, result.URLs)
	}

	const slowScript = "https://example.com/heavy.js"
	cache.Put(slowScript, `fetch("/slow-ran");`)
	for i := 0; i < slowScriptStrikes; i++ {
		slow.Mark(slowScript)
	}
	result, took = pageRunningScript(t, cache, slow, queue, "https://example.com/news", slowScript, nil)
	if !took || recordedURL(result, "https://example.com/slow-ran") {
		t.Fatalf("a script marked slow must not be re-run from the cache (took=%v urls=%v)", took, result.URLs)
	}

	// Neither path may take a queue hold it does not release.
	closed := make(chan struct{})
	go func() {
		queue.WaitAndClose()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(5 * time.Second):
		t.Fatalf("a hold leaked on a skip path")
	}
}

// A script is set aside only once it has run out its budget several times.
func TestSlowScriptsNeedSeveralStrikes(t *testing.T) {
	slow := NewSlowScripts()
	const url = "https://example.com/bundle.js"
	for i := 1; i < slowScriptStrikes; i++ {
		slow.Mark(url)
		if slow.Has(url) {
			t.Fatalf("set aside after %d timeout(s), want %d", i, slowScriptStrikes)
		}
	}
	slow.Mark(url)
	if !slow.Has(url) {
		t.Fatalf("not set aside after %d timeouts", slowScriptStrikes)
	}
}
