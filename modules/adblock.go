package modules

import "strings"

// adPatterns and trackerPatterns are the fallback layer of ad and tracker
// blocking: lowercase substrings matched against the whole URL of a
// third-party resource whose host trackerdb neither clears nor blocks.
var adPatterns = []string{
	"doubleclick.net", "googlesyndication.com", "googleadservices.com",
	"amazon-adsystem.com", "adnxs.com", "criteo.com", "adservice",
	"/ads/", "/adserver", "gpt.js", "pubads", "/advertising/",
}

var trackerPatterns = []string{
	"google-analytics.com", "googletagmanager.com", "/analytics",
	"/collect", "/beacon", "/track", "/tracking", "/telemetry",
	"/metrics", "/pixel", "segment.io", "mixpanel.com", "hotjar.com",
	"amplitude.com", "facebook.com/tr", "clarity.ms",
}
var AdblockEnabled = true // run-wide; set once at startup, cleared by --disable-adblock

// IsAdOrTracker reports whether rawURL, requested by the page or resource at
// initiatorURL, should be skipped as an ad or tracker.
func IsAdOrTracker(rawURL string, initiatorURL string) bool {
	verdict, _ := adOrTrackerVerdict(rawURL, initiatorURL)
	return verdict
}

// adOrTrackerVerdict is IsAdOrTracker plus the rule that matched (for
// example "trackerdb:advertising" or "pattern:ad"), for the crawl log. It
// blocks nothing while AdblockEnabled is false.
func adOrTrackerVerdict(rawURL string, initiatorURL string) (bool, string) {
	if !AdblockEnabled {
		return false, ""
	}
	return classifyAdOrTracker(rawURL, initiatorURL)
}

// classifyAdOrTracker applies the two layers: trackerdb's categories for the
// host (see trackerdb.go), then the URL patterns above.
func classifyAdOrTracker(rawURL string, initiatorURL string) (bool, string) {
	// Party is decided once, before either layer: neither has any business
	// judging a resource the page served itself.
	if isFirstParty(rawURL, initiatorURL) {
		return false, ""
	}

	host := hostOnly(rawURL)

	// A host run by the same company as the initiator (a publisher's asset
	// domain, say) is treated as first party.
	if trackerSameCompany(host, hostOnly(initiatorURL)) {
		return false, ""
	}

	// Infrastructure (CDNs, media players, consent dialogs) is never blocked,
	// even if a pattern below would match its URL.
	if trackerIsCategory(host, infrastructureCategories) {
		return false, ""
	}
	if trackerIsCategory(host, advertisingCategories) {
		return true, "trackerdb:advertising"
	}
	if trackerIsCategory(host, analyticsCategories) {
		return true, "trackerdb:analytics"
	}

	u := strings.ToLower(rawURL)
	if containsAny(u, adPatterns) {
		return true, "pattern:ad"
	}
	if containsAny(u, trackerPatterns) {
		return true, "pattern:tracker"
	}

	return false, ""
}

// isFirstParty reports whether rawURL is same-origin or same-site with
// initiatorURL. Site, not host: cdn.example.com serving example.com is the
// publisher's own infrastructure.
func isFirstParty(rawURL string, initiatorURL string) bool {
	switch secFetchSite(rawURL, initiatorURL) {
	case "same-origin", "same-site":
		return true
	default:
		return false
	}
}

func containsAny(s string, patterns []string) bool {
	for _, p := range patterns {
		if strings.Contains(s, p) {
			return true
		}
	}
	return false
}
