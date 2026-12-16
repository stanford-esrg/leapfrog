package modules

import (
	"context"
	"fmt"
	"io"
	"leapfrog/modules/jsengine"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	warc "github.com/internetarchive/gowarc"
	"golang.org/x/net/publicsuffix"
)

// FetchDecision is what the crawl does with a candidate URL found on a page:
// skip it, fetch it as a resource, or crawl it as a page.
type FetchDecision string

const (
	DecisionSkip          FetchDecision = "skip"
	DecisionFetchResource FetchDecision = "fetch_resource"
	DecisionCrawlPage     FetchDecision = "crawl_page"
)

// DecideFetch routes a candidate to skip, fetch or crawl, applying
// ShouldFetchResource so a candidate Enqueue would drop is not enqueued. The
// string is the skip reason, for the per-candidate log. This is an early exit;
// Enqueue re-checks.
//
// Links bypass goal filtering on purpose: the crawl expands through them,
// and classifyLinkImportance is structural-only, so filtering them would stop
// the crawl expanding under any goal set lacking structural.
func DecideFetch(candidate FetchCandidate, goals GoalSet) (FetchDecision, string) {
	switch candidate.Kind {
	case CandidateLink:
		return DecisionCrawlPage, ""

	// A frame or form becomes a page task, but the crawl does not rely on
	// either to expand, so both are filterable. Enqueue applies the same rule
	// via goalFilterKind.
	case CandidateFrame, CandidateForm:
		if keep, reason := ShouldFetchResource(candidate, goals); !keep {
			return DecisionSkip, reason
		}
		return DecisionCrawlPage, ""

	case CandidateScript, CandidateStylesheet, CandidateImage, CandidateMedia, CandidateFont, CandidateSubtitle:
		if keep, reason := ShouldFetchResource(candidate, goals); !keep {
			return DecisionSkip, reason
		}
		return DecisionFetchResource, ""

	default:
		return DecisionSkip, "kind=" + string(candidate.Kind) + " is not routable"
	}
}

// MediaRangeBytes bounds how much of a video/audio resource is requested, via
// a Range header; 0 fetches in full. This matches Chrome, which range-requests
// <video> metadata rather than streaming the file. A range is used instead of
// closing the body early because gowarc records http/1.1 responses as they
// come off the wire, so an early close would leave a truncated record. A
// server that ignores Range replies 200 with the whole body, bounded only by
// maxBodyBytes.
var MediaRangeBytes = 2 << 20 // 2 MiB

// PageMetadata is the outcome of one fetch, of a page or a resource, from the
// network or the fetch cache.
type PageMetadata struct {
	// URL is the URL requested; FinalURL, canonicalized, is where the fetch
	// ended up after any redirects.
	URL       string
	FinalURL  string
	ParentURL string

	StatusCode  int
	Status      string
	ContentType string

	// RedirectHops are the URLs the fetch was redirected from on its way to
	// FinalURL, canonicalized, in order; empty when it was not redirected.
	RedirectHops []string

	Headers http.Header

	// Body is the decoded response body; HTML is the same as a string, set
	// only for HTML responses.
	Body      []byte
	HTML      string
	BodyBytes int

	// WARCPayloadDigest is the WARC record's payload digest (a SHA-1 of the
	// payload as recorded), by which identical payloads are deduplicated.
	WARCPayloadDigest string

	FetchedAt time.Time

	// Frameworks are the client-side frameworks the body's fingerprints
	// suggest (see frameworkPossibilities).
	Frameworks []string

	Error  error
	Policy CrawlPolicy

	// FromCache is set when the response came from the fetch cache instead of
	// the network. Such a fetch is archived as a revisit record (headers only,
	// pointing at the original capture's payload), and RevisitError holds any
	// failure to write it.
	FromCache    bool
	CacheKey     string
	RevisitError error

	// Archive is the archival decision this fetch left outstanding: its
	// record is held out of the archive until Resolve is called. Nil when
	// gating is off, for cache hits, or when the record was archived without
	// a decision (see ArchiveGating.Collect). Resolve is nil-safe.
	Archive *ArchiveDecision

	// Truncated reports that the body exceeded maxBodyBytes and Body holds
	// only its start. Such a body is never cached, and on the HTTP2Client
	// path its record is marked WARC-Truncated: length (see
	// registerSyntheticResponse).
	Truncated bool
}

