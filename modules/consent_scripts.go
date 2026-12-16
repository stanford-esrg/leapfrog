package modules

import (
	"sync"
)

// ConsentScripts gives consent tools' scripts (cookie-banner SDKs such as
// OneTrust or Cookiebot) a long execution-time budget, and bounds how often
// they run so that budget stays affordable.
//
// A consent SDK is a large bundle that does real work before requesting its
// banner, and often cannot finish within the ordinary per-script budget. The
// banner's files only need archiving once per site, so each consent script
// runs with a long budget on only the first consentRunsPerSite pages of a
// site that loads it. A timed-out run does not count, since the banner is
// requested only once the SDK finishes; consentTimeoutsPerSite bounds how
// many timeouts a site may spend.
//
// Consent scripts are recognised by host: those that trackerdb (Ghostery's
// tracker database, see trackerdb.go) files under "consent". Self-hosted
// copies are not recognised. Consent scripts are exempt from SlowScripts,
// since one site's timeout would otherwise sideline an SDK shared by many
// sites. A nil ConsentScripts allows every run.
type ConsentScripts struct {
	mu       sync.Mutex
	runs     map[string]int // site + " " + script key -> runs claimed and not timed out
	timeouts map[string]int // site + " " + script key -> runs that timed out
}

const (
	// consentScriptTimeoutMs replaces the ordinary per-script budget.
	consentScriptTimeoutMs = 8000
	// consentRunsPerSite is how many of a site's pages may run (or be running)
	// each consent script without timing out.
	consentRunsPerSite = 2
	// consentTimeoutsPerSite is how many of a site's runs of a consent
	// script may time out before no more are started.
	consentTimeoutsPerSite = 4
)

// NewConsentScripts returns a ConsentScripts with no runs counted.
func NewConsentScripts() *ConsentScripts {
	return &ConsentScripts{runs: make(map[string]int), timeouts: make(map[string]int)}
}

// isConsentScript reports whether scriptURL is served by a consent tool.
func isConsentScript(scriptURL string) bool {
	return trackerCategoryOf(hostOnly(scriptURL)) == "consent"
}

// Claim reports whether a page at pageURL may run the consent script
// scriptURL, counting the run if so.
func (c *ConsentScripts) Claim(pageURL, scriptURL string) bool {
	if c == nil {
		return true
	}
	key := consentKey(pageURL, scriptURL)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs[key] >= consentRunsPerSite || c.timeouts[key] >= consentTimeoutsPerSite {
		return false
	}
	c.runs[key]++
	return true
}

// TimedOut gives back the run a page at pageURL claimed for scriptURL, which
// ran out of time, so another of the site's pages can try.
func (c *ConsentScripts) TimedOut(pageURL, scriptURL string) {
	if c == nil {
		return
	}
	key := consentKey(pageURL, scriptURL)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runs[key] > 0 {
		c.runs[key]--
	}
	c.timeouts[key]++
}

// consentKey identifies a (site, script) pair. The site is the page's
// registrable domain, so all of a site's subdomains share one count.
func consentKey(pageURL, scriptURL string) string {
	return siteForHost(hostOnly(pageURL)) + " " + scriptSourceKey(scriptURL)
}
