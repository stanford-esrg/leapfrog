package modules

import (
	"context"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mxschmitt/playwright-go"
	"golang.org/x/net/publicsuffix"
)

// FallbackStats counts page challenges sent to the browser fallback and how
// many it cleared, for progress reporting.
var FallbackStats struct {
	Challenges atomic.Int64
	Solved     atomic.Int64
}

// BrowserClearanceResult is the outcome of loading a challenged page in a
// browser.
type BrowserClearanceResult struct {
	OriginalURL string

	// FinalURL is where the browser ended up, after any redirects.
	FinalURL string

	// Cookies are the browser's cookies at the end, including any clearance
	// cookie the challenge set.
	Cookies []*http.Cookie

	// HTML is the page's rendered markup at the end.
	HTML string

	// Solved reports whether the challenge cleared; Reason explains the
	// outcome, for the log.
	Solved bool
	Reason string
}

// BrowserClearanceProvider gets past a bot challenge (an interstitial that
// checks for a real browser before serving the page) by loading the page in
// a browser. A result that did not clear is not an error.
type BrowserClearanceProvider interface {
	Clear(ctx context.Context, pageURL string) (BrowserClearanceResult, error)
}

// PlaywrightClearanceProvider clears challenges in a shared Chromium driven
// by Playwright, one isolated browser context per attempt.
type PlaywrightClearanceProvider struct {
	UserAgent string

	// Timeout bounds one attempt, counted from when it gets a browser slot.
	Timeout  time.Duration
	Headless bool

	// OnUnavailable, if set, is called once when Chromium cannot be started
	// (Playwright's driver or browser is not installed). Every later Clear
	// returns the same error.
	OnUnavailable func(error)

	// MaxConcurrent bounds how many browser contexts (tabs) solve challenges
	// at once on the shared browser, independent of --workers. Each tab's
	// memory lives outside the Go heap, where GOMEMLIMIT cannot see it.
	// <= 0 defaults to 8.
	MaxConcurrent int

	// MaxHostFailures is how many net failed Clear() attempts (failures minus
	// successes) a host may accumulate before Clear() stops trying it, so one
	// challenge-walled host cannot monopolise the browser slots. <= 0
	// defaults to 5.
	MaxHostFailures int

	semOnce sync.Once
	sem     chan struct{}

	// hostFailures is each host's net failure score (see
	// scoreHostOutcomeLocked).
	hostFailuresMu sync.Mutex
	hostFailures   map[string]int
	hostInFlight   map[string]int // attempts begun and not yet scored

	// pw and browser are a shared Playwright driver and Chromium process,
	// started on the first Clear() call. Each call gets its own isolated
	// BrowserContext. Callers must call Close() on exit.
	initOnce sync.Once
	initErr  error
	pw       *playwright.Playwright
	browser  playwright.Browser
}

// NewPlaywrightClearanceProvider returns a provider with default limits; ""
// means DefaultUserAgent. Chromium is started on first use.
func NewPlaywrightClearanceProvider(userAgent string) *PlaywrightClearanceProvider {
	if strings.TrimSpace(userAgent) == "" {
		userAgent = DefaultUserAgent
	}

	return &PlaywrightClearanceProvider{
		UserAgent:       userAgent,
		Timeout:         45 * time.Second,
		Headless:        true,
		MaxConcurrent:   8,
		MaxHostFailures: 5,
	}
}

func (p *PlaywrightClearanceProvider) semaphore() chan struct{} {
	p.semOnce.Do(func() {
		n := p.MaxConcurrent
		if n <= 0 {
			n = 8
		}
		p.sem = make(chan struct{}, n)
	})
	return p.sem
}

func (p *PlaywrightClearanceProvider) maxHostFailures() int {
	if p.MaxHostFailures <= 0 {
		return 5
	}
	return p.MaxHostFailures
}

// hostCircuitOpen reports whether host's circuit breaker has tripped, i.e. it
// has reached maxHostFailures() net failures. A tripped host stays tripped:
// it gets no further attempts, so it can never earn a success that would
// lower its score.
func (p *PlaywrightClearanceProvider) hostCircuitOpen(host string) bool {
	p.hostFailuresMu.Lock()
	defer p.hostFailuresMu.Unlock()
	return p.hostFailures[host] >= p.maxHostFailures()
}

