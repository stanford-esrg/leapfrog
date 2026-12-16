package warc

import (
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// Leapfrog fork: requests offer gzip and deflate but not zstd, which pywb
// cannot decode on replay (see README-LEAPFROG.md).
func TestRequestsDoNotOfferZstd(t *testing.T) {
	var (
		mu  sync.Mutex
		got string
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		got = r.Header.Get("Accept-Encoding")
		mu.Unlock()
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("ok"))
	}))
	defer server.Close()

	httpClient, err := NewWARCWritingHTTPClient(HTTPClientSettings{RotatorSettings: defaultRotatorSettings(t)})
	if err != nil {
		t.Fatalf("Unable to init WARC writing HTTP client: %s", err)
	}
	go func() {
		for range httpClient.ErrChan {
		}
	}()
	defer httpClient.Close()

	req, err := http.NewRequest("GET", server.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The caller's own preference does not matter: the transport sets it.
	req.Header.Set("Accept-Encoding", "gzip, deflate, br, zstd")
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	mu.Lock()
	defer mu.Unlock()
	if got != "gzip, deflate" {
		t.Fatalf("Accept-Encoding = %q, want %q", got, "gzip, deflate")
	}
}
