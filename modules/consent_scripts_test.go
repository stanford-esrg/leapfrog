package modules

import (
	"strconv"
	"testing"
)

// A consent script runs on the first few pages of each site that loads it,
// whatever the subdomain, and still on every other site.
func TestConsentScriptsRunOnAFewPagesPerSite(t *testing.T) {
	c := NewConsentScripts()
	const sdk = "https://sdk.privacy-center.org/sdk/abc/modern/sdk.abc.js"
	for i := 0; i < consentRunsPerSite; i++ {
		if !c.Claim("https://www.example.com/page"+strconv.Itoa(i), sdk) {
			t.Fatalf("run %d of %d on a site was refused", i+1, consentRunsPerSite)
		}
	}
	if c.Claim("https://elections.example.com/", sdk) {
		t.Fatalf("a later page of the same site ran it again")
	}
	if !c.Claim("https://example.org/", sdk) {
		t.Fatalf("another site should run the SDK they share")
	}
	if !c.Claim("https://www.example.com/", "https://consent.cookiebot.com/uc.js") {
		t.Fatalf("another consent script on the site should run")
	}
	var none *ConsentScripts
	if !none.Claim("https://www.example.com/", sdk) {
		t.Fatalf("a nil ConsentScripts should let every run through")
	}
}

func TestConsentScriptsAreRecognisedByHost(t *testing.T) {
	for scriptURL, want := range map[string]bool{
		"https://consent.cookiebot.com/uc.js":                                      true,
		"https://cdn.cookielaw.org/scripttemplates/otSDKStub.js":                   true,
		"https://sdk.privacy-center.org/sdk/x/modern/sdk.x.js":                     true,
		"https://cdn.privacy-mgmt.com/unified/wrapperMessagingWithoutDetection.js": true,
		"https://cmp.inmobi.com/tcfv2/cmp2.js":                                     true,
		"https://www.googletagmanager.com/gtm.js":                                  false,
		"https://example.com/app.js":                                               false,
	} {
		if got := isConsentScript(scriptURL); got != want {
			t.Errorf("%s: %v, want %v", scriptURL, got, want)
		}
	}
}

// A run that times out is given back, so a later page of the site tries
// again, up to consentTimeoutsPerSite timeouts.
func TestConsentScriptsGiveBackRunsThatTimedOut(t *testing.T) {
	c := NewConsentScripts()
	const sdk = "https://sdk.privacy-center.org/sdk/abc/modern/sdk.abc.js"
	page := func(i int) string { return "https://example.org/page" + strconv.Itoa(i) }
	for i := 0; i < consentTimeoutsPerSite; i++ {
		if !c.Claim(page(i), sdk) {
			t.Fatalf("attempt %d refused after %d timeouts", i+1, i)
		}
		c.TimedOut(page(i), sdk)
	}
	if c.Claim(page(consentTimeoutsPerSite), sdk) {
		t.Fatalf("still running after %d timeouts", consentTimeoutsPerSite)
	}

	c = NewConsentScripts()
	if !c.Claim(page(0), sdk) || !c.Claim(page(1), sdk) {
		t.Fatalf("the first two runs should be allowed")
	}
	c.TimedOut(page(1), sdk)
	if !c.Claim(page(2), sdk) {
		t.Fatalf("a timed-out run was not given back")
	}
	if c.Claim(page(3), sdk) {
		t.Fatalf("two runs still going or finished should be the limit")
	}
	var none *ConsentScripts
	none.TimedOut(page(0), sdk)
}
