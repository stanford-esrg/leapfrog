package modules

import "testing"

func TestTrackerDBAssetLoads(t *testing.T) {
	meta := TrackerDBMeta()
	if meta == nil {
		t.Fatal("embedded trackerdb asset failed to load")
	}
	if meta["release"] == nil || meta["upstream"] == nil {
		t.Errorf("asset should record its provenance, got %v", meta)
	}

	counts := TrackerDBCounts()
	if counts["advertising"] < 2000 || counts["site_analytics"] < 900 {
		t.Errorf("asset looks truncated: %v", counts)
	}
}

// The walk must stop before the final label. Without that guard a single-label
// blocklist entry would match every host under that TLD.
func TestParentDomainsStopsBeforeTheTLD(t *testing.T) {
	got := parentDomains("a.b.example.com")
	want := []string{"a.b.example.com", "b.example.com", "example.com"}

	if len(got) != len(want) {
		t.Fatalf("parentDomains = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("parentDomains = %v, want %v", got, want)
		}
	}

	if len(parentDomains("com")) != 0 {
		t.Error("a bare TLD must yield nothing")
	}
	if len(parentDomains("")) != 0 {
		t.Error("empty host must yield nothing")
	}
}

// Listed is not the same as blocked: these hosts are in trackerdb as hosting,
// and dropping them would delete the images and scripts sites serve from them.
func TestTrackerDBInfrastructureIsNotAdvertising(t *testing.T) {
	for _, host := range []string{"upload.wikimedia.org", "cdnjs.cloudflare.com"} {
		if trackerIsCategory(host, advertisingCategories) {
			t.Errorf("%s must not be categorised as advertising", host)
		}
	}

	if !trackerIsCategory("upload.wikimedia.org", infrastructureCategories) {
		t.Error("wikimedia should resolve to an infrastructure category")
	}
}

func TestTrackerDBFindsAdvertising(t *testing.T) {
	if !trackerIsCategory("securepubads.g.doubleclick.net", advertisingCategories) {
		t.Error("doubleclick should be categorised as advertising")
	}
	if !trackerIsCategory("www.google-analytics.com", analyticsCategories) {
		t.Error("google-analytics should be categorised as site_analytics")
	}
	if trackerIsCategory("www.example.com", advertisingCategories) {
		t.Error("an unlisted host must not resolve to a category")
	}
}

// A publisher's asset host is often a different registrable domain owned by
// the same company.
func TestTrackerDBSameCompany(t *testing.T) {
	if trackerSameCompany("www.example.com", "www.example.com") {
		t.Error("two unlisted hosts are not siblings, even when identical")
	}

	company := trackerCompanyOf("securepubads.g.doubleclick.net")
	if company == "" {
		t.Fatal("a listed host should carry a company id")
	}
	if !trackerSameCompany("securepubads.g.doubleclick.net", "www.doubleclick.net") {
		t.Error("two hosts under the same listed company should be siblings")
	}
}

// Infrastructure hosts must survive the ad rule even though they are listed,
// and the same-company guard must spare a publisher's own asset domain.
func TestIsAdOrTrackerRespectsTrackerDBCategories(t *testing.T) {
	original := AdblockEnabled
	AdblockEnabled = true
	t.Cleanup(func() { AdblockEnabled = original })

	if IsAdOrTracker("https://upload.wikimedia.org/thumb/a/Foo.png", "https://en.wikipedia.org/wiki/Foo") {
		t.Error("a hosting-categorised CDN must not be dropped as an ad")
	}
	if !IsAdOrTracker("https://securepubads.g.doubleclick.net/gampad/ads", "https://news.test/") {
		t.Error("an advertising-categorised host must still be dropped")
	}
}

// The verdict names which layer matched.
func TestAdOrTrackerVerdictNamesTheLayer(t *testing.T) {
	original := AdblockEnabled
	AdblockEnabled = true
	t.Cleanup(func() { AdblockEnabled = original })

	if _, rule := adOrTrackerVerdict("https://securepubads.g.doubleclick.net/x", "https://news.test/"); rule != "trackerdb:advertising" {
		t.Errorf("rule = %q, want trackerdb:advertising", rule)
	}
	if _, rule := adOrTrackerVerdict("https://www.google-analytics.com/collect", "https://news.test/"); rule != "trackerdb:analytics" {
		t.Errorf("rule = %q, want trackerdb:analytics", rule)
	}

	// An ad path on a third-party host that trackerdb does not list, which
	// only the pattern layer catches.
	if _, rule := adOrTrackerVerdict("https://unlisted.test/ads/leaderboard.js", "https://news.test/"); rule != "pattern:ad" {
		t.Errorf("rule = %q, want pattern:ad", rule)
	}
}

// TrackerDBMeta returns the asset's provenance (test helper).
func TrackerDBMeta() map[string]any {
	table, err := trackerdbLoad()
	if err != nil || table == nil {
		return nil
	}
	return table.meta
}

// TrackerDBCounts returns the asset's per-category entry counts (test helper).
func TrackerDBCounts() map[string]int {
	table, err := trackerdbLoad()
	if err != nil || table == nil {
		return nil
	}
	return table.counts
}
