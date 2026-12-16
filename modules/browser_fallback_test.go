package modules

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPlaywrightClearanceSemaphoreRespectsMaxConcurrent(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxConcurrent: 3}
	sem := p.semaphore()
	if cap(sem) != 3 {
		t.Fatalf("expected semaphore capacity 3, got %d", cap(sem))
	}
	if p.semaphore() != sem {
		t.Fatalf("semaphore() should return the same channel on repeated calls")
	}
}

func TestPlaywrightClearanceSemaphoreDefaultsWhenUnset(t *testing.T) {
	p := &PlaywrightClearanceProvider{}
	sem := p.semaphore()
	if cap(sem) != 8 {
		t.Fatalf("expected default semaphore capacity 8, got %d", cap(sem))
	}
}

func TestPlaywrightClearanceSemaphoreBlocksBeyondCapacity(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxConcurrent: 2}
	sem := p.semaphore()

	sem <- struct{}{}
	sem <- struct{}{}

	select {
	case sem <- struct{}{}:
		t.Fatalf("expected semaphore to block once at capacity")
	default:
	}
}

func TestPlaywrightClearanceCloseIsSafeWithoutEnsureBrowser(t *testing.T) {
	p := &PlaywrightClearanceProvider{}
	if err := p.Close(); err != nil {
		t.Fatalf("Close() on a never-started provider should be a no-op, got %v", err)
	}
}

func TestHostCircuitOpensAfterMaxHostFailures(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 5}

	for i := 0; i < 4; i++ {
		p.recordHostOutcome("example.com", false)
		if p.hostCircuitOpen("example.com") {
			t.Fatalf("circuit should still be closed after %d failures", i+1)
		}
	}

	p.recordHostOutcome("example.com", false)
	if !p.hostCircuitOpen("example.com") {
		t.Fatalf("expected circuit to be open after 5 failures")
	}
}

func TestHostCircuitDefaultsToFiveFailures(t *testing.T) {
	p := &PlaywrightClearanceProvider{}

	for i := 0; i < 4; i++ {
		p.recordHostOutcome("example.com", false)
	}
	if p.hostCircuitOpen("example.com") {
		t.Fatalf("circuit should still be closed after 4 failures with default MaxHostFailures")
	}

	p.recordHostOutcome("example.com", false)
	if !p.hostCircuitOpen("example.com") {
		t.Fatalf("expected circuit to be open after 5 failures with default MaxHostFailures")
	}
}

func TestHostCircuitDecrementsOnSuccess(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 2}

	p.recordHostOutcome("example.com", false)
	p.recordHostOutcome("example.com", true)
	p.recordHostOutcome("example.com", false)

	if p.hostCircuitOpen("example.com") {
		t.Fatalf("net failures is 1 of 2, circuit should still be closed")
	}
}

func TestHostCircuitScoreFloorsAtZero(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 2}

	// Successes must not bank credit against later failures.
	for i := 0; i < 10; i++ {
		p.recordHostOutcome("example.com", true)
	}
	p.recordHostOutcome("example.com", false)
	p.recordHostOutcome("example.com", false)

	if !p.hostCircuitOpen("example.com") {
		t.Fatalf("two failures after any number of successes should trip a max of 2")
	}
}

// A host that fails most challenges must trip the circuit even if occasional
// successes are interleaved, so it cannot starve other hosts of browser slots.
func TestHostCircuitTripsDespiteIntermittentSuccess(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 5}

	// One success in every 16 attempts, interleaved.
	for i := 0; i < 100; i++ {
		p.recordHostOutcome("challenged.example", i%16 == 0)
	}

	if !p.hostCircuitOpen("challenged.example") {
		t.Fatalf("a host failing ~94%% of attempts must trip the circuit")
	}
}

