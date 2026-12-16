package modules

import (
	"container/list"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sync"
)

// ScriptSourceCache keeps the source of fetched external scripts, so a script
// runs on every page that loads it even though the frontier (the crawl's
// queue of URLs to fetch) fetches each URL only once. Cache hits make no
// request, queue task or WARC record.
//
// The first page to reference a script Claims it; later pages Take it, getting
// either the source or a waiter that the fetching worker settles with Put or
// Fail. Every claim must be settled.
//
// Memory is bounded by total source bytes with LRU eviction. With KeepOnDisk,
// every source is also written to disk and evicted entries are read back from
// there. A nil cache is valid and caches nothing.
//
// inFlight holds a key for as long as its claim is unsettled, with or without
// waiters, so key presence alone means "being fetched".
type ScriptSourceCache struct {
	mu       sync.Mutex
	maxBytes int
	bytes    int
	lru      *list.List               // front = most recently used
	entries  map[string]*list.Element // key -> element holding *scriptSource
	inFlight map[string][]func(source string)

	dir       string            // "" keeps nothing on disk
	onDisk    map[string]string // key -> file holding its complete source
	diskBytes int64
	diskReads int64
}

type scriptSource struct {
	key    string
	source string
}

// ScriptSourceStatus is what Take found.
type ScriptSourceStatus int

const (
	// ScriptSourceUnknown: neither cached nor being fetched; nothing will
	// arrive, and onReady was not registered.
	ScriptSourceUnknown ScriptSourceStatus = iota
	// ScriptSourceCached: the source was returned.
	ScriptSourceCached
	// ScriptSourceAwaited: a fetch is in flight and onReady will be called,
	// once, on its own goroutine -- with "" if the fetch fails.
	ScriptSourceAwaited
)

// NewScriptSourceCache returns a cache holding at most maxBytes of source,
// or nil (caching nothing) when maxBytes is not positive.
func NewScriptSourceCache(maxBytes int) *ScriptSourceCache {
	if maxBytes <= 0 {
		return nil
	}
	return &ScriptSourceCache{
		maxBytes: maxBytes,
		lru:      list.New(),
		entries:  make(map[string]*list.Element),
		inFlight: make(map[string][]func(string)),
	}
}

// KeepOnDisk writes every source Put from now on to dir as well, and serves
// a script evicted from memory from there. dir must exist; the caller
// removes it once the crawl is over.
func (c *ScriptSourceCache) KeepOnDisk(dir string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.dir = dir
	c.onDisk = make(map[string]string)
}

// scriptSourceKey keys an entry the way the frontier keys a URL, so the URL a
// page names and the URL the worker fetched (canonicalised by Enqueue) meet.
func scriptSourceKey(rawURL string) string {
	if canonical, ok := CanonicalizeURL(rawURL); ok {
		return canonical
	}
	return rawURL
}

// Claim marks url as being fetched by the caller, if nothing else is fetching
// or has cached it, and reports whether it did. A caller that claims must
// eventually Put or Fail.
func (c *ScriptSourceCache) Claim(url string) bool {
	if c == nil {
		return false
	}
	key := scriptSourceKey(url)

	c.mu.Lock()
	defer c.mu.Unlock()
	if _, cached := c.entries[key]; cached {
		return false
	}
	if _, onDisk := c.onDisk[key]; onDisk {
		return false
	}
	if _, fetching := c.inFlight[key]; fetching {
		return false
	}
	c.inFlight[key] = nil
	return true
}

// Take returns url's cached source, or registers onReady for an in-flight
// fetch of it; see ScriptSourceStatus.
func (c *ScriptSourceCache) Take(url string, onReady func(source string)) (string, ScriptSourceStatus) {
	if c == nil {
		return "", ScriptSourceUnknown
	}
	key := scriptSourceKey(url)

	c.mu.Lock()
	if element, cached := c.entries[key]; cached {
		c.lru.MoveToFront(element)
		source := element.Value.(*scriptSource).source
		c.mu.Unlock()
		return source, ScriptSourceCached
	}
	if waiters, fetching := c.inFlight[key]; fetching {
		c.inFlight[key] = append(waiters, onReady)
		c.mu.Unlock()
		return "", ScriptSourceAwaited
	}
	path, onDisk := c.onDisk[key]
	c.mu.Unlock()
	if !onDisk {
		return "", ScriptSourceUnknown
	}

	// Read without the lock, which every page's lookup takes.
	data, err := os.ReadFile(path)
	if err != nil {
		return "", ScriptSourceUnknown
	}
	source := string(data)
	c.mu.Lock()
	c.diskReads++
	c.remember(key, source)
	c.mu.Unlock()
	return source, ScriptSourceCached
}

