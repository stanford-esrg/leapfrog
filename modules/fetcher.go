package modules

import (
	"context"
	"fmt"
	"leapfrog/modules/jsengine"
	"net/http"
	"sync"
	"time"
)

// emptySHA1PayloadDigest is the payload digest of an empty body, excluded
// from dedupe so unrelated empty responses are not chained together.
const emptySHA1PayloadDigest = "sha1:3I42H3S6NNFQ2MSVX7XZKYAYSCX5QBYJ"

// WARCRevisitRecorder archives a fetch-cache hit as a WARC revisit record: a
// headers-only record for currentURL that points at the earlier capture
// holding the same payload, instead of storing the payload again.
type WARCRevisitRecorder interface {
	RecordRevisit(currentURL string, entry CacheEntry) error
}

// NoopRevisitRecorder logs revisits instead of writing them.
type NoopRevisitRecorder struct{}

func (NoopRevisitRecorder) RecordRevisit(currentURL string, entry CacheEntry) error {
	fmt.Fprintf(Stdout,
		"WARC REVISIT current=%s refers_to=%s digest=%s\n",
		currentURL,
		entry.FinalURL,
		entry.WARCPayloadDigest,
	)
	return nil
}

// Fetcher fetches pages and resources for the crawl workers, archiving each
// response. It answers from the fetch cache where it can, and otherwise
// requests through gowarc's WARC-writing client or the HTTP/2 client.
type Fetcher struct {
	// Client is the WARC-writing http/1.1 client (see CreateWARCClient).
	Client HTTPDoer

	// Cache holds non-HTML responses (see shouldStoreInCache), so a later
	// fetch of the same asset is archived as a revisit instead of fetched
	// again. Nil disables it.
	Cache           FetchCache
	RevisitRecorder WARCRevisitRecorder

	// RecordWriter writes records for content obtained outside Client, such
	// as HTTP2Client responses and browser-rendered pages.
	RecordWriter WARCRecordWriter

	// CookieJar holds the crawl's cookies, including those the browser
	// fallback earns by clearing a challenge, so they are sent from then on.
	CookieJar http.CookieJar

	// BrowserFallback loads a challenged page in a real browser (see
	// TryBrowserClearanceAndRetry). Nil disables it.
	BrowserFallback BrowserClearanceProvider

	// HTTP2Client speaks real HTTP/2 with a Chrome-like TLS fingerprint
	// (gowarc's client offers only http/1.1). Fetch tries it first, falling
	// back to Client on error, for hosts that served a challenge. It bypasses
	// gowarc's capture, so responses are written as synthetic records via
	// RecordWriter.
	HTTP2Client HTTPDoer

	// http2Hosts are hosts that served a Cloudflare-style challenge; all
	// later requests to them prefer h2.
	http2HostsMu sync.Mutex
	http2Hosts   map[string]bool

	// Ledger decides which records reach the archive. Synthetic records,
	// which leapfrog builds itself for responses gowarc did not capture
	// (HTTP/2, browser fallback), register with it directly. Nil writes them
	// immediately.
	Ledger *ArchiveLedger

	// Gating holds a resource's WARC record until the response is parsed, so
	// FilterPostparse can decide on it. Nil archives every record at fetch
	// time.
	Gating *ArchiveGating

	// ScriptSources lets an already-fetched external script run on later
	// pages too. Nil runs each script only on the first page that loads it.
	ScriptSources *ScriptSourceCache

	// ScriptPrograms shares compiled external scripts between pages. Nil
	// compiles each run.
	ScriptPrograms *jsengine.ProgramCache

	// SlowScripts lists scripts that exceeded their time budget, so later
	// pages skip them. Nil when each script runs on one page.
	SlowScripts *SlowScripts

	// ConsentScripts bounds how many of each site's pages run a consent
	// tool's script. Nil when each script runs on one page.
	ConsentScripts *ConsentScripts

	// Context is the crawl's; its deadline cancels in-flight fetches. Nil
	// means no deadline.
	Context context.Context

	// JSSlots bounds how many pages run JavaScript at once. Nil is unbounded.
	JSSlots *jsengine.ExecutionSlots

	// Breaker skips hosts that stopped accepting connections. Nil fetches
	// everything.
	Breaker *HostBreaker

	// MediaDownloader extracts embedded media (e.g. YouTube iframes). Nil
	// crawls frame candidates as normal pages.
	MediaDownloader MediaDownloader
}