func TestHostCircuitStaysClosedForMostlySolvingHost(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 5}

	// A host that clears most of the time keeps its slots.
	for i := 0; i < 100; i++ {
		p.recordHostOutcome("example.com", i%5 != 0)
	}

	if p.hostCircuitOpen("example.com") {
		t.Fatalf("a host solving 80%% of attempts must not trip")
	}
}

func TestHostCircuitIsPerHost(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 2}

	p.recordHostOutcome("bad.example.com", false)
	p.recordHostOutcome("bad.example.com", false)

	if !p.hostCircuitOpen("bad.example.com") {
		t.Fatalf("expected bad.example.com's circuit to be open")
	}
	if p.hostCircuitOpen("other.example.com") {
		t.Fatalf("other.example.com should be unaffected by bad.example.com's failures")
	}
}

// TestClearRespectsContextCancellationWhileWaitingForSemaphore checks that a
// Clear() queued for a semaphore slot returns when its context is cancelled,
// so workers do not block forever at shutdown.
func TestClearRespectsContextCancellationWhileWaitingForSemaphore(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxConcurrent: 1}
	sem := p.semaphore()
	sem <- struct{}{} // occupy the only slot, simulating another in-flight Clear()
	defer func() { <-sem }()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	done := make(chan struct{})
	var err error
	go func() {
		_, err = p.Clear(ctx, "https://example.com/")
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatalf("Clear did not return promptly after its context was cancelled while waiting for a semaphore slot")
	}

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestClearSkipsHostWithOpenCircuit(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 1}
	p.recordHostOutcome("example.com", false)

	result, err := p.Clear(context.Background(), "https://example.com/some/page")
	if err != nil {
		t.Fatalf("expected no error from the circuit-breaker short-circuit, got %v", err)
	}
	if result.Solved {
		t.Fatalf("expected Solved=false when the circuit breaker skips the attempt")
	}
	if !strings.Contains(result.Reason, "circuit breaker") {
		t.Fatalf("expected Reason to mention the circuit breaker, got %q", result.Reason)
	}
}

// Attempts still running count against the threshold, so a burst of a host's
// challenges cannot all get past it before the first ones fail.
func TestHostAttemptsInFlightCountTowardTheCircuit(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 3}
	for i := 0; i < 3; i++ {
		if !p.claimHostAttempt("challenged.example") {
			t.Fatalf("attempt %d refused below the threshold", i)
		}
	}
	if p.claimHostAttempt("challenged.example") {
		t.Fatalf("a 4th attempt started while 3 were running")
	}
	if !p.claimHostAttempt("other.example.com") {
		t.Fatalf("another host's attempt was refused")
	}

	// One fails: 1 failure + 2 running still fills the threshold.
	p.finishHostAttempt("challenged.example", false)
	if p.claimHostAttempt("challenged.example") {
		t.Fatalf("attempt started with 1 failure and 2 running")
	}
	// One clears, taking the failure back: room for one more.
	p.finishHostAttempt("challenged.example", true)
	if !p.claimHostAttempt("challenged.example") {
		t.Fatalf("attempt refused with 0 failures and 1 running")
	}

	// The rest fail: the circuit opens for good at exactly the threshold.
	p.finishHostAttempt("challenged.example", false)
	p.finishHostAttempt("challenged.example", false)
	if p.hostCircuitOpen("challenged.example") {
		t.Fatalf("circuit open after 2 net failures, threshold 3")
	}
	if !p.claimHostAttempt("challenged.example") {
		t.Fatalf("last attempt refused")
	}
	p.finishHostAttempt("challenged.example", false)
	if !p.hostCircuitOpen("challenged.example") {
		t.Fatalf("circuit closed after 3 net failures")
	}
}

