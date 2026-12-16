package modules

import "testing"

func TestIsFeedContentType(t *testing.T) {
	cases := map[string]bool{
		"application/rss+xml; charset=utf-8": true,
		"application/atom+xml":               true,
		"application/xml":                    true,
		"text/xml; charset=utf-8":            true,
		"text/html":                          false,
		"application/json":                   false,
	}
	for ct, want := range cases {
		if got := IsFeedContentType(ct); got != want {
			t.Errorf("IsFeedContentType(%q) = %v, want %v", ct, got, want)
		}
	}
}

func TestExtractFeedCandidatesRSS(t *testing.T) {
	feed := `<?xml version="1.0"?>
	<rss version="2.0" xmlns:media="http://search.yahoo.com/mrss/">
		<channel>
			<item>
				<link>https://example.com/article-1</link>
				<enclosure url="https://example.com/podcast.mp3" type="audio/mpeg"/>
				<media:thumbnail url="https://example.com/thumb-1.jpg"/>
			</item>
			<item>
				<link>https://example.com/article-2</link>
				<description>&lt;p&gt;See &lt;img src="https://example.com/inline.jpg"&gt;&lt;/p&gt;</description>
			</item>
		</channel>
	</rss>`

	candidates := ExtractFeedCandidates("https://example.com/feed.xml", feed)

	want := map[string]CandidateKind{
		"https://example.com/article-1":   CandidateLink,
		"https://example.com/article-2":   CandidateLink,
		"https://example.com/podcast.mp3": CandidateMedia,
		"https://example.com/thumb-1.jpg": CandidateImage,
		"https://example.com/inline.jpg":  CandidateImage,
	}

	for url, kind := range want {
		c := findCandidate(candidates, url)
		if c == nil {
			t.Fatalf("expected candidate for %s, got %+v", url, candidates)
		}
		if c.Kind != kind {
			t.Errorf("%s: expected kind %s, got %s", url, kind, c.Kind)
		}
	}
}

func TestExtractFeedCandidatesAtom(t *testing.T) {
	feed := `<?xml version="1.0"?>
	<feed xmlns="http://www.w3.org/2005/Atom">
		<entry>
			<title>Entry one</title>
			<link rel="alternate" href="https://example.com/entry-1"/>
			<link rel="self" href="https://example.com/feed.xml?entry=1"/>
		</entry>
	</feed>`

	candidates := ExtractFeedCandidates("https://example.com/feed.xml", feed)

	c := findCandidate(candidates, "https://example.com/entry-1")
	if c == nil {
		t.Fatalf("expected candidate for the alternate link, got %+v", candidates)
	}
	if c.Kind != CandidateLink {
		t.Errorf("expected CandidateLink, got %s", c.Kind)
	}

	if findCandidate(candidates, "https://example.com/feed.xml?entry=1") != nil {
		t.Errorf("rel=self link should not be treated as an article link")
	}
}

func TestExtractFeedCandidatesInvalidXMLReturnsNil(t *testing.T) {
	candidates := ExtractFeedCandidates("https://example.com/feed.xml", "not xml at all { }")
	if candidates != nil {
		t.Fatalf("expected nil candidates for unparseable input, got %+v", candidates)
	}
}

func TestEnclosureKindClassifiesByExtension(t *testing.T) {
	if enclosureKind("https://example.com/cover.jpg") != CandidateImage {
		t.Errorf("expected .jpg enclosure to be CandidateImage")
	}
	if enclosureKind("https://example.com/episode.mp3") != CandidateMedia {
		t.Errorf("expected .mp3 enclosure to be CandidateMedia")
	}
}
