package modules

import (
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	warc "github.com/internetarchive/gowarc"
)

// warcResponseTargets returns the WARC-Target-URI of every "response" record
// written under dir.
func warcResponseTargets(t *testing.T, dir string) []string {
	t.Helper()

	paths, err := filepath.Glob(filepath.Join(dir, "*.warc.gz"))
	if err != nil {
		t.Fatal(err)
	}

	var targets []string

	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}

		reader, err := warc.NewReader(file)
		if err != nil {
			file.Close()
			t.Fatal(err)
		}

		for {
			record, err := reader.ReadRecord()
			if err != nil {
				if err == io.EOF {
					break
				}
				file.Close()
				t.Fatalf("reading %s: %s", path, err)
			}
			if record.Header.Get("WARC-Type") == "response" {
				targets = append(targets, record.Header.Get("WARC-Target-URI"))
			}
			record.Content.Close()
		}

		reader.Close()
		file.Close()
	}

	return targets
}

// gatedFetchEnv is a real WARC-writing client plus a ledger and gate, so a
// fetch runs the whole path: wire tap, gate handoff, ledger, and gowarc's
// rotator (the WARC file writer).
type gatedFetchEnv struct {
	client *warc.CustomHTTPClient
	gating *ArchiveGating
	outDir string
}

func newGatedFetchEnv(t *testing.T) *gatedFetchEnv {
	t.Helper()

	outDir := t.TempDir()

	client, err := warc.NewWARCWritingHTTPClient(warc.HTTPClientSettings{
		RotatorSettings: &warc.RotatorSettings{
			OutputDirectory: outDir,
			Prefix:          "TEST",
			Compression:     "gzip",
			WarcinfoContent: warc.Header{"software": "leapfrog-test"},
		},
		TempDir:         filepath.Join(outDir, "tmp"),
		DedupeOptions:   warc.DedupeOptions{LocalDedupe: true, SizeThreshold: 1},
		FollowRedirects: true,
		DecompressBody:  true,
		VerifyCerts:     false,
	})
	if err != nil {
		t.Fatalf("WARC client: %s", err)
	}

	go func() {
		for range client.ErrChan {
		}
	}()

	ledger := NewArchiveLedger(0)
	ledger.OnError = func(err error) { t.Logf("ledger error: %v", err) }

	gating := NewArchiveGating(context.Background(), ledger, client, filepath.Join(outDir, "tmp"), 4)

	return &gatedFetchEnv{client: client, gating: gating, outDir: outDir}
}

func (e *gatedFetchEnv) finish() {
	e.gating.DrainPool()
	e.gating.Ledger.FlushPending(true)
	e.client.Close()
}

func TestGatedFetchHoldsTheRecordUntilResolved(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Write([]byte("body{color:red}"))
	}))
	defer server.Close()

	env := newGatedFetchEnv(t)

	meta := InitPageFetchNoCache(
		context.Background(),
		env.client, server.URL+"/style.css", CandidateStylesheet, "", nil, env.gating,
	)
	if meta.Error != nil {
		env.finish()
		t.Fatalf("fetch: %s", meta.Error)
	}
	if meta.Archive == nil {
		env.finish()
		t.Fatalf("fetch left no archival decision outstanding (counters=%+v)", env.gating.Counters())
	}
	if string(meta.Body) != "body{color:red}" {
		t.Errorf("body = %q", meta.Body)
	}

	// Dropping it must keep it out of the archive entirely.
	meta.Archive.Resolve(false)
	env.finish()

	targets := warcResponseTargets(t, env.outDir)
	for _, target := range targets {
		if target == server.URL+"/style.css" {
			t.Errorf("dropped resource still reached the archive: %v", targets)
		}
	}
}

func TestGatedFetchArchivesTheRecordWhenKept(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Write([]byte("body{color:red}"))
	}))
	defer server.Close()

	env := newGatedFetchEnv(t)

	meta := InitPageFetchNoCache(
		context.Background(),
		env.client, server.URL+"/style.css", CandidateStylesheet, "", nil, env.gating,
	)
	if meta.Archive == nil {
		env.finish()
		t.Fatal("fetch left no archival decision outstanding")
	}

	meta.Archive.Resolve(true)
	env.finish()

	targets := warcResponseTargets(t, env.outDir)
	found := false
	for _, target := range targets {
		if target == server.URL+"/style.css" {
			found = true
		}
	}
	if !found {
		t.Errorf("kept resource missing from the archive: %v", targets)
	}
}

