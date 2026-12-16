package modules

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRecordWriter captures what the synthetic wrappers wrote.
type fakeRecordWriter struct {
	mu      sync.Mutex
	written []writtenRecord
}

type writtenRecord struct {
	targetURI   string
	warcType    string
	contentType string
	headers     map[string]string
	payload     string
}

func (f *fakeRecordWriter) WriteRecord(targetURI, warcType, contentType, payload string, reader io.Reader) {
	f.WriteRecordWithHeaders(targetURI, warcType, contentType, nil, payload, reader)
}

func (f *fakeRecordWriter) WriteRecordWithHeaders(
	targetURI, warcType, contentType string,
	headers map[string]string,
	payload string,
	reader io.Reader,
) {
	if payload == "" && reader != nil {
		body, _ := io.ReadAll(reader)
		payload = string(body)
	}

	copied := map[string]string{}
	for k, v := range headers {
		copied[k] = v
	}

	f.mu.Lock()
	defer f.mu.Unlock()
	f.written = append(f.written, writtenRecord{targetURI, warcType, contentType, copied, payload})
}

func (f *fakeRecordWriter) records() []writtenRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]writtenRecord(nil), f.written...)
}

func (f *fakeRecordWriter) byType(warcType string) []writtenRecord {
	var out []writtenRecord
	for _, r := range f.records() {
		if r.warcType == warcType {
			out = append(out, r)
		}
	}
	return out
}

func syntheticMeta(url, body string) PageMetadata {
	return PageMetadata{
		URL:               url,
		FinalURL:          url,
		StatusCode:        200,
		Status:            "200 OK",
		ContentType:       "application/javascript",
		Headers:           http.Header{"Content-Type": []string{"application/javascript"}},
		Body:              []byte(body),
		BodyBytes:         len(body),
		WARCPayloadDigest: warcPayloadDigest([]byte(body)),
		FetchedAt:         time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC),
		CacheKey:          CacheKeyForGET(url),
	}
}

func newSyntheticFetcher(t *testing.T, writer WARCRecordWriter, cache FetchCache) (*Fetcher, *ArchiveLedger) {
	t.Helper()

	ledger := NewArchiveLedger(0)
	ledger.OnError = func(err error) { t.Logf("ledger error: %v", err) }

	return &Fetcher{
		RecordWriter: writer,
		Ledger:       ledger,
		Cache:        cache,
	}, ledger
}

// ---------- synthetic records go through the ledger ----------

func TestSyntheticResponseIsHeldUntilResolved(t *testing.T) {
	writer := &fakeRecordWriter{}
	fetcher, _ := newSyntheticFetcher(t, writer, nil)

	meta := syntheticMeta("https://a.example/app.js", "console.log(1)")

	decision := fetcher.registerSyntheticResponse(meta)
	if decision == nil {
		t.Fatal("synthetic response left no decision outstanding")
	}
	if len(writer.records()) != 0 {
		t.Fatalf("wrote %d records before the verdict", len(writer.records()))
	}

	decision.Resolve(true)

	responses := writer.byType("response")
	if len(responses) != 1 {
		t.Fatalf("wrote %d response records, want 1", len(responses))
	}
	if responses[0].targetURI != "https://a.example/app.js" {
		t.Errorf("target = %q", responses[0].targetURI)
	}
	if !strings.HasSuffix(responses[0].payload, "console.log(1)") {
		t.Errorf("payload = %q", responses[0].payload)
	}
}

func TestSyntheticResponseIsNeverWrittenWhenDropped(t *testing.T) {
	writer := &fakeRecordWriter{}
	fetcher, ledger := newSyntheticFetcher(t, writer, nil)

	meta := syntheticMeta("https://a.example/app.js", "console.log(1)")

	fetcher.registerSyntheticResponse(meta).Resolve(false)
	ledger.FlushPending(true)

	if got := len(writer.records()); got != 0 {
		t.Errorf("wrote %d records for a dropped capture: %+v", got, writer.records())
	}
}