// claimHostAttempt reserves one of host's remaining attempts, reporting false
// when its net failures plus in-flight attempts already reach
// maxHostFailures(). Counting in-flight attempts limits a host that never
// clears to exactly maxHostFailures() attempts, running or queued.
func (p *PlaywrightClearanceProvider) claimHostAttempt(host string) bool {
	p.hostFailuresMu.Lock()
	defer p.hostFailuresMu.Unlock()
	if p.hostFailures[host]+p.hostInFlight[host] >= p.maxHostFailures() {
		return false
	}
	if p.hostInFlight == nil {
		p.hostInFlight = make(map[string]int)
	}
	p.hostInFlight[host]++
	return true
}

// finishHostAttempt scores an attempt claimHostAttempt reserved.
func (p *PlaywrightClearanceProvider) finishHostAttempt(host string, solved bool) {
	p.hostFailuresMu.Lock()
	defer p.hostFailuresMu.Unlock()
	p.hostInFlight[host]--
	p.scoreHostOutcomeLocked(host, solved)
}

// scoreHostOutcomeLocked adds one to host's score for a failure and takes
// one off, down to zero, for a success. Callers hold hostFailuresMu.
func (p *PlaywrightClearanceProvider) scoreHostOutcomeLocked(host string, solved bool) {
	if p.hostFailures == nil {
		p.hostFailures = make(map[string]int)
	}
	if solved {
		if p.hostFailures[host] > 0 {
			p.hostFailures[host]--
		}
	} else {
		p.hostFailures[host]++
	}
}

// ensureBrowser starts the shared Playwright driver and Chromium on the first
// call. A launch failure is sticky: later calls return the same error.
func (p *PlaywrightClearanceProvider) ensureBrowser() error {
	p.initOnce.Do(func() {
		defer func() {
			if p.initErr != nil && p.OnUnavailable != nil {
				p.OnUnavailable(p.initErr)
			}
		}()
		pw, err := playwright.Run()
		if err != nil {
			p.initErr = fmt.Errorf("start playwright: %w", err)
			return
		}

		browser, err := pw.Chromium.Launch(playwright.BrowserTypeLaunchOptions{
			Headless: playwright.Bool(p.Headless),
		})
		if err != nil {
			pw.Stop()
			p.initErr = fmt.Errorf("launch chromium: %w", err)
			return
		}

		p.pw = pw
		p.browser = browser
	})
	return p.initErr
}

// Close shuts down the shared browser and driver, if started. Callers must
// call it on exit; nothing else will.
func (p *PlaywrightClearanceProvider) Close() error {
	if p.browser != nil {
		if err := p.browser.Close(); err != nil {
			return err
		}
	}
	if p.pw != nil {
		return p.pw.Stop()
	}
	return nil
}

// NewBrowserCookieJar returns a cookie jar that, like a browser, uses the
// public suffix list to decide which domains a cookie may be set for.
func NewBrowserCookieJar() http.CookieJar {
	jar, err := cookiejar.New(&cookiejar.Options{
		PublicSuffixList: publicsuffix.List,
	})
	if err != nil {
		panic(fmt.Sprintf("create cookie jar: %v", err))
	}
	return jar
}

