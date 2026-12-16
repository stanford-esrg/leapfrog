package warc

import (
	"strings"
	"testing"
)

func testRecord(t *testing.T, typ, uri, block string) *Record {
	t.Helper()
	r := NewRecord(t.TempDir(), false)
	r.Header.Set("WARC-Type", typ)
	r.Header.Set("WARC-Target-URI", uri)
	if _, err := r.Content.Write([]byte(block)); err != nil {
		t.Fatal(err)
	}
	return r
}

// Leapfrog fork: a later error or redirect for a URL replay already has a good
// capture of is left out; one that comes before the good capture, and the good
// capture itself, are kept.
func TestLaterErrorCapturesDoNotShadowAGoodOne(t *testing.T) {
	ok := "HTTP/1.1 200 OK\r\nContent-Type: text/html\r\n\r\n<html>home</html>"
	captcha := "HTTP/1.1 303 See Other\r\nLocation: /captcha?url=%2F\r\n\r\n"
	limited := "HTTP/1.1 429 Too Many Requests\r\n\r\n"

	first := dropShadowingRecords([]*Record{testRecord(t, "response", "https://shadow-test.example/", "HTTP/1.1 302 Found\r\nLocation: https://www.shadow-test.example/\r\n\r\n")})
	if len(first) != 1 {
		t.Fatalf("a redirect before any good capture must be kept")
	}
	good := dropShadowingRecords([]*Record{testRecord(t, "response", "https://www.shadow-test.example:443/", ok)})
	if len(good) != 1 {
		t.Fatalf("the good capture must be kept")
	}
	for name, rec := range map[string]*Record{
		"303 to the captcha, same URL": testRecord(t, "response", "https://www.shadow-test.example:443/", captcha),
		"429 under another spelling":   testRecord(t, "response", "http://shadow-test.example/", limited),
		"a revisit of an error, too":   testRecord(t, "revisit", "https://shadow-test.example/", limited),
	} {
		if got := dropShadowingRecords([]*Record{rec}); len(got) != 0 {
			t.Errorf("%s: written, and would hide the good capture in replay", name)
		}
	}
	if kept := dropShadowingRecords([]*Record{testRecord(t, "response", "https://www.shadow-test.example/news?page=2", limited)}); len(kept) != 1 {
		t.Errorf("an error for a different URL must be kept")
	}
	if kept := dropShadowingRecords([]*Record{testRecord(t, "response", "https://www.shadow-test.example/", ok)}); len(kept) != 1 {
		t.Errorf("a later good capture must be kept")
	}
	if ShadowingDropped() < 3 {
		t.Errorf("ShadowingDropped = %d, want at least 3", ShadowingDropped())
	}
}

func TestReplayKeyMatchesWaybackLookup(t *testing.T) {
	want := replayKey("https://example.com/a?b=1")
	for _, u := range []string{"http://example.com/a?b=1", "https://www.example.com:443/a?b=1", "http://WWW.Example.com:80/a?b=1"} {
		if got := replayKey(u); got != want {
			t.Errorf("%s: %q, want %q", u, got, want)
		}
	}
	if replayKey("https://example.com:8443/a?b=1") == want || replayKey("https://example.com/a?b=2") == want {
		t.Errorf("a different port or query is a different URL")
	}
	if !strings.HasPrefix(want, "example.com/") {
		t.Errorf("key %q", want)
	}
}
