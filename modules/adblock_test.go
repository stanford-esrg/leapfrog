package modules

import "testing"

func TestIsAdOrTracker(t *testing.T) {
	cases := []struct {
		url       string
		initiator string
		want      bool
	}{
		// No initiator: secFetchSite reports "none", which counts as third
		// party, so a seed cannot exempt itself by having no referrer.
		{"https://securepubads.g.doubleclick.net/gampad/ads", "", true},
		{"https://www.googletagmanager.com/gtag/js?id=G-XXXX", "", true},
		{"https://example.com/adservice/foo", "", true},
		{"https://example.com/pixel.gif", "", true},
		{"https://www.example.com/", "", false},
		{"https://cdn.example.com/static/jquery.min.js", "", false},
		{"https://example.com/products/widget", "", false},

		// Third party relative to a real initiator: still blocked.
		{"https://securepubads.g.doubleclick.net/gampad/ads", "https://news.test/a", true},
		{"https://www.googletagmanager.com/gtag/js", "https://news.test/a", true},
	}

	for _, c := range cases {
		if got := IsAdOrTracker(c.url, c.initiator); got != c.want {
			t.Errorf("IsAdOrTracker(%q, %q) = %v, want %v",
				c.url, c.initiator, got, c.want)
		}
	}
}

// The patterns are bare substrings, so they hit unrelated first-party paths;
// this is why matching is restricted to third parties.
func TestIsAdOrTrackerExemptsFirstParty(t *testing.T) {
	cases := []struct {
		name      string
		url       string
		initiator string
		want      bool
	}{
		{
			name:      "shopify collections path is not a /collect beacon",
			url:       "https://shop.example.com/collections/shoes",
			initiator: "https://www.example.com/",
			want:      false,
		},
		{
			name:      "same collections path from a third party stays blocked",
			url:       "https://shop.example.com/collections/shoes",
			initiator: "https://other.test/",
			want:      true,
		},
		{
			name:      "wordpress trackback is not a /track beacon",
			url:       "https://blog.example.com/post/trackback/",
			initiator: "https://blog.example.com/post/",
			want:      false,
		},
		{
			// The path contains "/collect".
			name:      "bbc recipe collection is not a /collect beacon",
			url:       "https://www.bbc.co.uk/food/collections/eggcelent_brunch",
			initiator: "https://www.bbc.co.uk/food",
			want:      false,
		},
		{
			name:      "publisher serving its own analytics bundle is kept",
			url:       "https://www.example.com/analytics/app.js",
			initiator: "https://www.example.com/",
			want:      false,
		},
		{
			name:      "third-party beacon on the same path shape is blocked",
			url:       "https://metrics.vendor.test/analytics/app.js",
			initiator: "https://www.example.com/",
			want:      true,
		},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := IsAdOrTracker(c.url, c.initiator); got != c.want {
				t.Errorf("IsAdOrTracker(%q, %q) = %v, want %v",
					c.url, c.initiator, got, c.want)
			}
		})
	}
}

// First party is same-site, not same-origin: a publisher's CDN subdomain is its
// own infrastructure.
func TestIsAdOrTrackerFirstPartyIsSameSite(t *testing.T) {
	if IsAdOrTracker("https://cdn.example.com/collect/bundle.js", "https://www.example.com/") {
		t.Error("a subdomain of the initiator's site should count as first party")
	}
	if !IsAdOrTracker("https://example.com.evil.test/collect", "https://www.example.com/") {
		t.Error("a lookalike host that merely prefixes the site must stay third party")
	}
}

func TestIsAdOrTrackerDisabled(t *testing.T) {
	original := AdblockEnabled
	AdblockEnabled = false
	t.Cleanup(func() { AdblockEnabled = original })

	if IsAdOrTracker("https://securepubads.g.doubleclick.net/gampad/ads", "https://news.test/") {
		t.Error("AdblockEnabled=false must block nothing")
	}
}
