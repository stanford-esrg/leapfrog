package modules

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type capturedRecord struct {
	targetURI    string
	warcType     string
	extraHeaders map[string]string
	payload      string
}

// recordingWriter keeps the records it is given instead of writing a WARC.
type recordingWriter struct{ records []capturedRecord }

func (w *recordingWriter) WriteRecord(uri, warcType, contentType, payload string, r io.Reader) {
	w.WriteRecordWithHeaders(uri, warcType, contentType, nil, payload, r)
}

func (w *recordingWriter) WriteRecordWithHeaders(
	uri, warcType, contentType string, extra map[string]string, payload string, r io.Reader,
) {
	copied := map[string]string{}
	for k, v := range extra {
		copied[k] = v
	}
	w.records = append(w.records, capturedRecord{uri, warcType, copied, payload})
}

// withMaxBodyBytes lowers the in-memory body cap for one test; responses past
// the real 100 MiB cap are impractical to exercise directly.
func withMaxBodyBytes(t *testing.T, n int) {
	t.Helper()
	prev := maxBodyBytes
	maxBodyBytes = n
	t.Cleanup(func() { maxBodyBytes = prev })
}

func TestOversizedBodyIsMarkedTruncated(t *testing.T) {
	withMaxBodyBytes(t, 1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.Write([]byte(strings.Repeat("x", 5000)))
	}))
	defer srv.Close()

	meta := InitPageFetchNoCache(context.Background(), srv.Client(), srv.URL, CandidateMedia, "", nil, nil)
	if meta.Error != nil {
		t.Fatalf("fetch: %v", meta.Error)
	}
	if !meta.Truncated {
		t.Fatal("body exceeded the cap but Truncated was not set -- the record would replay as a complete resource")
	}
	if len(meta.Body) != 1024 {
		t.Fatalf("expected body capped at 1024, got %d", len(meta.Body))
	}
}

func TestExactlyAtCapIsNotTruncated(t *testing.T) {
	withMaxBodyBytes(t, 1024)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(strings.Repeat("x", 1024)))
	}))
	defer srv.Close()

	meta := InitPageFetchNoCache(context.Background(), srv.Client(), srv.URL, CandidateOther, "", nil, nil)
	if meta.Error != nil {
		t.Fatalf("fetch: %v", meta.Error)
	}
	if meta.Truncated {
		t.Fatal("a body exactly at the cap is complete, not truncated")
	}
	if len(meta.Body) != 1024 {
		t.Fatalf("expected 1024 bytes, got %d", len(meta.Body))
	}
}

func TestTruncatedRecordCarriesWARCTruncatedHeader(t *testing.T) {
	w := &recordingWriter{}
	f := &Fetcher{RecordWriter: w}

	f.registerSyntheticResponse(PageMetadata{
		URL:               "https://example.com/big.mp4",
		FinalURL:          "https://example.com/big.mp4",
		StatusCode:        200,
		Status:            "200 OK",
		ContentType:       "video/mp4",
		Body:              []byte("partial"),
		BodyBytes:         7,
		WARCPayloadDigest: "sha1:abc",
		Truncated:         true,
	})

	if len(w.records) != 1 {
		t.Fatalf("expected 1 record, got %d", len(w.records))
	}
	if got := w.records[0].extraHeaders["WARC-Truncated"]; got != "length" {
		t.Fatalf(`expected WARC-Truncated: length, got %q`, got)
	}
}

func TestCompleteRecordHasNoTruncatedHeader(t *testing.T) {
	w := &recordingWriter{}
	f := &Fetcher{RecordWriter: w}

	f.registerSyntheticResponse(PageMetadata{
		URL: "https://example.com/a.html", FinalURL: "https://example.com/a.html",
		StatusCode: 200, Status: "200 OK", ContentType: "text/html",
		Body: []byte("<html></html>"), BodyBytes: 13, WARCPayloadDigest: "sha1:def",
	})

	if _, present := w.records[0].extraHeaders["WARC-Truncated"]; present {
		t.Fatal("a complete capture must not be labelled truncated")
	}
}

func TestTruncatedBodyIsNeverCached(t *testing.T) {
	// Not text/html: HTML is never cached (IsCacheableContentType), which would
	// hide whether the truncation guard fired.
	meta := PageMetadata{StatusCode: 200, ContentType: "application/javascript", Truncated: true}
	if shouldStoreInCache(meta) {
		t.Fatal("a truncated body must not be cached: later hits would replay the fragment as whole")
	}
	meta.Truncated = false
	if !shouldStoreInCache(meta) {
		t.Fatal("expected a complete cacheable response to still be cached")
	}
}