// NewFetcher returns a Fetcher with the given core parts; the optional
// fields (HTTP2Client, Gating, ScriptSources, ...) are set by the caller.
func NewFetcher(
	client HTTPDoer,
	cache FetchCache,
	revisitRecorder WARCRevisitRecorder,
	recordWriter WARCRecordWriter,
	cookieJar http.CookieJar,
	browserFallback BrowserClearanceProvider,
) *Fetcher {
	return &Fetcher{
		Client:          client,
		Cache:           cache,
		RevisitRecorder: revisitRecorder,
		RecordWriter:    recordWriter,
		CookieJar:       cookieJar,
		BrowserFallback: browserFallback,
	}
}

// context returns Fetcher.Context, or Background when unset.
func (f *Fetcher) context() context.Context {
	if f.Context != nil {
		return f.Context
	}
	return context.Background()
}

// Fetch fetches seed as a candidate of kind referenced from parentURL. It
// serves a cache hit as a revisit, skips hosts the Breaker has set aside,
// tries HTTP2Client first for hosts that served a challenge, and otherwise
// uses Client, gating resources (not pages) for the post-parse filter.
func (f *Fetcher) Fetch(seed string, kind CandidateKind, parentURL string) PageMetadata {
	return f.fetch(seed, kind, parentURL, f.hostPrefersHTTP2(seed), nil)
}

// FetchForScript is Fetch for a page script's fetch() or XHR: it also sends
// the request headers the script set (see applyScriptHeaders). Servers may
// answer such a request differently (OneTrust's geolocation API sends JSON
// for Accept: application/json and JSONP otherwise), so it neither reads nor
// fills the cache.
func (f *Fetcher) FetchForScript(seed string, kind CandidateKind, parentURL string, headers map[string]string) PageMetadata {
	return f.fetch(seed, kind, parentURL, f.hostPrefersHTTP2(seed), headers)
}

// markHostPreferHTTP2 records that rawURL's host hit a Cloudflare-style
// challenge, so future Fetch calls for that host prefer HTTP2Client.
func (f *Fetcher) markHostPreferHTTP2(rawURL string) {
	host := hostOnly(rawURL)
	if host == "" {
		return
	}

	f.http2HostsMu.Lock()
	if f.http2Hosts == nil {
		f.http2Hosts = make(map[string]bool)
	}
	f.http2Hosts[host] = true
	f.http2HostsMu.Unlock()
}

// hostPrefersHTTP2 reports whether rawURL's host has served a challenge (see
// markHostPreferHTTP2).
func (f *Fetcher) hostPrefersHTTP2(rawURL string) bool {
	host := hostOnly(rawURL)
	if host == "" {
		return false
	}

	f.http2HostsMu.Lock()
	defer f.http2HostsMu.Unlock()
	return f.http2Hosts[host]
}

// FetchViaHTTP2IfPossible is Fetch with HTTP2Client tried first regardless
// of host, used to retry a URL that served a Cloudflare-style challenge.
func (f *Fetcher) FetchViaHTTP2IfPossible(seed string, kind CandidateKind, parentURL string) PageMetadata {
	return f.fetch(seed, kind, parentURL, true, nil)
}