func TestGatedFetchThroughRedirectsArchivesEveryHopAndGatesTheLast(t *testing.T) {
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/a.css":
			http.Redirect(w, r, server.URL+"/b.css", http.StatusFound)
		case "/b.css":
			http.Redirect(w, r, server.URL+"/c.css", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "text/css")
			w.Write([]byte("body{color:blue}"))
		}
	}))
	defer server.Close()

	env := newGatedFetchEnv(t)

	meta := InitPageFetchNoCache(
		context.Background(),
		env.client, server.URL+"/a.css", CandidateStylesheet, "", nil, env.gating,
	)
	if meta.Error != nil {
		env.finish()
		t.Fatalf("fetch: %s", meta.Error)
	}
	if meta.Archive == nil {
		env.finish()
		t.Fatalf("redirected fetch left no decision (counters=%+v)", env.gating.Counters())
	}

	counters := env.gating.Counters()
	if counters.HopsReleased != 2 {
		t.Errorf("HopsReleased = %d, want 2 (counters=%+v)", counters.HopsReleased, counters)
	}
	if counters.FinalBatchMissing != 0 {
		t.Errorf("FinalBatchMissing = %d, want 0", counters.FinalBatchMissing)
	}

	// Dropping the final response must leave the redirect chain intact, so
	// replay can still follow it.
	meta.Archive.Resolve(false)
	env.finish()

	targets := warcResponseTargets(t, env.outDir)
	seen := map[string]bool{}
	for _, target := range targets {
		seen[target] = true
	}

	for _, hop := range []string{server.URL + "/a.css", server.URL + "/b.css"} {
		if !seen[hop] {
			t.Errorf("redirect hop %s missing from the archive: %v", hop, targets)
		}
	}
	if seen[server.URL+"/c.css"] {
		t.Errorf("dropped final response reached the archive: %v", targets)
	}
}

func TestUngatedFetchArchivesFromInsideTheRequest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Write([]byte("body{color:red}"))
	}))
	defer server.Close()

	env := newGatedFetchEnv(t)

	// nil gating: gating disabled, as for pages and seeds.
	meta := InitPageFetchNoCache(
		context.Background(),
		env.client, server.URL+"/style.css", CandidateStylesheet, "", nil, nil,
	)
	if meta.Error != nil {
		env.finish()
		t.Fatalf("fetch: %s", meta.Error)
	}
	if meta.Archive != nil {
		env.finish()
		t.Fatal("an ungated fetch must leave no decision outstanding")
	}

	env.finish()

	targets := warcResponseTargets(t, env.outDir)
	found := false
	for _, target := range targets {
		if target == server.URL+"/style.css" {
			found = true
		}
	}
	if !found {
		t.Errorf("ungated fetch did not archive: %v", targets)
	}
}

func TestGatedRefetchOfTheSamePayloadBecomesARevisit(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Write([]byte("body{color:red}"))
	}))
	defer server.Close()

	env := newGatedFetchEnv(t)

	// First capture, kept: this is what registers the payload for dedupe.
	first := InitPageFetchNoCache(context.Background(), env.client, server.URL+"/one.css", CandidateStylesheet, "", nil, env.gating)
	if first.Archive == nil {
		env.finish()
		t.Fatal("first capture was not gated")
	}
	first.Archive.Resolve(true)

	// Same bytes at a different URL. gowarc should now recognise the payload
	// and produce a revisit, which the ledger writes unconditionally.
	second := InitPageFetchNoCache(context.Background(), env.client, server.URL+"/two.css", CandidateStylesheet, "", nil, env.gating)
	if second.Archive == nil {
		env.finish()
		t.Fatalf("second capture was not gated (counters=%+v)", env.gating.Counters())
	}
	second.Archive.Resolve(false) // verdict is ignored for a revisit whose referent was kept

	env.finish()

	counters := env.gating.Ledger.Counters()
	if counters.Revisits != 1 {
		t.Errorf("ledger saw %d revisits, want 1 (%+v)", counters.Revisits, counters)
	}
	if counters.RevisitsWritten != 1 {
		t.Errorf("RevisitsWritten = %d, want 1 -- a revisit is written whatever its own verdict", counters.RevisitsWritten)
	}
	if counters.DuplicateFirstCaptures != 0 {
		t.Errorf("DuplicateFirstCaptures = %d: dedupe registration is not reaching gowarc", counters.DuplicateFirstCaptures)
	}
}

