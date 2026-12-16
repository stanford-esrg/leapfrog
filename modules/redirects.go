package modules

import (
	"errors"
	"net/http"
	"sync/atomic"

	warc "github.com/internetarchive/gowarc"
)

// redirectsStopped counts page fetches that ended at a redirect to a page the
// crawl had already queued or crawled.
var redirectsStopped atomic.Int64

// RedirectsStopped is how many page fetches StopRedirectsAtCrawledPages ended.
func RedirectsStopped() int64 { return redirectsStopped.Load() }

// StopRedirectsAtCrawledPages makes a page fetch stop at a redirect to a page
// the crawl has already queued or crawled: the redirect is archived and the
// page is not fetched again. Replay serves a URL's latest capture, so a later
// re-capture (with different cookies, e.g. a mobile-layout switch) would
// replace the first. Targets already in the request's own chain are still
// followed, and only navigations are affected. Applies to both of the
// fetcher's clients.
func StopRedirectsAtCrawledPages(fetcher *Fetcher, queue *CrawlQueue) {
	check := stopAtCrawledPages(queue)
	if client, ok := fetcher.Client.(*warc.CustomHTTPClient); ok {
		client.CheckRedirect = check
	}
	if client, ok := fetcher.HTTP2Client.(*HTTP2Client); ok {
		client.httpClient.CheckRedirect = check
	}
}

// stopAtCrawledPages returns the CheckRedirect function behind
// StopRedirectsAtCrawledPages. Like net/http's default, it gives up after
// 10 redirects.
func stopAtCrawledPages(queue *CrawlQueue) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		// via[0] is the original request; only page navigations carry
		// Sec-Fetch-Mode: navigate (see SetDefaultHeaders).
		if via[0].Header.Get("Sec-Fetch-Mode") != "navigate" {
			return nil
		}
		target, ok := CanonicalizeURL(req.URL.String())
		if !ok {
			return nil
		}
		for _, hop := range via {
			if c, ok := CanonicalizeURL(hop.URL.String()); ok && c == target {
				return nil
			}
		}
		// The first fetch to reach an unseen target claims and follows it.
		if queue.ClaimPage(target) {
			return nil
		}
		redirectsStopped.Add(1)
		return http.ErrUseLastResponse
	}
}

// isRedirectStatus reports whether a fetch ended at an unfollowed redirect
// with a Location, i.e. one StopRedirectsAtCrawledPages stopped.
func isRedirectStatus(meta PageMetadata) bool {
	switch meta.StatusCode {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther,
		http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return meta.Headers.Get("Location") != ""
	}
	return false
}