// maxBodyBytes caps how much of a response body is read into memory. On the
// http/1.1 path gowarc writes the full response from the wire, so this only
// bounds the parsing copy; on the HTTP2Client path the record is built from
// this buffer, so longer bodies are stored truncated (see
// PageMetadata.Truncated). A var so tests can lower it.
var maxBodyBytes = 100 * 1024 * 1024

var frameworkPossibilities = map[string]func([]byte) bool{
	"jquery":    fingerprintJQuery,
	"react":     fingerprintReact,
	"angular":   fingerprintAngular,
	"vue":       fingerprintVue,
	"wordpress": fingerprintWP,
}

// DefaultUserAgent is the identity Leapfrog presents when the job's
// user_agent is unset. Many sites serve bot challenges to a non-browser
// identity; set user_agent to a Chrome string to be treated like one.
const DefaultUserAgent = "Leapfrog/1.0"

// UserAgent is the crawl's single identity: HTTP requests, the browser
// fallback and the JS engine's navigator.userAgent. Set once at startup with
// SetUserAgent.
var UserAgent = DefaultUserAgent

// clientHints are the Sec-CH-UA headers derived from UserAgent's Chrome
// version; nil when UserAgent is not Chrome's, since only Chromium sends them.
var clientHints = chromeClientHints(DefaultUserAgent)

var chromeVersionPattern = regexp.MustCompile(`Chrome/(\d+)`)

// chromeClientHints returns the client-hint headers Chrome sends by default
// for user agent ua, or nil if ua is not a Chrome user agent.
func chromeClientHints(ua string) map[string]string {
	m := chromeVersionPattern.FindStringSubmatch(ua)
	if m == nil {
		return nil
	}
	platform := "Linux"
	switch {
	case strings.Contains(ua, "Windows"):
		platform = "Windows"
	case strings.Contains(ua, "Mac OS X"):
		platform = "macOS"
	case strings.Contains(ua, "Android"):
		platform = "Android"
	}
	mobile := "?0"
	if strings.Contains(ua, "Mobile") {
		mobile = "?1"
	}
	return map[string]string{
		"Sec-CH-UA":          fmt.Sprintf(`"Chromium";v="%s", "Google Chrome";v="%s", "Not-A.Brand";v="99"`, m[1], m[1]),
		"Sec-CH-UA-Mobile":   mobile,
		"Sec-CH-UA-Platform": fmt.Sprintf(`"%s"`, platform),
	}
}

// SetUserAgent makes ua the crawl's identity (see UserAgent); ""
// means DefaultUserAgent. Called once, before anything is fetched.
func SetUserAgent(ua string) {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		ua = DefaultUserAgent
	}
	UserAgent = ua
	clientHints = chromeClientHints(ua)
	jsengine.NavigatorUserAgent = ua
}

// ChromeAcceptLanguage is what an en-US Chrome sends, on navigations and
// subresources alike.
const ChromeAcceptLanguage = "en-US,en;q=0.9"

// AcceptLanguage is the crawl's language preference: every request's
// Accept-Language, the browser fallback's locale, and navigator.language(s)
// via jsengine.NavigatorLanguages, so a page's scripts and its server see the
// same client. Omitting the header while navigator.language is set is a
// pairing no browser sends, and bot checks look for it. Set once at startup
// with SetAcceptLanguage.
var AcceptLanguage = ChromeAcceptLanguage

// SetAcceptLanguage makes value the crawl's language preference (see
// AcceptLanguage); "" keeps the default. Called once, before anything is
// fetched.
func SetAcceptLanguage(value string) {
	value = strings.TrimSpace(value)
	tags := languageTags(value)
	if len(tags) == 0 {
		return
	}
	AcceptLanguage = value
	jsengine.NavigatorLanguages = tags
}

// languageTags returns an Accept-Language value's language ranges in order,
// without q-values, as navigator.languages lists them. "*" is left out.
func languageTags(value string) []string {
	var tags []string
	for _, item := range strings.Split(value, ",") {
		tag, _, _ := strings.Cut(item, ";")
		if tag = strings.TrimSpace(tag); tag != "" && tag != "*" {
			tags = append(tags, tag)
		}
	}
	return tags
}