func TestGatedFetchOfAFailingRequestLeavesNoDecision(t *testing.T) {
	env := newGatedFetchEnv(t)
	defer env.finish()

	meta := InitPageFetchNoCache(
		context.Background(),
		env.client,
		fmt.Sprintf("http://127.0.0.1:%d/gone", 1), // nothing listens on port 1
		CandidateStylesheet, "", nil, env.gating,
	)

	if meta.Error == nil {
		t.Fatal("expected the fetch to fail")
	}
	if meta.Archive != nil {
		t.Error("a failed fetch must leave no decision outstanding")
	}

	// The gate must have gone back to the pool, so the next fetch reuses it.
	if len(env.gating.pool) != 1 {
		t.Errorf("pool holds %d gates, want the abandoned one back", len(env.gating.pool))
	}
}

// warcPayloadDigests returns {WARC-Target-URI: WARC-Payload-Digest} for every
// "response" record written under dir.
func warcPayloadDigests(t *testing.T, dir string) map[string]string {
	t.Helper()

	paths, err := filepath.Glob(filepath.Join(dir, "*.warc.gz"))
	if err != nil {
		t.Fatal(err)
	}

	digests := map[string]string{}
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		reader, err := warc.NewReader(file)
		if err != nil {
			file.Close()
			t.Fatal(err)
		}
		for {
			record, err := reader.ReadRecord()
			if err != nil {
				if err == io.EOF {
					break
				}
				file.Close()
				t.Fatalf("reading %s: %s", path, err)
			}
			if record.Header.Get("WARC-Type") == "response" {
				digests[record.Header.Get("WARC-Target-URI")] = record.Header.Get("WARC-Payload-Digest")
			}
			record.Content.Close()
		}
		reader.Close()
		file.Close()
	}
	return digests
}

func TestCachedDigestMatchesTheRecordForACompressedResponse(t *testing.T) {
	const css = "body{color:red}" + "                                                  "
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Header().Set("Content-Encoding", "gzip")
		gz := gzip.NewWriter(w)
		gz.Write([]byte(css))
		gz.Close()
	}))
	defer server.Close()

	env := newGatedFetchEnv(t)
	url := server.URL + "/site.css"
	meta := InitPageFetchNoCache(context.Background(), env.client, url, CandidateStylesheet, "", nil, nil)
	if meta.Error != nil {
		t.Fatalf("fetch: %v", meta.Error)
	}
	if string(meta.Body) != css {
		t.Fatalf("expected the decompressed body, got %q", meta.Body)
	}
	env.finish()

	recorded := warcPayloadDigests(t, env.outDir)[url]
	if recorded == "" {
		t.Fatalf("no response record for %s", url)
	}
	if meta.WARCPayloadDigest != recorded {
		t.Fatalf("cached digest %s does not name the record (%s); a revisit built from it cannot resolve",
			meta.WARCPayloadDigest, recorded)
	}
	if meta.WARCPayloadDigest == warcPayloadDigest(meta.Body) {
		t.Fatalf("expected the wire digest to differ from the decompressed body's for a gzip response")
	}
}

func TestCachedDigestForAnUncompressedResponseIsTheBodyDigest(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/css")
		w.Write([]byte("body{color:blue}"))
	}))
	defer server.Close()

	env := newGatedFetchEnv(t)
	url := server.URL + "/plain.css"
	meta := InitPageFetchNoCache(context.Background(), env.client, url, CandidateStylesheet, "", nil, nil)
	if meta.Error != nil {
		t.Fatalf("fetch: %v", meta.Error)
	}
	env.finish()

	if recorded := warcPayloadDigests(t, env.outDir)[url]; meta.WARCPayloadDigest != recorded || recorded != warcPayloadDigest(meta.Body) {
		t.Fatalf("digests disagree: cached %s, record %s, body %s",
			meta.WARCPayloadDigest, recorded, warcPayloadDigest(meta.Body))
	}
}
