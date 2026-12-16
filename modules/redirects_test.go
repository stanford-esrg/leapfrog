package modules

import (
	"context"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestPageRedirectStopsAtAPageAlreadyCrawled(t *testing.T) {
	var homeFetches, freshFetches atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		homeFetches.Add(1)
		_, _ = w.Write([]byte("<html>home</html>"))
	})
	mux.HandleFunc("/old-home", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/", http.StatusMovedPermanently)
	})
	mux.HandleFunc("/moved", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/fresh", http.StatusFound)
	})
	mux.HandleFunc("/fresh", func(w http.ResponseWriter, r *http.Request) {
		freshFetches.Add(1)
		_, _ = w.Write([]byte("<html>fresh</html>"))
	})
	// Sets a cookie and sends the browser back to where it came from.
	mux.HandleFunc("/needs-cookie", func(w http.ResponseWriter, r *http.Request) {
		if _, err := r.Cookie("ok"); err != nil {
			http.SetCookie(w, &http.Cookie{Name: "ok", Value: "1", Path: "/"})
			http.Redirect(w, r, "/needs-cookie", http.StatusFound)
			return
		}
		_, _ = w.Write([]byte("<html>with cookie</html>"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()

	env := newGatedFetchEnv(t)
	defer env.finish()
	queue := NewCrawlQueue(context.Background(), 16)
	StopRedirectsAtCrawledPages(&Fetcher{Client: env.client}, queue)
	before := RedirectsStopped()

	fetch := func(path string, kind CandidateKind) PageMetadata {
		t.Helper()
		return InitPageFetchNoCache(context.Background(), env.client, server.URL+path, kind, "", nil, nil)
	}

	home := fetch("/", CandidatePage)
	queue.MarkSeen(CrawlTask{URL: home.FinalURL, Kind: TaskPage})

	// A redirect to the crawled homepage ends at the redirect.
	if m := fetch("/old-home", CandidatePage); m.StatusCode != http.StatusMovedPermanently || !isRedirectStatus(m) {
		t.Fatalf("redirect to a crawled page: status %d, final %s", m.StatusCode, m.FinalURL)
	}
	if n := homeFetches.Load(); n != 1 {
		t.Fatalf("homepage fetched %d times, want once", n)
	}
	if got := RedirectsStopped() - before; got != 1 {
		t.Fatalf("RedirectsStopped counted %d", got)
	}

	// A redirect to a page not yet seen is followed, and claims it: a second
	// redirect there stops. The fetch names the hop it came through.
	if m := fetch("/moved", CandidatePage); m.StatusCode != http.StatusOK || m.FinalURL != server.URL+"/fresh" ||
		len(m.RedirectHops) != 1 || m.RedirectHops[0] != server.URL+"/moved" {
		t.Fatalf("redirect to a new page: status %d, final %s, hops %v", m.StatusCode, m.FinalURL, m.RedirectHops)
	}
	if m := fetch("/moved", CandidatePage); !isRedirectStatus(m) || freshFetches.Load() != 1 {
		t.Fatalf("second redirect to a claimed page: status %d, fetched %d times", m.StatusCode, freshFetches.Load())
	}

	// A resource's redirect is always followed.
	if m := fetch("/old-home", CandidateScript); m.StatusCode != http.StatusOK {
		t.Fatalf("resource redirect: status %d", m.StatusCode)
	}

	// A redirect back to the page being fetched is part of its own chain.
	queue.MarkSeen(CrawlTask{URL: server.URL + "/needs-cookie", Kind: TaskPage})
	jar, _ := cookiejar.New(nil)
	env.client.Jar = jar
	if m := fetch("/needs-cookie", CandidatePage); m.StatusCode != http.StatusOK {
		t.Fatalf("redirect back to the page itself: status %d", m.StatusCode)
	}
}