// SetDefaultHeaders gives req the headers of a top-level Chrome navigation,
// for page fetches.
func SetDefaultHeaders(req *http.Request) {
	req.Header.Set("User-Agent", UserAgent)

	req.Header.Set("Accept", "text/html,application/xhtml+xml,application/xml;q=0.9,image/avif,image/webp,image/apng,*/*;q=0.8")
	req.Header.Set("Accept-Language", AcceptLanguage)
	req.Header.Set("Accept-Encoding", "identity")

	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")
	req.Header.Set("Upgrade-Insecure-Requests", "1")

	req.Header.Set("Sec-Fetch-Dest", "document")
	req.Header.Set("Sec-Fetch-Mode", "navigate")
	req.Header.Set("Sec-Fetch-Site", "none")
	req.Header.Set("Sec-Fetch-User", "?1")

	for name, value := range clientHints {
		req.Header.Set(name, value)
	}

	req.Header.Set("DNT", "1")
	req.Header.Set("Sec-GPC", "1")
}

type scriptHeadersKey struct{}

// withScriptHeaders attaches the request headers a page script set on a
// fetch() or XHR; InitPageFetchNoCache sends them over its own.
func withScriptHeaders(ctx context.Context, headers map[string]string) context.Context {
	return context.WithValue(ctx, scriptHeadersKey{}, headers)
}

// forbiddenScriptHeaders are the request headers a browser does not let a
// script set (the Fetch standard's forbidden request-header names, plus
// User-Agent, which Chrome also keeps), so neither does leapfrog.
var forbiddenScriptHeaders = map[string]bool{
	"accept-charset": true, "accept-encoding": true, "access-control-request-headers": true,
	"access-control-request-method": true, "connection": true, "content-length": true,
	"cookie": true, "cookie2": true, "date": true, "dnt": true, "expect": true, "host": true,
	"keep-alive": true, "origin": true, "referer": true, "set-cookie": true, "te": true,
	"trailer": true, "transfer-encoding": true, "upgrade": true, "via": true, "user-agent": true,
}

// applyScriptHeaders sets on req the headers a page script asked for (see
// withScriptHeaders), skipping those a browser would refuse.
func applyScriptHeaders(req *http.Request) {
	headers, _ := req.Context().Value(scriptHeadersKey{}).(map[string]string)
	for name, value := range headers {
		lower := strings.ToLower(strings.TrimSpace(name))
		if lower == "" || forbiddenScriptHeaders[lower] ||
			strings.HasPrefix(lower, "proxy-") || strings.HasPrefix(lower, "sec-") {
			continue
		}
		req.Header.Set(name, value)
	}
}

// SetResourceHeaders gives req the headers Chrome sends when a page at
// parentURL loads a subresource of kind; media requests are also limited to
// MediaRangeBytes.
func SetResourceHeaders(req *http.Request, kind CandidateKind, parentURL string) {
	req.Header.Set("User-Agent", UserAgent)

	req.Header.Set("Accept-Language", AcceptLanguage)
	req.Header.Set("Accept-Encoding", "identity")

	req.Header.Set("Cache-Control", "no-cache")
	req.Header.Set("Pragma", "no-cache")

	if parentURL != "" {
		req.Header.Set("Referer", parentURL)
	}

	req.Header.Set("Sec-Fetch-Site", secFetchSite(req.URL.String(), parentURL))
	req.Header.Set("Sec-Fetch-Mode", "no-cors")

	for name, value := range clientHints {
		req.Header.Set(name, value)
	}

	req.Header.Set("DNT", "1")
	req.Header.Set("Sec-GPC", "1")

	switch kind {
	case CandidateScript:
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Sec-Fetch-Dest", "script")

	case CandidateStylesheet:
		req.Header.Set("Accept", "text/css,*/*;q=0.1")
		req.Header.Set("Sec-Fetch-Dest", "style")

	case CandidateImage:
		req.Header.Set("Accept", "image/avif,image/webp,image/apng,image/svg+xml,image/*,*/*;q=0.8")
		req.Header.Set("Sec-Fetch-Dest", "image")

	case CandidateFont:
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Sec-Fetch-Dest", "font")
		req.Header.Set("Sec-Fetch-Mode", "cors")

	case CandidateMedia:
		req.Header.Set("Accept", "video/webm,video/ogg,video/*;q=0.9,audio/*;q=0.8,*/*;q=0.5")
		req.Header.Set("Sec-Fetch-Dest", "video")
		if MediaRangeBytes > 0 {
			req.Header.Set("Range", fmt.Sprintf("bytes=0-%d", MediaRangeBytes-1))
		}

	default:
		req.Header.Set("Accept", "*/*")
		req.Header.Set("Sec-Fetch-Dest", "empty")
	}
}