func TestClearSkipsHostWithAttemptsRunning(t *testing.T) {
	p := &PlaywrightClearanceProvider{MaxHostFailures: 1}
	if !p.claimHostAttempt("example.com") {
		t.Fatalf("first attempt refused")
	}

	result, err := p.Clear(context.Background(), "https://example.com/other/page")
	if err != nil || result.Solved {
		t.Fatalf("expected an unsolved skip, got %+v, %v", result, err)
	}
	if !strings.Contains(result.Reason, "already running") {
		t.Fatalf("expected Reason to say the host's attempts are running, got %q", result.Reason)
	}

	// The skip scored nothing: the running attempt clearing leaves room again.
	p.finishHostAttempt("example.com", true)
	if !p.claimHostAttempt("example.com") {
		t.Fatalf("attempt refused after the running one cleared")
	}
}

// headerLines returns the header lines of a raw HTTP/1.1 message in rendered
// order, without http.ReadResponse's canonicalization.
func headerLines(t *testing.T, raw string) []string {
	t.Helper()

	head, _, found := strings.Cut(raw, "\r\n\r\n")
	if !found {
		t.Fatalf("raw message has no header terminator:\n%q", raw)
	}

	lines := strings.Split(head, "\r\n")
	return lines[1:]
}

func countHeader(lines []string, name string) int {
	n := 0
	for _, line := range lines {
		if strings.HasPrefix(line, name+": ") {
			n++
		}
	}
	return n
}

