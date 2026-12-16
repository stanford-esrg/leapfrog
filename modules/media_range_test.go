package modules

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// withMediaRange sets MediaRangeBytes for one test.
func withMediaRange(t *testing.T, n int) {
	t.Helper()
	prev := MediaRangeBytes
	MediaRangeBytes = n
	t.Cleanup(func() { MediaRangeBytes = prev })
}

// A media candidate is range-requested rather than fetched whole, as Chrome
// preloads media with range requests answered by 206 Partial Content.
func TestMediaCandidateSendsRangeHeader(t *testing.T) {
	withMediaRange(t, 1024)

	var gotRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		body := strings.Repeat("v", 5000)
		if gotRange != "" {
			w.Header().Set("Content-Range", "bytes 0-1023/5000")
			w.WriteHeader(http.StatusPartialContent)
			w.Write([]byte(body[:1024]))
			return
		}
		w.Write([]byte(body))
	}))
	defer srv.Close()

	meta := InitPageFetchNoCache(context.Background(), srv.Client(), srv.URL, CandidateMedia, "", nil, nil)
	if meta.Error != nil {
		t.Fatalf("fetch: %v", meta.Error)
	}
	if gotRange != "bytes=0-1023" {
		t.Fatalf("expected a bounded Range request, got %q", gotRange)
	}
	if meta.StatusCode != http.StatusPartialContent {
		t.Fatalf("expected 206, got %d", meta.StatusCode)
	}
	if len(meta.Body) != 1024 {
		t.Fatalf("expected 1024 bytes stored, got %d", len(meta.Body))
	}
}

// Non-media resources must be unaffected -- range-requesting a stylesheet
// would truncate it.
func TestNonMediaResourceSendsNoRangeHeader(t *testing.T) {
	withMediaRange(t, 1024)

	var gotRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		w.Header().Set("Content-Type", "text/css")
		w.Write([]byte(strings.Repeat("c", 5000)))
	}))
	defer srv.Close()

	meta := InitPageFetchNoCache(context.Background(), srv.Client(), srv.URL, CandidateStylesheet, "", nil, nil)
	if meta.Error != nil {
		t.Fatalf("fetch: %v", meta.Error)
	}
	if gotRange != "" {
		t.Fatalf("stylesheet must not be range-requested, got %q", gotRange)
	}
	if len(meta.Body) != 5000 {
		t.Fatalf("expected the whole stylesheet, got %d bytes", len(meta.Body))
	}
}

// MediaRangeBytes of 0 turns ranging off, so media is fetched whole.
func TestMediaRangeZeroFetchesWholeResource(t *testing.T) {
	withMediaRange(t, 0)

	var gotRange string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRange = r.Header.Get("Range")
		w.Write([]byte(strings.Repeat("v", 5000)))
	}))
	defer srv.Close()

	meta := InitPageFetchNoCache(context.Background(), srv.Client(), srv.URL, CandidateMedia, "", nil, nil)
	if gotRange != "" {
		t.Fatalf("expected no Range header when disabled, got %q", gotRange)
	}
	if len(meta.Body) != 5000 {
		t.Fatalf("expected the whole resource, got %d bytes", len(meta.Body))
	}
}