// secFetchSite classifies targetURL relative to parentURL as Sec-Fetch-Site
// does (none, same-origin, same-site, cross-site; "site" is eTLD+1). It also
// backs isFirstParty in adblock.go: "none" covers both a missing parent and
// an unparseable URL, and adblock treats both as third party.
func secFetchSite(targetURL string, parentURL string) string {
	if parentURL == "" {
		return "none"
	}

	targetHost := hostOnly(targetURL)
	parentHost := hostOnly(parentURL)

	if targetHost == "" || parentHost == "" {
		return "none"
	}

	if targetHost == parentHost {
		return "same-origin"
	}

	targetSite := siteForHost(targetHost)
	parentSite := siteForHost(parentHost)

	if targetSite != "" && targetSite == parentSite {
		return "same-site"
	}

	return "cross-site"
}

func hostOnly(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func siteForHost(host string) string {
	site, err := publicsuffix.EffectiveTLDPlusOne(host)
	if err != nil {
		return strings.ToLower(host)
	}
	return strings.ToLower(site)
}

// InitPageFetchNoCache performs one GET of seed, bypassing the fetch cache,
// and returns everything the crawl knows about the response. kind selects
// page or subresource headers. gating holds the record out of the archive
// until the response is parsed; nil archives it from inside the request.
func InitPageFetchNoCache(
	ctx context.Context,
	client HTTPDoer,
	seed string,
	kind CandidateKind,
	parentURL string,
	jar http.CookieJar,
	gating *ArchiveGating,
) PageMetadata {
	meta := PageMetadata{
		URL:       seed,
		ParentURL: parentURL,
		CacheKey:  CacheKeyForGET(seed),
		FetchedAt: time.Now(),
	}

	// Use the crawl's context so its deadline cancels an in-flight fetch:
	// the idle-read deadline is re-armed on every read, so nothing else
	// bounds a server trickling a large body.
	req, err := http.NewRequestWithContext(ctx, "GET", seed, nil)
	if err != nil {
		meta.Error = fmt.Errorf("create request: %w", err)
		return meta
	}

	if kind != CandidatePage && kind != "" {
		SetResourceHeaders(req, kind, parentURL)
	} else {
		SetDefaultHeaders(req)
		if parentURL != "" {
			req.Header.Set("Referer", parentURL)
		}
	}
	applyScriptHeaders(req)

	if jar != nil && req.URL != nil {
		for _, cookie := range jar.Cookies(req.URL) {
			req.AddCookie(cookie)
		}
	}

	gate := gating.Begin()
	if gate != nil {
		req = req.WithContext(warc.WithArchiveGate(req.Context(), gate))
	}

	// Asks gowarc for the payload digest its record of this response carries
	// (see warc.PayloadDigestSink). Any other client leaves it empty.
	digestSink := &warc.PayloadDigestSink{}
	req = req.WithContext(warc.WithPayloadDigestSink(req.Context(), digestSink))

	resp, err := client.Do(req)
	if err != nil {
		meta.Error = fmt.Errorf("fetch: %w", err)
		gating.Abandon(gate)
		return meta
	}
	if jar != nil && resp.Request != nil && resp.Request.URL != nil {
		jar.SetCookies(resp.Request.URL, resp.Cookies())
	}
	defer resp.Body.Close()

	// Read one byte past the cap so a body exactly at the limit can be told
	// apart from a truncated one.
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(maxBodyBytes)+1))
	if err != nil {
		meta.Error = fmt.Errorf("read body: %w", err)
		gating.Abandon(gate)
		return meta
	}
	if len(body) > maxBodyBytes {
		body = body[:maxBodyBytes]
		meta.Truncated = true
	}

	// A gated batch is handed over once its connection closes, which closing
	// the body does (keep-alives are disabled). The deferred close would run
	// too late for Collect; closing twice is harmless.
	if gate != nil {
		resp.Body.Close()
	}

	// The raw request URL, not the canonicalised one below: WARC-Target-URI
	// is built from the request as sent, and Collect matches on it exactly.
	requestURL := resp.Request.URL.String()

	finalURL := requestURL
	if canonicalFinal, ok := CanonicalizeURL(finalURL); ok {
		finalURL = canonicalFinal
	}

	meta.FinalURL = finalURL
	for r := resp.Request; r.Response != nil && r.Response.Request != nil; r = r.Response.Request {
		if hop, ok := CanonicalizeURL(r.Response.Request.URL.String()); ok {
			meta.RedirectHops = append([]string{hop}, meta.RedirectHops...)
		}
	}
	meta.StatusCode = resp.StatusCode
	meta.Status = resp.Status
	meta.ContentType = resp.Header.Get("Content-Type")
	meta.Headers = resp.Header.Clone()
	// body is exclusively owned (from io.ReadAll), so it needs no clone.
	meta.Body = body
	meta.BodyBytes = len(body)
	meta.WARCPayloadDigest = warcPayloadDigest(body)

	// gowarc digests the body as transferred, still content-encoded (it forces
	// Accept-Encoding: gzip, deflate), so a revisit keyed on the decoded
	// Body's digest could not be resolved: use gowarc's digest. Only a
	// complete read has one; closing first lets the transport finish the
	// transfer. The HTTP/2 client reports none and builds records from Body,
	// so the digest above already fits it.
	if !meta.Truncated {
		resp.Body.Close()
		if digest := digestSink.Digest(resp.Request.URL.String()); digest != "" {
			meta.WARCPayloadDigest = digest
		}
	}

	if looksLikeHTML(meta.ContentType) {
		meta.Frameworks = determineFrameworks(body)
		meta.HTML = string(body)
	}

	// Archives every redirect hop and leaves the final response outstanding,
	// for the caller to resolve once it has parsed it.
	meta.Archive = gating.Collect(gate, requestURL)

	return meta
}

