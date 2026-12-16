package modules

import (
	"crypto/sha1"
	"encoding/base32"
	"hash/maphash"
	"net/http"
	"strings"
	"sync"
	"time"
)

// CacheEntry is one fetched response held in a FetchCache. WARCPayloadDigest
// is the digest of the payload as archived, which for a compressed response
// covers the bytes on the wire rather than the decoded Body.
type CacheEntry struct {
	CacheKey          string
	URL               string
	FinalURL          string
	StatusCode        int
	Status            string
	ContentType       string
	Headers           http.Header
	Body              []byte
	BodyBytes         int
	FetchedAt         time.Time
	WARCPayloadDigest string

	// Archived reports whether the body's WARC record reached the archive.
	// Only archived entries produce revisit records on a hit; others still
	// serve their body for parsing.
	Archived bool
}

// FetchCache holds recently fetched responses by cache key (see
// CacheKeyForGET), so a repeat fetch is served without a request and, if the
// original was archived, recorded as a revisit instead of a second copy.
type FetchCache interface {
	Get(cacheKey string) (CacheEntry, bool)
	Put(cacheKey string, entry CacheEntry)

	// GetSimilar looks up an entry by SimilarityKey, e.g. the same jquery.js
	// under another URL. Callers must verify the candidate against the real
	// target before treating it as a revisit.
	GetSimilar(key string) (CacheEntry, bool)
}

// MemoryFetchCacheOptions bounds a MemoryFetchCache. Zero fields take the
// defaults in NewBoundedMemoryFetchCache.
type MemoryFetchCacheOptions struct {
	// MaxEntries bounds the entry count, split evenly across the shards.
	MaxEntries int

	// BaseTTL is how long a newly cached entry survives with no hits.
	BaseTTL time.Duration

	// HitTTLBoost is added to BaseTTL once per hit, up to MaxTTL.
	HitTTLBoost time.Duration

	// MaxTTL is the longest lifetime from "now" after a hit.
	MaxTTL time.Duration
}

type memoryCacheItem struct {
	entry      CacheEntry
	hits       int
	createdAt  time.Time
	lastAccess time.Time
	expiresAt  time.Time
}

// MemoryFetchCache is an in-memory FetchCache split into independently locked
// shards, each holding its share of MaxEntries, to limit lock contention
// across workers. Bodies are copied outside the locks.
type MemoryFetchCache struct {
	shards [fetchCacheShards]fetchCacheShard
	seed   maphash.Seed
	opts   MemoryFetchCacheOptions
}

const fetchCacheShards = 64

type fetchCacheShard struct {
	mu         sync.Mutex
	m          map[string]*memoryCacheItem
	maxEntries int

	// bySimilarity maps a SimilarityKey (sharded by that key) to the cacheKey
	// of the entry that last claimed it, reusing the main map's expiry.
	bySimilarity map[string]string
}

// NewMemoryFetchCache returns a MemoryFetchCache with short lifetimes,
// extended by hits.
func NewMemoryFetchCache() *MemoryFetchCache {
	return NewBoundedMemoryFetchCache(MemoryFetchCacheOptions{
		MaxEntries:  10000,
		BaseTTL:     10 * time.Second,
		HitTTLBoost: 10 * time.Second,
		MaxTTL:      2 * time.Minute,
	})
}

// NewBoundedMemoryFetchCache returns a MemoryFetchCache bounded by opts. Each
// shard holds MaxEntries/fetchCacheShards entries, rounded down but at least
// one, so the effective bound is never below fetchCacheShards.
func NewBoundedMemoryFetchCache(opts MemoryFetchCacheOptions) *MemoryFetchCache {
	if opts.MaxEntries <= 0 {
		opts.MaxEntries = 10000
	}
	if opts.BaseTTL <= 0 {
		opts.BaseTTL = 10 * time.Minute
	}
	if opts.HitTTLBoost <= 0 {
		opts.HitTTLBoost = 10 * time.Minute
	}
	if opts.MaxTTL <= 0 {
		opts.MaxTTL = 2 * time.Hour
	}
	if opts.MaxTTL < opts.BaseTTL {
		opts.MaxTTL = opts.BaseTTL
	}

	c := &MemoryFetchCache{seed: maphash.MakeSeed(), opts: opts}
	perShard := opts.MaxEntries / fetchCacheShards
	if perShard < 1 {
		perShard = 1
	}
	for i := range c.shards {
		c.shards[i].m = make(map[string]*memoryCacheItem)
		c.shards[i].bySimilarity = make(map[string]string)
		c.shards[i].maxEntries = perShard
	}
	return c
}

func (c *MemoryFetchCache) shardFor(key string) *fetchCacheShard {
	return &c.shards[maphash.String(c.seed, key)%fetchCacheShards]
}

// Get returns a copy of cacheKey's entry and extends its lifetime for the
// hit. An expired entry is removed and not returned.
func (c *MemoryFetchCache) Get(cacheKey string) (CacheEntry, bool) {
	now := time.Now()
	s := c.shardFor(cacheKey)

	s.mu.Lock()
	item, ok := s.m[cacheKey]
	if !ok {
		s.mu.Unlock()
		return CacheEntry{}, false
	}

	if now.After(item.expiresAt) {
		delete(s.m, cacheKey)
		s.mu.Unlock()
		return CacheEntry{}, false
	}

	item.hits++
	item.lastAccess = now
	item.expiresAt = c.extendedExpiry(now, item.hits)
	// A stored entry is never modified, only replaced, so it can be copied
	// once the lock is released.
	entry := item.entry
	s.mu.Unlock()

	return cloneCacheEntry(entry), true
}