// Clear loads pageURL in a fresh browser context and polls once a second
// until the page no longer looks like a challenge or block page, or the
// Timeout runs out. A host that keeps failing is skipped (see
// hostCircuitOpen).
func (p *PlaywrightClearanceProvider) Clear(
	parentCtx context.Context,
	pageURL string,
) (result BrowserClearanceResult, err error) {
	host := hostOnly(pageURL)

	// Fail fast, before competing for a browser slot, if this host has used
	// up its attempts or has the rest of them running.
	if host != "" {
		if p.hostCircuitOpen(host) {
			return BrowserClearanceResult{
				OriginalURL: pageURL,
				Solved:      false,
				Reason: fmt.Sprintf(
					"circuit breaker: host failed browser fallback %d times, skipping",
					p.maxHostFailures(),
				),
			}, nil
		}
		if !p.claimHostAttempt(host) {
			return BrowserClearanceResult{
				OriginalURL: pageURL,
				Solved:      false,
				Reason:      "circuit breaker: host's remaining browser fallback attempts already running, skipping",
			}, nil
		}
		defer func() { p.finishHostAttempt(host, err == nil && result.Solved) }()
	}

	sem := p.semaphore()
	select {
	case sem <- struct{}{}:
	case <-parentCtx.Done():
		return BrowserClearanceResult{}, parentCtx.Err()
	}
	defer func() { <-sem }()

	// The timeout starts once a slot is acquired, so queueing does not eat
	// into the solving budget.
	timeout := p.Timeout
	if timeout <= 0 {
		timeout = 45 * time.Second
	}

	ctx, cancel := context.WithTimeout(parentCtx, timeout)
	defer cancel()

	if err := p.ensureBrowser(); err != nil {
		return BrowserClearanceResult{}, err
	}

	browserCtx, err := p.browser.NewContext(playwright.BrowserNewContextOptions{
		UserAgent: playwright.String(p.UserAgent),
		// Match the crawl's AcceptLanguage: the locale sets navigator.language
		// and the header is sent whole, as Chrome sends it.
		Locale:            playwright.String(languageTags(AcceptLanguage)[0]),
		ExtraHttpHeaders:  map[string]string{"Accept-Language": AcceptLanguage},
		IgnoreHttpsErrors: playwright.Bool(true),
	})
	if err != nil {
		return BrowserClearanceResult{}, fmt.Errorf("new browser context: %w", err)
	}
	defer browserCtx.Close()

	page, err := browserCtx.NewPage()
	if err != nil {
		return BrowserClearanceResult{}, fmt.Errorf("new page: %w", err)
	}

	// Bound navigation to part of the budget: challenge pages often hold back
	// domcontentloaded, and a slow load must leave the polling loop below
	// time to see the challenge clear.
	navTimeout := 15 * time.Second
	if navTimeout > timeout {
		navTimeout = timeout
	}

	_, gotoErr := page.Goto(pageURL, playwright.PageGotoOptions{
		WaitUntil: playwright.WaitUntilStateDomcontentloaded,
		Timeout:   playwright.Float(float64(navTimeout.Milliseconds())),
	})

	// Challenge flows often navigate or time out during the load. That is not
	// a failure: the loop below inspects the page as it ends up.
	if gotoErr != nil {
		fmt.Fprintf(Stdout, "browser fallback goto warning url=%s err=%v\n", pageURL, gotoErr)
	}

	var lastHTML string

	for {
		html, _ := page.Content()
		lastHTML = html

		currentURL := page.URL()

		// For passive browser challenges, success usually means the challenge
		// markers disappear and the page navigates/reloads to non-challenge HTML.
		if currentURL != "" && !LooksLikeChallengeHTML(html) && !looksLikeBlockPage(html) {
			cookies, err := browserCtx.Cookies()
			if err != nil {
				return BrowserClearanceResult{}, fmt.Errorf("read browser cookies: %w", err)
			}

			return BrowserClearanceResult{
				OriginalURL: pageURL,
				FinalURL:    currentURL,
				Cookies:     ConvertPlaywrightCookies(cookies),
				HTML:        html,
				Solved:      true,
				Reason:      "challenge markers disappeared",
			}, nil
		}

		// Running out of budget is a normal "did not clear" result, not an error.
		select {
		case <-ctx.Done():
			cookies, _ := browserCtx.Cookies()

			return BrowserClearanceResult{
				OriginalURL: pageURL,
				FinalURL:    page.URL(),
				Cookies:     ConvertPlaywrightCookies(cookies),
				HTML:        lastHTML,
				Solved:      false,
				Reason:      "challenge did not clear before timeout",
			}, nil
		case <-time.After(1 * time.Second):
		}
	}
}

// IsChallengeResponse reports whether a response is a bot challenge or block
// page rather than content: by a challenge header (Cloudflare's
// cf-mitigated, AWS WAF's x-amzn-waf-action), by block-page signs with a
// 403/429/503 status, or by challenge markers in any HTML response.
func IsChallengeResponse(meta PageMetadata) bool {
	if meta.Headers != nil {
		if strings.EqualFold(meta.Headers.Get("cf-mitigated"), "challenge") {
			return true
		}
		// AWS WAF's JavaScript challenge, served with status 202.
		if strings.EqualFold(meta.Headers.Get("x-amzn-waf-action"), "challenge") {
			return true
		}
	}

	if meta.StatusCode == 403 || meta.StatusCode == 429 || meta.StatusCode == 503 {
		body := string(meta.Body)
		if LooksLikeChallengeHTML(body) || looksLikeBlockPage(body) || carriesBotDetection(body) {
			return true
		}
	}

	if looksLikeHTML(meta.ContentType) && LooksLikeChallengeHTML(string(meta.Body)) {
		return true
	}

	return false
}

