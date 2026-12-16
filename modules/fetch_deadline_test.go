package modules

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// A server that keeps trickling a body never trips the idle-read deadline, so
// only the crawl's context can end the fetch.
func TestFetchStopsAtTheCrawlDeadline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		flusher := w.(http.Flusher)
		for {
			select {
			case <-r.Context().Done():
				return
			case <-time.After(20 * time.Millisecond):
				if _, err := w.Write([]byte("x")); err != nil {
					return
				}
				flusher.Flush()
			}
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	done := make(chan PageMetadata, 1)
	go func() {
		done <- InitPageFetchNoCache(ctx, srv.Client(), srv.URL, CandidateImage, "", nil, nil)
	}()

	select {
	case meta := <-done:
		if meta.Error == nil {
			t.Fatalf("expected the fetch to end with an error at the deadline, got a %d-byte body", meta.BodyBytes)
		}
	case <-time.After(5 * time.Second):
		t.Fatalf("the fetch ran on past its context's deadline")
	}
}