// Put stores a copy of entry under cacheKey and, for an eligible asset, claims
// its SimilarityKey. Replacing an entry keeps its hit count.
func (c *MemoryFetchCache) Put(cacheKey string, entry CacheEntry) {
	now := time.Now()

	entry.CacheKey = cacheKey
	stored := cloneCacheEntry(entry)

	if simKey, ok := SimilarityKey(entry.URL); ok && IsSimilarityEligibleContentType(entry.ContentType) {
		sim := c.shardFor(simKey)
		sim.mu.Lock()
		sim.bySimilarity[simKey] = cacheKey
		sim.mu.Unlock()
	}

	s := c.shardFor(cacheKey)
	s.mu.Lock()
	defer s.mu.Unlock()

	if existing, ok := s.m[cacheKey]; ok {
		existing.entry = stored
		existing.lastAccess = now
		existing.expiresAt = c.extendedExpiry(now, existing.hits)
		return
	}

	s.evictIfNeeded(now)

	s.m[cacheKey] = &memoryCacheItem{
		entry:      stored,
		hits:       0,
		createdAt:  now,
		lastAccess: now,
		expiresAt:  now.Add(c.opts.BaseTTL),
	}
}

// GetSimilar returns the most recent entry cached under simKey, with Get's
// expiry and hit bookkeeping. The caller must confirm the match.
func (c *MemoryFetchCache) GetSimilar(simKey string) (CacheEntry, bool) {
	sim := c.shardFor(simKey)
	sim.mu.Lock()
	cacheKey, ok := sim.bySimilarity[simKey]
	sim.mu.Unlock()
	if !ok {
		return CacheEntry{}, false
	}

	entry, ok := c.Get(cacheKey)
	if !ok {
		// Gone or expired: forget the claim, unless another entry has made
		// one since.
		sim.mu.Lock()
		if sim.bySimilarity[simKey] == cacheKey {
			delete(sim.bySimilarity, simKey)
		}
		sim.mu.Unlock()
	}
	return entry, ok
}

func (c *MemoryFetchCache) extendedExpiry(now time.Time, hits int) time.Time {
	ttl := c.opts.BaseTTL + time.Duration(hits)*c.opts.HitTTLBoost
	if ttl > c.opts.MaxTTL {
		ttl = c.opts.MaxTTL
	}
	return now.Add(ttl)
}

// Len reports how many entries the cache holds, for tests.
func (c *MemoryFetchCache) Len() int {
	n := 0
	for i := range c.shards {
		c.shards[i].mu.Lock()
		n += len(c.shards[i].m)
		c.shards[i].mu.Unlock()
	}
	return n
}

// evictIfNeeded makes room for one more entry. Called with s.mu held.
func (s *fetchCacheShard) evictIfNeeded(now time.Time) {
	// Scan only at capacity; Get also reaps expired entries lazily.
	if len(s.m) < s.maxEntries {
		return
	}

	for key, item := range s.m {
		if now.After(item.expiresAt) {
			delete(s.m, key)
		}
	}

	if len(s.m) < s.maxEntries {
		return
	}

	// Still full: evict the entry with the fewest hits, breaking ties by
	// least recent access.
	var victimKey string
	var victim *memoryCacheItem

	for key, item := range s.m {
		if victim == nil {
			victimKey = key
			victim = item
			continue
		}

		if item.hits < victim.hits {
			victimKey = key
			victim = item
			continue
		}

		if item.hits == victim.hits && item.lastAccess.Before(victim.lastAccess) {
			victimKey = key
			victim = item
		}
	}

	if victimKey != "" {
		delete(s.m, victimKey)
	}
}

// CacheKeyForGET returns the cache key for a GET of rawURL: the method plus
// the canonical URL (see CanonicalizeURL), or the trimmed raw URL if it
// cannot be canonicalised.
func CacheKeyForGET(rawURL string) string {
	canonical, ok := CanonicalizeURL(rawURL)
	if !ok {
		canonical = strings.TrimSpace(rawURL)
	}
	return "GET " + canonical
}

// warcPayloadDigest formats body's digest the way WARC-Payload-Digest headers
// carry it: "sha1:" plus unpadded base32 SHA-1.
func warcPayloadDigest(body []byte) string {
	sum := sha1.Sum(body)
	encoded := base32.StdEncoding.
		WithPadding(base32.NoPadding).
		EncodeToString(sum[:])

	return "sha1:" + encoded
}

// cloneCacheEntry deep-copies the entry's header map and body, its only
// shared references.
func cloneCacheEntry(entry CacheEntry) CacheEntry {
	entry.Headers = cloneHeader(entry.Headers)
	entry.Body = cloneBytes(entry.Body)
	return entry
}

func cloneHeader(h http.Header) http.Header {
	if h == nil {
		return nil
	}
	return h.Clone()
}

func cloneBytes(b []byte) []byte {
	if b == nil {
		return nil
	}
	return append([]byte(nil), b...)
}

// CacheEntryFromMetadata builds a cache entry from a fetch. archived says
// whether its WARC record reached the archive (see CacheEntry.Archived).
func CacheEntryFromMetadata(cacheKey string, requestURL string, meta PageMetadata, archived bool) CacheEntry {
	return CacheEntry{
		Archived:          archived,
		CacheKey:          cacheKey,
		URL:               requestURL,
		FinalURL:          meta.FinalURL,
		StatusCode:        meta.StatusCode,
		Status:            meta.Status,
		ContentType:       meta.ContentType,
		Headers:           cloneHeader(meta.Headers),
		Body:              cloneBytes(meta.Body),
		BodyBytes:         meta.BodyBytes,
		FetchedAt:         meta.FetchedAt,
		WARCPayloadDigest: meta.WARCPayloadDigest,
	}
}