// challengeMarkers are lowercase strings found in challenge pages.
var challengeMarkers = []string{
	// The challenge's own scripts. Not the bare /cdn-cgi/challenge-platform/:
	// Cloudflare also injects scripts/jsd/main.js and scripts/precursor/main.js
	// from there into ordinary pages of sites that use its bot detection.
	"/cdn-cgi/challenge-platform/h/",
	"cf_clearance",
	"cf_chl_",
	"__cf_chl_",
	"challenge-form",
	"checking your browser",
	"just a moment",
	"cf-browser-verification",

	// Non-Cloudflare JS challenge: a hidden auto-submitting form whose
	// solution is computed client-side. js_challenge also counts, as a whole
	// word only; see challengeWordPattern.
	"please wait for verification",

	// AWS WAF's challenge interstitial. Ordinary pages may load AWS WAF's
	// token script too, so only the interstitial's own global counts.
	"window.gokuprops",

	// "turnstile" is deliberately excluded: it also appears in ordinary
	// pages that embed a Turnstile widget.
}

// LooksLikeChallengeHTML reports whether html contains a challenge marker
// (see challengeMarkers and challengeWordPattern).
func LooksLikeChallengeHTML(html string) bool {
	// Truncate before lowercasing to avoid copying a multi-MB body; only the
	// first 256KB is inspected.
	if len(html) > 256*1024 {
		html = html[:256*1024]
	}
	body := strings.ToLower(html)

	for _, marker := range challengeMarkers {
		if strings.Contains(body, marker) {
			return true
		}
	}

	return challengeWordPattern.MatchString(body)
}

// challengeWordPattern matches challenge markers that ordinary pages may
// contain inside longer names, such as feature flags.
var challengeWordPattern = regexp.MustCompile(`(^|[^a-z0-9_])js_challenge($|[^a-z0-9_])`)

// blockPageMarkers are phrases of bot-management block pages that a real
// browser is let past, though they carry no challenge to solve. They are
// checked only with a 403/429/503 status (and on the page the fallback
// loads), since ordinary text may quote them.
var blockPageMarkers = []string{
	// A network-security block page.
	"blocked by network security",

	// Akamai's "Access Denied" page cites its reference on errors.edgesuite.net,
	// usually entity-encoded.
	"errors.edgesuite.net",
	"errors&#46;edgesuite&#46;net",
}

// carriesBotDetection reports whether a page loads Cloudflare's bot-detection
// scripts. Cloudflare injects them into a protected site's ordinary pages
// too, so this counts only with a 403/429/503 status, where it marks the
// site's own block page. It is not a block-page marker: the page the
// fallback loads would never count as cleared.
func carriesBotDetection(html string) bool {
	if len(html) > 256*1024 {
		html = html[:256*1024]
	}
	return strings.Contains(html, "/cdn-cgi/challenge-platform/")
}

// looksLikeBlockPage reports whether html's first 256KB contain a
// blockPageMarkers phrase.
func looksLikeBlockPage(html string) bool {
	if len(html) > 256*1024 {
		html = html[:256*1024]
	}
	body := strings.ToLower(html)
	for _, marker := range blockPageMarkers {
		if strings.Contains(body, marker) {
			return true
		}
	}
	return false
}

// ConvertPlaywrightCookies converts the browser's cookies for a Go cookie jar.
func ConvertPlaywrightCookies(in []playwright.Cookie) []*http.Cookie {
	out := make([]*http.Cookie, 0, len(in))

	for _, c := range in {
		cookie := &http.Cookie{
			Name:     c.Name,
			Value:    c.Value,
			Domain:   c.Domain,
			Path:     c.Path,
			Secure:   c.Secure,
			HttpOnly: c.HttpOnly,
		}

		if cookie.Path == "" {
			cookie.Path = "/"
		}

		// Playwright uses -1 for session cookies.
		if c.Expires > 0 {
			cookie.Expires = time.Unix(int64(c.Expires), 0)
		}

		if c.SameSite != nil {
			switch strings.ToLower(string(*c.SameSite)) {
			case "strict":
				cookie.SameSite = http.SameSiteStrictMode
			case "lax":
				cookie.SameSite = http.SameSiteLaxMode
			case "none":
				cookie.SameSite = http.SameSiteNoneMode
			}
		}

		out = append(out, cookie)
	}

	return out
}

// InstallCookiesInJar stores cookies in jar as if rawURL had set them. A
// cookiejar.Jar silently drops any cookie whose domain does not match rawURL.
func InstallCookiesInJar(
	jar http.CookieJar,
	rawURL string,
	cookies []*http.Cookie,
) error {
	if jar == nil {
		return fmt.Errorf("nil cookie jar")
	}

	if len(cookies) == 0 {
		return nil
	}

	u, err := url.Parse(rawURL)
	if err != nil {
		return err
	}

	if u.Scheme == "" || u.Host == "" {
		return fmt.Errorf("cannot install cookies for invalid url: %s", rawURL)
	}

	jar.SetCookies(u, cookies)
	return nil
}