func TestBuildRawHTTPResponseRendersAllHeaders(t *testing.T) {
	meta := PageMetadata{
		Status:      "200 OK",
		StatusCode:  200,
		ContentType: "text/html; charset=utf-8",
		Headers: http.Header{
			"Content-Type":  []string{"text/html; charset=utf-8"},
			"Cache-Control": []string{"max-age=0, private"},
			"Etag":          []string{`W/"abc123"`},
			"Last-Modified": []string{"Wed, 03 Sep 2026 01:00:00 GMT"},
			"Location":      []string{"https://example.com/next"},
			"Link":          []string{"</style.css>; rel=preload"},
		},
		Body:      []byte("<html>hi</html>"),
		BodyBytes: len("<html>hi</html>"),
	}

	raw := buildRawHTTPResponse(meta)
	lines := headerLines(t, raw)

	for _, want := range []string{
		"Cache-Control: max-age=0, private",
		`Etag: W/"abc123"`,
		"Last-Modified: Wed, 03 Sep 2026 01:00:00 GMT",
		"Location: https://example.com/next",
		"Link: </style.css>; rel=preload",
		"Content-Type: text/html; charset=utf-8",
	} {
		found := false
		for _, line := range lines {
			if line == want {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("missing header line %q; got %v", want, lines)
		}
	}
}

func TestBuildRawHTTPResponseKeepsEachValueOfAMultiValuedHeader(t *testing.T) {
	meta := PageMetadata{
		Status:     "200 OK",
		StatusCode: 200,
		Headers: http.Header{
			"Set-Cookie": []string{"a=1; Path=/", "b=2; Path=/; HttpOnly"},
		},
		Body:      []byte("x"),
		BodyBytes: 1,
	}

	lines := headerLines(t, buildRawHTTPResponse(meta))

	if got := countHeader(lines, "Set-Cookie"); got != 2 {
		t.Fatalf("expected 2 Set-Cookie lines, got %d: %v", got, lines)
	}
}

func TestBuildRawHTTPResponseSkipsFramingHeadersAndComputesLength(t *testing.T) {
	body := []byte("decompressed body")

	meta := PageMetadata{
		Status:     "200 OK",
		StatusCode: 200,
		Headers: http.Header{
			// The values a compressing, chunking server sent describe the
			// bytes on the wire, not the body the client handed back.
			"Content-Encoding":  []string{"gzip"},
			"Transfer-Encoding": []string{"chunked"},
			"Content-Length":    []string{"42"},
			"Content-Type":      []string{"text/plain"},
		},
		Body:      body,
		BodyBytes: len(body),
	}

	raw := buildRawHTTPResponse(meta)
	lines := headerLines(t, raw)

	for _, banned := range []string{"Content-Encoding", "Transfer-Encoding"} {
		if countHeader(lines, banned) != 0 {
			t.Errorf("%s should not be rendered; got %v", banned, lines)
		}
	}

	if got := countHeader(lines, "Content-Length"); got != 1 {
		t.Fatalf("expected exactly 1 Content-Length line, got %d: %v", got, lines)
	}

	wantLen := "Content-Length: 17"
	found := false
	for _, line := range lines {
		if line == wantLen {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected %q (computed from BodyBytes), got %v", wantLen, lines)
	}
}

func TestBuildRawHTTPResponseParsesAsAnHTTPResponse(t *testing.T) {
	body := []byte("<html>hello</html>")

	meta := PageMetadata{
		Status:     "200 OK",
		StatusCode: 200,
		Headers: http.Header{
			"Content-Type": []string{"text/html"},
			"Set-Cookie":   []string{"a=1", "b=2"},
			"Server":       []string{"nginx"},
		},
		Body:      body,
		BodyBytes: len(body),
	}

	raw := buildRawHTTPResponse(meta)

	resp, err := http.ReadResponse(bufio.NewReader(strings.NewReader(raw)), nil)
	if err != nil {
		t.Fatalf("ReadResponse failed: %v\nraw:\n%q", err, raw)
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		t.Errorf("status code = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Server"); got != "nginx" {
		t.Errorf("Server = %q, want nginx", got)
	}
	if got := len(resp.Header.Values("Set-Cookie")); got != 2 {
		t.Errorf("Set-Cookie count = %d, want 2", got)
	}
	if resp.ContentLength != int64(len(body)) {
		t.Errorf("ContentLength = %d, want %d", resp.ContentLength, len(body))
	}

	gotBody, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading body: %v", err)
	}
	if string(gotBody) != string(body) {
		t.Errorf("body = %q, want %q", gotBody, body)
	}
}

func TestBuildRawHTTPResponseSuppliesContentTypeWhenHeadersAreEmpty(t *testing.T) {
	// The shape pageMetadataFromBrowserResult produces: no Headers at all,
	// content type carried only as its own field.
	meta := PageMetadata{
		Status:      "200 OK",
		StatusCode:  200,
		ContentType: "text/html; charset=UTF-8",
		Headers:     http.Header{},
		Body:        []byte("<html></html>"),
		BodyBytes:   len("<html></html>"),
	}

	lines := headerLines(t, buildRawHTTPResponse(meta))

	if got := countHeader(lines, "Content-Type"); got != 1 {
		t.Fatalf("expected 1 Content-Type line, got %d: %v", got, lines)
	}

	found := false
	for _, line := range lines {
		if line == "Content-Type: text/html; charset=UTF-8" {
			found = true
		}
	}
	if !found {
		t.Fatalf("Content-Type not rendered from meta.ContentType: %v", lines)
	}
}

func TestBuildRawHTTPResponseDoesNotDuplicateContentType(t *testing.T) {
	meta := PageMetadata{
		Status:      "200 OK",
		StatusCode:  200,
		ContentType: "text/html; charset=utf-8",
		Headers: http.Header{
			"Content-Type": []string{"text/html; charset=utf-8"},
		},
		Body:      []byte("x"),
		BodyBytes: 1,
	}

	lines := headerLines(t, buildRawHTTPResponse(meta))

	if got := countHeader(lines, "Content-Type"); got != 1 {
		t.Fatalf("expected 1 Content-Type line, got %d: %v", got, lines)
	}
}

func TestBuildRawHTTPResponseIsStableAcrossCalls(t *testing.T) {
	meta := PageMetadata{
		Status:     "200 OK",
		StatusCode: 200,
		Headers: http.Header{
			"Server":        []string{"nginx"},
			"Cache-Control": []string{"no-cache"},
			"Etag":          []string{"abc"},
			"Vary":          []string{"Accept-Encoding"},
			"X-Frame":       []string{"DENY"},
			"Date":          []string{"Wed, 03 Sep 2026 01:00:00 GMT"},
		},
		Body:      []byte("x"),
		BodyBytes: 1,
	}

	first := buildRawHTTPResponse(meta)
	for i := 0; i < 50; i++ {
		if got := buildRawHTTPResponse(meta); got != first {
			t.Fatalf("output not stable across calls:\n%q\nvs\n%q", first, got)
		}
	}
}

func TestBuildRawHTTPResponseFallsBackWhenStatusIsEmpty(t *testing.T) {
	withCode := buildRawHTTPResponse(PageMetadata{StatusCode: 404, BodyBytes: 0})
	if !strings.HasPrefix(withCode, "HTTP/1.1 404\r\n") {
		t.Errorf("expected status line from StatusCode, got %q", withCode)
	}

	withNeither := buildRawHTTPResponse(PageMetadata{BodyBytes: 0})
	if !strings.HasPrefix(withNeither, "HTTP/1.1 200 OK\r\n") {
		t.Errorf("expected 200 OK fallback, got %q", withNeither)
	}
}

func TestBuildRawRevisitHeadersRendersHeadersWithoutBody(t *testing.T) {
	body := []byte("the referenced payload")

	meta := PageMetadata{
		Status:     "200 OK",
		StatusCode: 200,
		Headers: http.Header{
			"Content-Type":     []string{"application/javascript"},
			"Etag":             []string{`"v1"`},
			"Content-Encoding": []string{"gzip"},
		},
		Body:      body,
		BodyBytes: len(body),
	}

	raw := buildRawRevisitHeaders(meta)

	if !strings.HasSuffix(raw, "\r\n\r\n") {
		t.Fatalf("revisit headers should end at the header terminator: %q", raw)
	}
	if strings.Contains(raw, string(body)) {
		t.Fatalf("revisit record must not carry the payload: %q", raw)
	}

	lines := headerLines(t, raw)

	if countHeader(lines, "Etag") != 1 {
		t.Errorf("Etag should be preserved: %v", lines)
	}
	if countHeader(lines, "Content-Encoding") != 0 {
		t.Errorf("Content-Encoding should be skipped: %v", lines)
	}

	// The length still describes the payload the revisit refers to, matching
	// the response record it points at.
	found := false
	for _, line := range lines {
		if line == "Content-Length: 22" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected Content-Length: 22 describing the referent payload, got %v", lines)
	}
}

// recordHostOutcome updates host's failure score: a failure adds one, a
// success subtracts one (floored at zero). Decrementing rather than resetting
// keeps a host that mostly clears near zero, while a wall that occasionally
// lets one through still accumulates and trips.
func (p *PlaywrightClearanceProvider) recordHostOutcome(host string, solved bool) {
	p.hostFailuresMu.Lock()
	defer p.hostFailuresMu.Unlock()
	p.scoreHostOutcomeLocked(host, solved)
}

func TestAWSWAFChallengeIsAChallenge(t *testing.T) {
	headers := http.Header{}
	headers.Set("x-amzn-waf-action", "challenge")
	body := `<html><head><script>window.awsWafCookieDomainList = []; window.gokuProps = {"key":"x"};</script>
		<script src="https://1c5c.eb59.us-west-1.token.awswaf.com/1c5c/52b6/cadb/challenge.js"></script></head>
		<body><div id="challenge-container"></div></body></html>`
	meta := PageMetadata{StatusCode: 202, Headers: headers, ContentType: "text/html; charset=UTF-8", Body: []byte(body)}
	if !IsChallengeResponse(meta) {
		t.Fatalf("an AWS WAF challenge (202, x-amzn-waf-action: challenge) is a challenge")
	}
	if !LooksLikeChallengeHTML(body) {
		t.Fatalf("the interstitial's HTML should still read as a challenge once rendered")
	}
	// A real page that only integrates AWS WAF's token script is content.
	real := `<html><head><script src="https://x.token.awswaf.com/x/y/z/jsapi.js"></script></head><body>Shop</body></html>`
	if IsChallengeResponse(PageMetadata{StatusCode: 200, ContentType: "text/html", Body: []byte(real)}) {
		t.Fatalf("a page loading AWS WAF's token script is not a challenge")
	}
}

func TestBlockPageCountsOnlyWithABlockingStatus(t *testing.T) {
	body := `<html><body><h1>You've been blocked by network security.</h1><p>If you think you've been blocked by mistake, file a ticket below.</p></body></html>`
	if !IsChallengeResponse(PageMetadata{StatusCode: 403, ContentType: "text/html", Body: []byte(body)}) {
		t.Fatalf("a network-security 403 block page should go to the browser fallback")
	}
	if IsChallengeResponse(PageMetadata{StatusCode: 200, ContentType: "text/html", Body: []byte(body)}) {
		t.Fatalf("a 200 page quoting the phrase is content")
	}
}

// A Cloudflare-protected site's own block page and Akamai's Access Denied
// page go to the fallback when served with a blocking status. A 200 page
// carrying Cloudflare's scripts is content, and the fallback still counts
// such a page as cleared.
func TestBotManagerBlockPagesGoToTheFallback(t *testing.T) {
	cloudflare := `<html lang="en"><body><p>We detected unusual activity...</p><script>(function(){var a=document.createElement('script');a.src='/cdn-cgi/challenge-platform/scripts/precursor/main.js?ray=a6a9';document.head.appendChild(a);})();</script></body></html>`
	akamai := `<HTML><HEAD><TITLE>Access Denied</TITLE></HEAD><BODY><H1>Access Denied</H1>You don't have permission to access "http&#58;&#47;&#47;www&#46;example&#46;com&#47;" on this server.<P>https&#58;&#47;&#47;errors&#46;edgesuite&#46;net&#47;18</P></BODY></HTML>`
	akamaiPlain := `<html><body>Access Denied. Reference https://errors.edgesuite.net/18.60a7cb17</body></html>`
	for name, body := range map[string]string{"cloudflare": cloudflare, "akamai": akamai, "akamai plain": akamaiPlain} {
		if !IsChallengeResponse(PageMetadata{StatusCode: 403, ContentType: "text/html", Body: []byte(body)}) {
			t.Errorf("%s: a 403 block page should go to the browser fallback", name)
		}
	}
	if IsChallengeResponse(PageMetadata{StatusCode: 200, ContentType: "text/html", Body: []byte(cloudflare)}) {
		t.Errorf("a 200 page carrying Cloudflare's scripts is content")
	}
	if looksLikeBlockPage(cloudflare) || LooksLikeChallengeHTML(cloudflare) {
		t.Errorf("a cleared page carrying Cloudflare's scripts would never count as cleared")
	}
}

// Ordinary pages of sites behind Cloudflare's bot detection carry its
// scripts, and some carry flags with js_challenge inside their names. None of
// that is a challenge, or a page the fallback loads never counts as cleared.
func TestOrdinaryPagesWithBotDetectionScriptsAreNotChallenges(t *testing.T) {
	for name, html := range map[string]string{
		"jsd":       `<html><head><title>Example films</title></head><body><script>(function(){var u='/cdn-cgi/challenge-platform/scripts/jsd/main.js?ray=a6a7';})();</script></body></html>`,
		"precursor": `<html><head><title>Example</title><script src="https://www.example.com/cdn-cgi/challenge-platform/scripts/precursor/main.js?ray=a6a7"></script></head><body>q</body></html>`,
		"flags":     `<html><head><title>Example forum</title></head><body data-flags="forum_js_challenge_referrer_telemetry=x">r</body></html>`,
	} {
		if LooksLikeChallengeHTML(html) {
			t.Errorf("%s: an ordinary page read as a challenge", name)
		}
		if IsChallengeResponse(PageMetadata{StatusCode: 200, ContentType: "text/html", Body: []byte(html)}) {
			t.Errorf("%s: an ordinary 200 page read as a challenge response", name)
		}
	}
	for name, html := range map[string]string{
		"cloudflare": `<html><head><title>Just a moment...</title></head><body><script>window._cf_chl_opt={cvId:'3'};</script><script src="/cdn-cgi/challenge-platform/h/b/orchestrate/chl_page/v1?ray=a6a7"></script></body></html>`,
		"js form":    `<html><body><form id="js_challenge" method="post"><input type="hidden" name="solution"></form></body></html>`,
	} {
		if !LooksLikeChallengeHTML(html) {
			t.Errorf("%s: a challenge page was not recognised", name)
		}
	}
}

// clearedProvider is a BrowserClearanceProvider that returns a fixed result.
type clearedProvider struct{ result BrowserClearanceResult }

func (p clearedProvider) Clear(context.Context, string) (BrowserClearanceResult, error) {
	return p.result, nil
}

// After the browser clears a challenge on a URL that redirects (example.com
// to www.example.com), the challenged fetch has already claimed the redirect
// target. The retry must fetch where the browser ended up, or it stops at the
// redirect and the challenge stays the target's capture.
func TestClearanceRetryFetchesWhereTheBrowserEndedUp(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/www", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/www", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("aws-waf-token"); err != nil {
			w.Header().Set("x-amzn-waf-action", "challenge")
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusAccepted)
			_, _ = w.Write([]byte(`<html><script>window.gokuProps = {};</script></html>`))
			return
		}
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(`<html><body>the real homepage</body></html>`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	env := newGatedFetchEnv(t)
	defer env.finish()
	jar := NewBrowserCookieJar()
	target := server.URL + "/www"
	fetcher := NewFetcher(env.client, nil, nil, nil, jar, clearedProvider{BrowserClearanceResult{
		OriginalURL: server.URL + "/",
		FinalURL:    target,
		Cookies:     []*http.Cookie{{Name: "aws-waf-token", Value: "t", Path: "/"}},
		Solved:      true,
	}})
	queue := NewCrawlQueue(context.Background(), 16)
	StopRedirectsAtCrawledPages(fetcher, queue)

	task := CrawlTask{URL: server.URL + "/", Kind: TaskPage}
	first := fetcher.Fetch(task.URL, CandidatePage, "")
	if !IsChallengeResponse(first) {
		t.Fatalf("setup: the first fetch should end at the challenge, got %d", first.StatusCode)
	}

	got := TryBrowserClearanceAndRetry(context.Background(), fetcher, task, first)
	if got.StatusCode != http.StatusOK || !strings.Contains(string(got.Body), "real homepage") {
		t.Fatalf("retry: status %d body %q; want the real homepage", got.StatusCode, got.Body)
	}
	if want, _ := CanonicalizeURL(target); got.FinalURL != want {
		t.Errorf("FinalURL %q, want %q", got.FinalURL, want)
	}
	if hop, _ := CanonicalizeURL(task.URL); got.URL != task.URL || !slices.Contains(got.RedirectHops, hop) {
		t.Errorf("want a redirect from %s: URL %q hops %v", task.URL, got.URL, got.RedirectHops)
	}
}

// Without Playwright's driver (here: an empty driver directory), Clear fails
// every time and OnUnavailable is told once, so the crawl can warn once.
func TestUnavailableBrowserIsReportedOnce(t *testing.T) {
	t.Setenv("PLAYWRIGHT_DRIVER_PATH", t.TempDir())
	p := NewPlaywrightClearanceProvider("")
	p.MaxHostFailures = 100
	calls := 0
	p.OnUnavailable = func(error) { calls++ }
	defer p.Close()
	for i := 0; i < 3; i++ {
		if _, err := p.Clear(context.Background(), "http://127.0.0.1:1/"); err == nil {
			t.Fatalf("Clear %d succeeded without a browser", i)
		}
	}
	if calls != 1 {
		t.Fatalf("OnUnavailable called %d times, want 1", calls)
	}
}