func TestSyntheticRedirectRecordIsWrittenUnconditionally(t *testing.T) {
	writer := &fakeRecordWriter{}
	fetcher, ledger := newSyntheticFetcher(t, writer, nil)

	meta := syntheticMeta("https://a.example/asked", "console.log(1)")
	meta.FinalURL = "https://a.example/actual"

	// Replay needs the redirect to follow the chain, so it is written even
	// though the response it points at is dropped.
	fetcher.registerSyntheticResponse(meta).Resolve(false)
	ledger.FlushPending(true)

	records := writer.records()
	if len(records) != 1 {
		t.Fatalf("wrote %d records, want just the redirect: %+v", len(records), records)
	}
	if records[0].targetURI != "https://a.example/asked" {
		t.Errorf("redirect target = %q", records[0].targetURI)
	}
	if !strings.Contains(records[0].payload, "302 Found") {
		t.Errorf("redirect payload = %q", records[0].payload)
	}
}

func TestSyntheticResponseIsWrittenImmediatelyWithoutALedger(t *testing.T) {
	writer := &fakeRecordWriter{}
	fetcher := &Fetcher{RecordWriter: writer}

	meta := syntheticMeta("https://a.example/app.js", "console.log(1)")

	if decision := fetcher.registerSyntheticResponse(meta); decision != nil {
		t.Error("no ledger should mean no outstanding decision")
	}
	if len(writer.byType("response")) != 1 {
		t.Errorf("expected the record to be written immediately: %+v", writer.records())
	}
}

func TestSyntheticCaptureOfAnEmptyBodyIsNotDeduped(t *testing.T) {
	writer := &fakeRecordWriter{}
	fetcher, _ := newSyntheticFetcher(t, writer, nil)

	meta := syntheticMeta("https://a.example/empty.js", "")

	// An empty payload digest would chain unrelated empty responses together.
	if decision := fetcher.registerSyntheticResponse(meta); decision != nil {
		t.Error("an empty payload should not be registered for dedupe")
	}
	if len(writer.byType("response")) != 1 {
		t.Errorf("expected an immediate write: %+v", writer.records())
	}
}

// ---------- the ledger is the only dedupe authority ----------

func TestSecondSyntheticCaptureOfTheSamePayloadBecomesARevisit(t *testing.T) {
	writer := &fakeRecordWriter{}
	fetcher, _ := newSyntheticFetcher(t, writer, nil)

	body := "shared payload"

	first := syntheticMeta("https://a.example/one.js", body)
	fetcher.registerSyntheticResponse(first).Resolve(true)

	second := syntheticMeta("https://b.example/two.js", body)
	decision := fetcher.registerSyntheticResponse(second)
	if decision == nil {
		t.Fatal("second capture left no decision")
	}

	// A revisit whose referent was kept is written whatever its own verdict.
	decision.Resolve(false)

	revisits := writer.byType("revisit")
	if len(revisits) != 1 {
		t.Fatalf("wrote %d revisit records, want 1: %+v", len(revisits), writer.records())
	}
	if got := revisits[0].headers["WARC-Refers-To-Target-URI"]; got != "https://a.example/one.js" {
		t.Errorf("revisit refers to %q, want the first capture", got)
	}
	if got := revisits[0].headers["WARC-Profile"]; got != revisitProfileIdenticalPayload {
		t.Errorf("WARC-Profile = %q", got)
	}
}

func TestSyntheticRevisitIsPromotedWhenItsReferentWasDropped(t *testing.T) {
	writer := &fakeRecordWriter{}
	fetcher, _ := newSyntheticFetcher(t, writer, nil)

	body := "shared payload"

	first := syntheticMeta("https://a.example/one.js", body)
	fetcher.registerSyntheticResponse(first).Resolve(false)

	second := syntheticMeta("https://b.example/two.js", body)
	fetcher.registerSyntheticResponse(second).Resolve(true)

	responses := writer.byType("response")
	if len(responses) != 1 {
		t.Fatalf("wrote %d response records, want the promoted one: %+v", len(responses), writer.records())
	}
	if responses[0].targetURI != "https://b.example/two.js" {
		t.Errorf("promoted record target = %q", responses[0].targetURI)
	}

	// The promoted record has to be a well-formed response carrying the body.
	resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(responses[0].payload)), nil)
	if err != nil {
		t.Fatalf("promoted record is not a valid HTTP response: %s\n%q", err, responses[0].payload)
	}
	defer resp.Body.Close()

	if resp.ContentLength != int64(len(body)) {
		t.Errorf("Content-Length = %d, want %d", resp.ContentLength, len(body))
	}
	got, _ := io.ReadAll(resp.Body)
	if string(got) != body {
		t.Errorf("promoted body = %q, want %q", got, body)
	}
}

// ---------- cache entries agree with the archive ----------

// recordingRevisitRecorder counts the revisit records a cache hit asked for.
type recordingRevisitRecorder struct {
	mu    sync.Mutex
	calls []string
}