// TryBrowserClearanceAndRetry handles a page fetch that hit a challenge: it
// has the browser fallback clear it, copies the browser's cookies into the
// fetcher's jar and fetches the page again. If the retry is still
// challenged, it returns the browser-rendered HTML as the page's capture
// instead. On any failure it returns meta unchanged.
func TryBrowserClearanceAndRetry(
	ctx context.Context,
	fetcher *Fetcher,
	task CrawlTask,
	meta PageMetadata,
) PageMetadata {
	if fetcher == nil {
		return meta
	}

	if task.Kind != TaskPage {
		return meta
	}

	if !IsChallengeResponse(meta) {
		return meta
	}

	// Once a host has shown a Cloudflare-style challenge, prefer HTTP/2 (h2)
	// for every subsequent request to it (pages and resources), not just this
	// recovery.
	fetcher.markHostPreferHTTP2(task.URL)

	if fetcher.BrowserFallback == nil {
		fmt.Fprintf(Stdout, "challenge detected but browser fallback disabled url=%s\n", task.URL)
		return meta
	}

	if fetcher.CookieJar == nil {
		fmt.Fprintf(Stdout, "challenge detected but fetcher has no cookie jar url=%s\n", task.URL)
		return meta
	}

	fmt.Fprintf(Stdout, "challenge detected, trying browser fallback url=%s\n", task.URL)
	FallbackStats.Challenges.Add(1)

	// Pass the crawl's context so a worker queued for a browser slot notices
	// the crawl shutting down.
	result, err := fetcher.BrowserFallback.Clear(ctx, task.URL)
	if err != nil {
		fmt.Fprintf(Stdout, "browser fallback error url=%s err=%v\n", task.URL, err)
		return meta
	}

	if !result.Solved {
		fmt.Fprintf(Stdout,
			"browser fallback did not solve url=%s final=%s reason=%s\n",
			task.URL,
			result.FinalURL,
			result.Reason,
		)
		return meta
	}

	// Clearance cookies may be host-only for either the original host or a
	// redirect target (e.g. www -> apex), and cookiejar silently drops
	// cookies that do not domain-match, so install against both URLs.
	if err := InstallCookiesInJar(fetcher.CookieJar, task.URL, result.Cookies); err != nil {
		fmt.Fprintf(Stdout, "install browser cookies failed url=%s err=%v\n", task.URL, err)
		return meta
	}

	if result.FinalURL != "" && result.FinalURL != task.URL {
		if err := InstallCookiesInJar(fetcher.CookieJar, result.FinalURL, result.Cookies); err != nil {
			fmt.Fprintf(Stdout, "install browser cookies failed url=%s err=%v\n", result.FinalURL, err)
			return meta
		}

		// Resources from the redirect target need the same h2 preference:
		// only pages go through TryBrowserClearanceAndRetry.
		fetcher.markHostPreferHTTP2(result.FinalURL)
	}

	FallbackStats.Solved.Add(1)
	fmt.Fprintf(Stdout,
		"browser fallback solved url=%s final=%s cookies=%d; retrying with leapfrog\n",
		task.URL,
		result.FinalURL,
		len(result.Cookies),
	)

	// Retry where the browser ended up. When task.URL redirects (an apex to
	// www, a login wall), the challenged fetch already followed and claimed the
	// target, so a retry of task.URL would stop at the redirect (see
	// StopRedirectsAtCrawledPages) and leave the challenge as the target's
	// capture. Retry over h2: Cloudflare keys partly on the ALPN offer, so h2
	// plus the clearance cookie passes where http/1.1 may not.
	retryURL := task.URL
	if result.FinalURL != "" {
		retryURL = result.FinalURL
	}
	retry := fetcher.FetchViaHTTP2IfPossible(retryURL, CandidatePage, task.ParentURL)
	if retryURL != task.URL {
		// Shaped as a followed redirect from task.URL.
		retry.URL = task.URL
		if hop, ok := CanonicalizeURL(task.URL); ok && !slices.Contains(retry.RedirectHops, hop) {
			retry.RedirectHops = append([]string{hop}, retry.RedirectHops...)
		}
	}

	if IsChallengeResponse(retry) {
		// Still challenged: use the HTML Playwright rendered rather than
		// archiving the challenge page as content.
		fmt.Fprintf(Stdout,
			"still challenged after browser fallback, using browser-rendered HTML url=%s\n",
			task.URL,
		)

		browserMeta := pageMetadataFromBrowserResult(task, result)

		if fetcher.RecordWriter != nil {
			browserMeta.Archive = fetcher.registerSyntheticResponse(browserMeta)
		}

		return browserMeta
	}

	fmt.Fprintf(Stdout, "browser fallback retry succeeded url=%s status=%s\n", task.URL, retry.Status)
	return retry
}