// metadataFromCache rebuilds a fetch result for requestURL from a cached
// entry, which may have been fetched under a different URL.
func metadataFromCache(requestURL string, cacheKey string, entry CacheEntry) PageMetadata {
	meta := PageMetadata{
		URL:               requestURL,
		FinalURL:          entry.FinalURL,
		StatusCode:        entry.StatusCode,
		Status:            entry.Status,
		ContentType:       entry.ContentType,
		Headers:           cloneHeader(entry.Headers),
		Body:              cloneBytes(entry.Body),
		BodyBytes:         entry.BodyBytes,
		WARCPayloadDigest: entry.WARCPayloadDigest,
		FetchedAt:         time.Now(),
		FromCache:         true,
		CacheKey:          cacheKey,
	}

	if looksLikeHTML(meta.ContentType) {
		meta.Frameworks = determineFrameworks(meta.Body)
		meta.HTML = string(meta.Body)
	}

	return meta
}

func determineFrameworks(body []byte) []string {
	var frameworks []string

	for framework, fingerprintFunc := range frameworkPossibilities {
		if fingerprintFunc(body) {
			frameworks = append(frameworks, framework)
		}
	}

	return frameworks
}

func looksLikeHTML(contentType string) bool {
	contentType = strings.ToLower(contentType)

	return strings.Contains(contentType, "text/html") ||
		strings.Contains(contentType, "application/xhtml+xml")
}

// FetchInitialPages fetches the seed pages with up to workers concurrent
// requests, returning results in seeds' order.
func FetchInitialPages(
	ctx context.Context,
	client HTTPDoer,
	seeds []string,
	workers int,
	jar http.CookieJar,
) []PageMetadata {
	if workers <= 0 {
		workers = 1
	}

	type job struct {
		Index int
		URL   string
	}

	jobs := make(chan job)
	results := make([]PageMetadata, len(seeds))

	var wg sync.WaitGroup

	for workerID := 0; workerID < workers; workerID++ {
		wg.Add(1)

		go func() {
			defer wg.Done()

			for j := range jobs {
				// Seeds are pages, never dropped, so they are fetched ungated.
				results[j.Index] = InitPageFetchNoCache(ctx, client, j.URL, CandidatePage, j.URL, jar, nil)
			}
		}()
	}

	for i, seed := range seeds {
		jobs <- job{
			Index: i,
			URL:   seed,
		}
	}

	close(jobs)
	wg.Wait()

	return results
}