// fetch implements Fetch, FetchForScript and FetchViaHTTP2IfPossible. A
// request carrying a script's headers neither reads nor fills the cache.
func (f *Fetcher) fetch(seed string, kind CandidateKind, parentURL string, preferHTTP2 bool, scriptHeaders map[string]string) PageMetadata {
	if f == nil {
		return PageMetadata{
			URL:   seed,
			Error: fmt.Errorf("nil fetcher"),
		}
	}

	cacheKey := CacheKeyForGET(seed)
	ctx := f.context()
	cache := f.Cache
	if len(scriptHeaders) > 0 {
		ctx = withScriptHeaders(ctx, scriptHeaders)
		cache = nil
	}

	if cache != nil {
		if entry, ok := cache.Get(cacheKey); ok {
			meta := metadataFromCache(seed, cacheKey, entry)
			f.recordCacheRevisit(seed, entry, &meta)
			return meta
		}

		// A versioned static asset may already be cached under another URL
		// (e.g. the same library version on another site). A HEAD request
		// confirms the Content-Length matches before treating it as a
		// revisit.
		if simKey, ok := SimilarityKey(seed); ok {
			if candidate, ok := cache.GetSimilar(simKey); ok && candidate.CacheKey != cacheKey {
				if f.verifySimilarByHead(seed, candidate) {
					meta := metadataFromCache(seed, cacheKey, candidate)
					meta.CacheKey = cacheKey
					f.recordCacheRevisit(seed, candidate, &meta)
					return meta
				}
			}
		}
	}

	// Past the cache the host itself has to answer, so only from here does
	// the breaker apply.
	if !f.Breaker.Allow(seed) {
		return PageMetadata{
			URL:      seed,
			CacheKey: cacheKey,
			Error:    fmt.Errorf("fetch %s: %w", seed, ErrHostBackedOff),
		}
	}

	if preferHTTP2 && f.HTTP2Client != nil {
		// Not gated: this client bypasses gowarc, so its record is registered
		// by registerSyntheticResponse instead.
		meta := InitPageFetchNoCache(ctx, f.HTTP2Client, seed, kind, parentURL, f.CookieJar, nil)

		// A challenge over h2 is not content.
		if meta.Error == nil && !IsChallengeResponse(meta) {
			f.Breaker.Record(seed, nil)
			meta.CacheKey = cacheKey

			if f.RecordWriter != nil {
				meta.Archive = f.registerSyntheticResponse(meta)
			}

			if cache != nil {
				f.cacheOnResolve(cacheKey, seed, meta)
			}

			return meta
		}

		// Error or challenge: fall back to the http/1.1 client.
	}

	gating := f.Gating
	if kind == CandidatePage || kind == "" {
		// Pages are never dropped by the post-parse filter, so their records
		// need no gate.
		gating = nil
	}

	meta := InitPageFetchNoCache(ctx, f.Client, seed, kind, parentURL, f.CookieJar, gating)
	meta.CacheKey = cacheKey
	f.Breaker.Record(seed, meta.Error)

	if meta.Error != nil {
		return meta
	}

	if cache != nil {
		f.cacheOnResolve(cacheKey, seed, meta)
	}

	return meta
}

// cacheOnResolve caches a fetched body, recording whether its WARC record
// reached the archive. A pending decision delays the Put, because cache hits
// emit revisits and must not point at a filtered-out capture. Filtered bodies
// are still cached, marked unarchived.
func (f *Fetcher) cacheOnResolve(cacheKey string, requestURL string, meta PageMetadata) {
	if f.Cache == nil || !shouldStoreInCache(meta) {
		return
	}

	if meta.Archive == nil {
		// Ungated: the record was already written.
		f.Cache.Put(cacheKey, CacheEntryFromMetadata(cacheKey, requestURL, meta, true))
		return
	}

	cache := f.Cache
	meta.Archive.OnResolved(func(archived bool) {
		cache.Put(cacheKey, CacheEntryFromMetadata(cacheKey, requestURL, meta, archived))
	})
}