func (r *recordingRevisitRecorder) RecordRevisit(currentURL string, entry CacheEntry) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, currentURL)
	return nil
}

func (r *recordingRevisitRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

func TestCacheHitEmitsARevisitOnlyForAnArchivedEntry(t *testing.T) {
	for _, archived := range []bool{true, false} {
		name := "dropped"
		if archived {
			name = "archived"
		}

		t.Run(name, func(t *testing.T) {
			recorder := &recordingRevisitRecorder{}
			cache := NewMemoryFetchCache()

			fetcher := &Fetcher{Cache: cache, RevisitRecorder: recorder}

			url := "https://a.example/app.js"
			meta := syntheticMeta(url, "console.log(1)")
			key := CacheKeyForGET(url)
			cache.Put(key, CacheEntryFromMetadata(key, url, meta, archived))

			result := fetcher.Fetch(url, CandidateScript, "")
			if !result.FromCache {
				t.Fatal("expected a cache hit")
			}
			if string(result.Body) != "console.log(1)" {
				t.Errorf("cache hit must still serve the body, got %q", result.Body)
			}

			want := 0
			if archived {
				want = 1
			}
			if got := recorder.count(); got != want {
				t.Errorf("revisit records = %d, want %d", got, want)
			}
		})
	}
}

func TestGatedFetchCachesOnlyOnceTheVerdictIsKnown(t *testing.T) {
	writer := &fakeRecordWriter{}
	cache := NewMemoryFetchCache()
	fetcher, _ := newSyntheticFetcher(t, writer, cache)

	url := "https://a.example/app.js"
	key := CacheKeyForGET(url)
	meta := syntheticMeta(url, "console.log(1)")
	meta.Archive = fetcher.registerSyntheticResponse(meta)

	fetcher.cacheOnResolve(key, url, meta)

	if _, ok := cache.Get(key); ok {
		t.Fatal("a body must not be cached while its archival decision is outstanding")
	}

	meta.Archive.Resolve(true)

	entry, ok := cache.Get(key)
	if !ok {
		t.Fatal("body was not cached after being archived")
	}
	if !entry.Archived {
		t.Error("entry should be marked archived")
	}
}

func TestDroppedFetchIsStillCachedButMarkedUnarchived(t *testing.T) {
	writer := &fakeRecordWriter{}
	cache := NewMemoryFetchCache()
	fetcher, ledger := newSyntheticFetcher(t, writer, cache)

	url := "https://a.example/app.js"
	key := CacheKeyForGET(url)
	meta := syntheticMeta(url, "console.log(1)")
	meta.Archive = fetcher.registerSyntheticResponse(meta)

	fetcher.cacheOnResolve(key, url, meta)
	meta.Archive.Resolve(false)
	ledger.FlushPending(true)

	entry, ok := cache.Get(key)
	if !ok {
		t.Fatal("a filtered body should still be cached, so it is not refetched")
	}
	if entry.Archived {
		t.Error("entry must not claim to be archived")
	}
	if string(entry.Body) != "console.log(1)" {
		t.Errorf("cached body = %q", entry.Body)
	}
}

func TestUngatedFetchCachesAsArchivedImmediately(t *testing.T) {
	cache := NewMemoryFetchCache()
	fetcher := &Fetcher{Cache: cache}

	url := "https://a.example/app.js"
	key := CacheKeyForGET(url)
	meta := syntheticMeta(url, "console.log(1)")

	fetcher.cacheOnResolve(key, url, meta)

	entry, ok := cache.Get(key)
	if !ok {
		t.Fatal("an ungated fetch should cache immediately")
	}
	if !entry.Archived {
		t.Error("an ungated fetch writes its record from inside the request, so it is archived")
	}
}

func TestLedgerAndGatingShareOneDedupeAuthority(t *testing.T) {
	// Synthetic and gated captures share one ledger, so each is visible to the
	// other's Lookup.
	writer := &fakeRecordWriter{}
	fetcher, ledger := newSyntheticFetcher(t, writer, nil)

	_ = NewArchiveGating(context.Background(), ledger, &fakeArchiver{}, t.TempDir(), 2)

	meta := syntheticMeta("https://a.example/one.js", "shared")
	fetcher.registerSyntheticResponse(meta).Resolve(true)

	if _, known := ledger.Lookup(meta.WARCPayloadDigest); !known {
		t.Error("a synthetic capture should be visible in the shared ledger")
	}
}