// Put records url's fetched source and hands it to anyone waiting for it.
func (c *ScriptSourceCache) Put(url string, source string) {
	if c == nil {
		return
	}
	key := scriptSourceKey(url)

	// On disk before it is in memory, so no eviction can lose it.
	c.writeToDisk(key, source)

	c.mu.Lock()
	waiters := c.inFlight[key]
	delete(c.inFlight, key)
	if source != "" {
		c.remember(key, source)
	}
	c.mu.Unlock()

	notify(waiters, source)
}

// remember makes source the most recently used entry for key, evicting from
// the other end to stay within maxBytes. A source bigger than the whole
// bound is not kept in memory. Called with c.mu held.
func (c *ScriptSourceCache) remember(key, source string) {
	if len(source) > c.maxBytes {
		return
	}
	if element, cached := c.entries[key]; cached {
		entry := element.Value.(*scriptSource)
		c.bytes += len(source) - len(entry.source)
		entry.source = source
		c.lru.MoveToFront(element)
	} else {
		c.entries[key] = c.lru.PushFront(&scriptSource{key: key, source: source})
		c.bytes += len(source)
	}
	for c.bytes > c.maxBytes {
		oldest := c.lru.Back()
		entry := oldest.Value.(*scriptSource)
		c.lru.Remove(oldest)
		delete(c.entries, entry.key)
		c.bytes -= len(entry.source)
	}
}

// writeToDisk keeps source in the KeepOnDisk directory, once per key. A
// failed write leaves the script in memory only, as without a directory.
func (c *ScriptSourceCache) writeToDisk(key, source string) {
	c.mu.Lock()
	dir := c.dir
	_, done := c.onDisk[key]
	c.mu.Unlock()
	if dir == "" || source == "" || done {
		return
	}

	sum := sha256.Sum256([]byte(key))
	path := filepath.Join(dir, hex.EncodeToString(sum[:16])+".js")
	if err := os.WriteFile(path, []byte(source), 0o600); err != nil {
		return
	}

	c.mu.Lock()
	if _, done := c.onDisk[key]; !done {
		c.onDisk[key] = path
		c.diskBytes += int64(len(source))
	}
	c.mu.Unlock()
}

// Fail settles an in-flight fetch of url that produced no usable source, so
// its waiters stop waiting. A no-op when nothing is in flight, so it is safe
// to defer after a Put.
func (c *ScriptSourceCache) Fail(url string) {
	if c == nil {
		return
	}
	key := scriptSourceKey(url)

	c.mu.Lock()
	waiters, fetching := c.inFlight[key]
	delete(c.inFlight, key)
	c.mu.Unlock()

	if fetching {
		notify(waiters, "")
	}
}

// Len reports how many sources are held in memory, for tests and the run
// summary.
func (c *ScriptSourceCache) Len() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}

// Bytes reports the total size of the sources held in memory.
func (c *ScriptSourceCache) Bytes() int {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.bytes
}

// OnDisk reports how many sources KeepOnDisk holds and their total size.
func (c *ScriptSourceCache) OnDisk() (int, int64) {
	if c == nil {
		return 0, 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.onDisk), c.diskBytes
}

// DiskReads reports how many lookups were answered from disk.
func (c *ScriptSourceCache) DiskReads() int64 {
	if c == nil {
		return 0
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.diskReads
}

// notify calls each waiter on its own goroutine. A waiter can block until a
// page's whole session finishes, and the fetching worker must not wait on
// other pages' sessions.
func notify(waiters []func(string), source string) {
	for _, onReady := range waiters {
		go onReady(source)
	}
}