// registerSyntheticResponse registers a WARC record for an HTTP2Client
// response with the ledger. The returned decision must be resolved after
// parsing, like a gated capture; with no ledger the record is written
// immediately. If the content came from a different URL than requested (e.g.
// a challenge cleared by JS navigation), a redirect record for the requested
// URL is always written so replay can follow it.
func (f *Fetcher) registerSyntheticResponse(meta PageMetadata) *ArchiveDecision {
	target := meta.FinalURL
	if target == "" {
		target = meta.URL
	}

	responseHeaders := map[string]string{}
	if meta.ParentURL != "" {
		responseHeaders["WARC-Referer"] = meta.ParentURL
	}
	if meta.Truncated {
		// WARC 1.1 6.5. The stored record stays self-consistent over the
		// fragment so replay works; this header is the only sign of
		// truncation.
		responseHeaders["WARC-Truncated"] = "length"
	}

	decision := f.registerSyntheticPayload(meta, target, responseHeaders)

	if target != meta.URL && meta.URL != "" {
		f.RecordWriter.WriteRecordWithHeaders(
			meta.URL,
			"response",
			"application/http; msgtype=response",
			responseHeaders,
			buildRawRedirectResponse(target),
			nil,
		)
	}

	return decision
}

// registerSyntheticPayload registers a synthetic capture with the ledger as
// a first capture or a revisit, mirroring gowarc's dedupe. Synthetic and
// gated captures never dedupe against each other: gowarc digests the wire
// bytes, which differ from PageMetadata.Body for compressed responses.
func (f *Fetcher) registerSyntheticPayload(
	meta PageMetadata,
	target string,
	headers map[string]string,
) *ArchiveDecision {
	digest := meta.WARCPayloadDigest

	if f.Ledger == nil || digest == "" || digest == emptySHA1PayloadDigest {
		// Nothing to dedupe against and nothing to decide: write it now.
		record := &syntheticRecord{
			writer:  f.RecordWriter,
			meta:    meta,
			target:  target,
			headers: headers,
		}
		_ = record.Submit()
		return nil
	}

	if _, known := f.Ledger.Lookup(digest); known {
		revisit := &syntheticRevisit{
			writer:  f.RecordWriter,
			meta:    meta,
			target:  target,
			headers: headers,
			digest:  digest,
		}

		return f.Ledger.RegisterRevisit(digest, Referent{}, revisit)
	}

	record := &syntheticRecord{
		writer:  f.RecordWriter,
		meta:    meta,
		target:  target,
		headers: headers,
	}

	return f.Ledger.RegisterFirstCapture(digest, record)
}

// recordCacheRevisit records that currentURL served a body already captured
// elsewhere. Nothing is written for an unarchived entry, since the revisit
// would dangle at replay.
func (f *Fetcher) recordCacheRevisit(currentURL string, entry CacheEntry, meta *PageMetadata) {
	if f.RevisitRecorder == nil {
		return
	}

	if !entry.Archived {
		return
	}

	if err := f.RevisitRecorder.RecordRevisit(currentURL, entry); err != nil {
		meta.RevisitError = fmt.Errorf("record revisit: %w", err)
	}
}

// similarityProbeClient sends verifySimilarByHead's HEAD requests. It is a
// plain client so probes leave no records in the archive.
var similarityProbeClient = &http.Client{Timeout: 10 * time.Second}

// verifySimilarByHead reports whether a HEAD of rawURL returns candidate's
// Content-Length. Together with the SimilarityKey match this is strong, not
// conclusive, evidence of identical content.
func (f *Fetcher) verifySimilarByHead(rawURL string, candidate CacheEntry) bool {
	if candidate.BodyBytes <= 0 {
		return false
	}

	req, err := http.NewRequest("HEAD", rawURL, nil)
	if err != nil {
		return false
	}
	SetDefaultHeaders(req)

	resp, err := similarityProbeClient.Do(req)
	if err != nil {
		return false
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return false
	}

	return resp.ContentLength == int64(candidate.BodyBytes)
}

// shouldStoreInCache decides which responses Fetcher.Cache stores. HTML pages
// are excluded (high volume, little reuse); shared assets are kept.
func shouldStoreInCache(meta PageMetadata) bool {
	if meta.Error != nil {
		return false
	}

	// Cache hits carry no truncation flag, so a fragment would be served as
	// a complete resource.
	if meta.Truncated {
		return false
	}

	if meta.StatusCode == 0 {
		return false
	}

	if IsChallengeResponse(meta) {
		return false
	}

	return IsCacheableContentType(meta.ContentType)
}
