package modules

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestFetchCacheStoresACopy(t *testing.T) {
	c := NewMemoryFetchCache()
	body := []byte("body")
	c.Put("GET https://example.com/a.css", CacheEntry{URL: "https://example.com/a.css", Body: body})
	body[0] = 'X' // the caller's slice is not the cache's

	got, ok := c.Get("GET https://example.com/a.css")
	if !ok || string(got.Body) != "body" || got.CacheKey != "GET https://example.com/a.css" {
		t.Fatalf("got %q (%v), key %q", got.Body, ok, got.CacheKey)
	}
	got.Body[0] = 'Y' // nor is what Get returns
	if again, _ := c.Get("GET https://example.com/a.css"); string(again.Body) != "body" {
		t.Fatalf("a Get's copy reached the cache: %q", again.Body)
	}
}

func TestFetchCacheExpires(t *testing.T) {
	c := NewBoundedMemoryFetchCache(MemoryFetchCacheOptions{BaseTTL: 20 * time.Millisecond, MaxTTL: 20 * time.Millisecond})
	c.Put("k", CacheEntry{Body: []byte("x")})
	if _, ok := c.Get("k"); !ok {
		t.Fatalf("a fresh entry should be served")
	}
	time.Sleep(40 * time.Millisecond)
	if _, ok := c.Get("k"); ok {
		t.Fatalf("an expired entry should not be served")
	}
	if c.Len() != 0 {
		t.Fatalf("an expired entry should be dropped once looked up")
	}
}

// The bound holds across shards, and a full shard evicts to make room for a
// new entry.
func TestFetchCacheStaysWithinItsBound(t *testing.T) {
	c := NewBoundedMemoryFetchCache(MemoryFetchCacheOptions{MaxEntries: 2 * fetchCacheShards})
	for i := 0; i < 1000; i++ {
		c.Put(fmt.Sprintf("k%d", i), CacheEntry{Body: []byte("x")})
	}
	if n := c.Len(); n > 2*fetchCacheShards {
		t.Fatalf("cache holds %d entries, over its bound of %d", n, 2*fetchCacheShards)
	}

	one := NewBoundedMemoryFetchCache(MemoryFetchCacheOptions{MaxEntries: 1})
	shard := one.shardFor("hot")
	var same []string
	for i := 0; len(same) < 2; i++ {
		if key := fmt.Sprintf("cold%d", i); one.shardFor(key) == shard {
			same = append(same, key)
		}
	}
	one.Put("hot", CacheEntry{})
	one.Get("hot")
	one.Put(same[0], CacheEntry{}) // evicts hot, the shard's only entry
	if _, ok := one.Get("hot"); ok {
		t.Fatalf("a full shard should evict to make room")
	}
}

func TestFetchCacheFindsSimilarEntries(t *testing.T) {
	c := NewMemoryFetchCache()
	const url = "https://cdn-a.example.com/js/jquery-3.6.0.min.js"
	simKey, ok := SimilarityKey(url)
	if !ok {
		t.Fatalf("expected a similarity key for %s", url)
	}
	c.Put("GET "+url, CacheEntry{URL: url, ContentType: "application/javascript", Body: []byte("jq")})
	got, ok := c.GetSimilar(simKey)
	if !ok || string(got.Body) != "jq" {
		t.Fatalf("GetSimilar: %q (%v)", got.Body, ok)
	}

	expiring := NewBoundedMemoryFetchCache(MemoryFetchCacheOptions{BaseTTL: 10 * time.Millisecond, MaxTTL: 10 * time.Millisecond})
	expiring.Put("GET "+url, CacheEntry{URL: url, ContentType: "application/javascript"})
	time.Sleep(25 * time.Millisecond)
	if _, ok := expiring.GetSimilar(simKey); ok {
		t.Fatalf("an expired entry should not be found by similarity")
	}
	if _, claimed := expiring.shardFor(simKey).bySimilarity[simKey]; claimed {
		t.Fatalf("an expired entry's similarity claim should be forgotten")
	}
}

// Run under -race.
func TestFetchCacheConcurrentUse(t *testing.T) {
	c := NewBoundedMemoryFetchCache(MemoryFetchCacheOptions{MaxEntries: 256})
	var wg sync.WaitGroup
	for w := 0; w < 16; w++ {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := 0; i < 2000; i++ {
				url := fmt.Sprintf("https://cdn.example.com/js/lib%d.min.js", i%300)
				c.Put("GET "+url, CacheEntry{URL: url, ContentType: "application/javascript", Body: []byte{byte(w)}})
				c.Get("GET " + url)
				if key, ok := SimilarityKey(url); ok {
					c.GetSimilar(key)
				}
			}
		}(w)
	}
	wg.Wait()
	if c.Len() > 256 {
		t.Fatalf("cache holds %d entries, over its bound", c.Len())
	}
}