// pageMetadataFromBrowserResult turns the browser-rendered HTML into a fetch
// result. The browser's own status and headers are not available, so it is
// recorded as a 200 text/html response.
func pageMetadataFromBrowserResult(task CrawlTask, result BrowserClearanceResult) PageMetadata {
	finalURL := result.FinalURL
	if canonicalFinal, ok := CanonicalizeURL(finalURL); ok {
		finalURL = canonicalFinal
	}

	body := []byte(result.HTML)

	meta := PageMetadata{
		URL:               task.URL,
		FinalURL:          finalURL,
		ParentURL:         task.ParentURL,
		StatusCode:        200,
		Status:            "200 OK",
		ContentType:       "text/html; charset=UTF-8",
		Headers:           http.Header{},
		Body:              body,
		HTML:              result.HTML,
		BodyBytes:         len(body),
		WARCPayloadDigest: warcPayloadDigest(body),
		FetchedAt:         time.Now(),
		CacheKey:          CacheKeyForGET(task.URL),
		Frameworks:        determineFrameworks(body),
	}

	return meta
}

// syntheticSkippedHeaders are never copied from meta.Headers: meta.Body is
// already decompressed and dechunked, so a Content-Length from
// meta.BodyBytes is emitted instead.
var syntheticSkippedHeaders = map[string]bool{
	"Content-Length":    true,
	"Content-Encoding":  true,
	"Transfer-Encoding": true,
}

// writeSyntheticStatusAndHeaders writes meta's status line, headers and the
// terminating blank line: the head of a WARC response or revisit record.
// Headers are sorted so records built from the same response are identical.
func writeSyntheticStatusAndHeaders(b *strings.Builder, meta PageMetadata) {
	status := meta.Status
	if status == "" {
		if meta.StatusCode != 0 {
			status = strconv.Itoa(meta.StatusCode)
		} else {
			status = "200 OK"
		}
	}

	fmt.Fprintf(b, "HTTP/1.1 %s\r\n", status)

	names := make([]string, 0, len(meta.Headers))
	haveContentType := false

	for name := range meta.Headers {
		canonical := http.CanonicalHeaderKey(name)
		if syntheticSkippedHeaders[canonical] {
			continue
		}
		if canonical == "Content-Type" {
			haveContentType = true
		}
		names = append(names, name)
	}

	sort.Strings(names)

	for _, name := range names {
		for _, value := range meta.Headers[name] {
			fmt.Fprintf(b, "%s: %s\r\n", name, value)
		}
	}

	// Browser-rendered captures have no Headers, only ContentType.
	if !haveContentType && meta.ContentType != "" {
		fmt.Fprintf(b, "Content-Type: %s\r\n", meta.ContentType)
	}

	fmt.Fprintf(b, "Content-Length: %d\r\n", meta.BodyBytes)
	b.WriteString("\r\n")
}

// buildRawHTTPResponse renders meta as a raw HTTP/1.1 response, the content
// of a WARC response record.
func buildRawHTTPResponse(meta PageMetadata) string {
	var b strings.Builder

	writeSyntheticStatusAndHeaders(&b, meta)
	b.Write(meta.Body)

	return b.String()
}

// buildRawRedirectResponse renders a 302 to location, so replay of the
// original URL reaches where the content was captured.
func buildRawRedirectResponse(location string) string {
	var b strings.Builder

	fmt.Fprintf(&b, "HTTP/1.1 302 Found\r\n")
	fmt.Fprintf(&b, "Location: %s\r\n", location)
	b.WriteString("Content-Length: 0\r\n")
	b.WriteString("\r\n")

	return b.String()
}

// buildRawRevisitHeaders renders meta's status line and headers without the
// body, the content of a WARC revisit record. Content-Length still describes
// the referenced payload.
func buildRawRevisitHeaders(meta PageMetadata) string {
	var b strings.Builder

	writeSyntheticStatusAndHeaders(&b, meta)

	return b.String()
}
