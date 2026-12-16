package modules

import "testing"

func TestIsCacheableContentType(t *testing.T) {
	cases := []struct {
		contentType string
		want        bool
	}{
		{"application/javascript", true},
		{"text/css", true},
		{"font/woff2", true},
		{"image/png", true},
		{"video/mp4", true},
		{"application/json", true},
		{"text/html; charset=utf-8", false},
		{"application/xhtml+xml", false},
	}

	for _, c := range cases {
		if got := IsCacheableContentType(c.contentType); got != c.want {
			t.Errorf("IsCacheableContentType(%q) = %v, want %v", c.contentType, got, c.want)
		}
	}
}

func TestIsSimilarityEligibleContentType(t *testing.T) {
	cases := []struct {
		contentType string
		want        bool
	}{
		{"application/javascript", true},
		{"text/javascript; charset=utf-8", true},
		{"text/css", true},
		{"font/woff2", true},
		{"font/woff", true},
		{"font/ttf", true},
		{"application/font-woff", true},
		{"application/x-font-ttf", true},
		{"application/vnd.ms-fontobject", true},
		{"text/html; charset=utf-8", false},
		{"image/png", false},
		{"application/json", false},
	}

	for _, c := range cases {
		if got := IsSimilarityEligibleContentType(c.contentType); got != c.want {
			t.Errorf("IsSimilarityEligibleContentType(%q) = %v, want %v", c.contentType, got, c.want)
		}
	}
}

func TestSimilarityKeyRejectsUnversionedOrIneligible(t *testing.T) {
	cases := []struct {
		url    string
		wantOK bool
	}{
		{"https://a.example.com/jquery-3.7.1.min.js", true},
		{"https://a.example.com/opensans-v34.woff2", true},
		{"https://a.example.com/font-v2.eot", true},
		{"https://a.example.com/main.js", false},      // no version marker
		{"https://a.example.com/image-v2.png", false}, // not a similarity-eligible extension
	}

	for _, c := range cases {
		_, gotOK := SimilarityKey(c.url)
		if gotOK != c.wantOK {
			t.Errorf("SimilarityKey(%q) ok = %v, want %v", c.url, gotOK, c.wantOK)
		}
	}
}

func TestSimilarityKeyMatchesFontsAcrossHosts(t *testing.T) {
	k1, ok1 := SimilarityKey("https://a.example.com/fonts/opensans-v34.woff2")
	k2, ok2 := SimilarityKey("https://fonts.gstatic.com/s/opensans-v34.woff2")
	if !ok1 || !ok2 {
		t.Fatalf("expected both font URLs to match, got ok1=%v ok2=%v", ok1, ok2)
	}
	if k1 != k2 {
		t.Errorf("expected same key across hosts, got %q vs %q", k1, k2)
	}
}
