package modules

import "testing"

func TestHostOfStripsWWW(t *testing.T) {
	cases := []struct {
		url  string
		want string
	}{
		{"https://www.example.com/", "example.com"},
		{"https://example.com/pricing", "example.com"},
		{"https://www.example.edu/about", "example.edu"},
		{"https://en.example.org/wiki/Foo", "en.example.org"},
		{"not a url", ""},
	}

	for _, c := range cases {
		if got := HostOf(c.url); got != c.want {
			t.Errorf("HostOf(%q) = %q, want %q", c.url, got, c.want)
		}
	}
}

func TestAllowsPageTreatsWWWAndApexAsSameSite(t *testing.T) {
	policy := BuildCrawlPolicy("https://www.example.com", ScopeConfig{}, 2, nil)

	if !policy.AllowsPage("https://example.com/pricing", 1) {
		t.Error("AllowsPage should accept the bare-apex form of a www seed's own host")
	}
	if !policy.AllowsPage("https://www.example.com/login", 1) {
		t.Error("AllowsPage should still accept the exact www form")
	}
	if policy.AllowsPage("https://en.example.com/other", 1) {
		t.Error("AllowsPage should still reject an unrelated subdomain")
	}
	if policy.AllowsPage("https://example.com/pricing", 3) {
		t.Error("AllowsPage should still enforce MaxHops regardless of host normalization")
	}
}
