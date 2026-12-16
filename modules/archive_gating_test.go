package modules

import (
	"bufio"
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	warc "github.com/internetarchive/gowarc"

	"leapfrog/modules/jsengine"
)

// fakeArchiver records what the wrappers asked the WARC client to do.
type fakeArchiver struct {
	mu sync.Mutex

	submitted []*warc.RecordBatch
	discarded []*warc.RecordBatch
	dedupe    []dedupeCall

	submitErr error
}

type dedupeCall struct {
	digest    string
	targetURI string
	recordID  string
	date      time.Time
	size      int
}

func (f *fakeArchiver) SubmitBatch(batch *warc.RecordBatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.submitErr != nil {
		return f.submitErr
	}
	f.submitted = append(f.submitted, batch)
	return nil
}

func (f *fakeArchiver) DiscardBatch(batch *warc.RecordBatch) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discarded = append(f.discarded, batch)
	return nil
}

func (f *fakeArchiver) RegisterLocalDedupe(digest, targetURI, recordID string, date time.Time, size int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dedupe = append(f.dedupe, dedupeCall{digest, targetURI, recordID, date, size})
}

func (f *fakeArchiver) counts() (submitted, discarded, dedupe int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.submitted), len(f.discarded), len(f.dedupe)
}

// buildBatch assembles a batch shaped like one the archive gate hands over:
// a single record whose content is a raw HTTP message.
func buildBatch(t *testing.T, warcType, targetURI, recordID, payloadDigest, raw string) *warc.RecordBatch {
	t.Helper()

	record := warc.NewRecord("", false)
	if _, err := record.Content.Write([]byte(raw)); err != nil {
		t.Fatal(err)
	}

	record.Header.Set("WARC-Type", warcType)
	record.Header.Set("WARC-Target-URI", targetURI)
	record.Header.Set("WARC-Record-ID", "<urn:uuid:"+recordID+">")
	if payloadDigest != "" {
		record.Header.Set("WARC-Payload-Digest", payloadDigest)
	}

	batch := warc.NewRecordBatch(nil)
	batch.CaptureTime = "2026-09-04T00:00:00Z"
	batch.Records = append(batch.Records, record)

	return batch
}

const responseRaw = "HTTP/1.1 200 OK\r\nContent-Type: text/css\r\nETag: \"v1\"\r\nContent-Length: 9\r\n\r\nbody here"

func newTestGating(t *testing.T, archiver WARCBatchArchiver) *ArchiveGating {
	t.Helper()

	ledger := NewArchiveLedger(0)
	ledger.OnError = func(err error) { t.Logf("ledger error: %v", err) }

	gating := NewArchiveGating(context.Background(), ledger, archiver, t.TempDir(), 4)
	gating.FinalBatchTimeout = 200 * time.Millisecond

	return gating
}

// ---------- header rewriting ----------

func TestPromotedHeaderBlockPreservesOrderAndReplacesFraming(t *testing.T) {
	block := "HTTP/1.1 200 OK\r\n" +
		"Server: nginx\r\n" +
		"Content-Encoding: gzip\r\n" +
		"transfer-encoding: chunked\r\n" +
		"Content-Length: 999\r\n" +
		"ETag: \"v1\"\r\n" +
		"\r\n"

	got := string(promotedHeaderBlock([]byte(block), 42))

	want := "HTTP/1.1 200 OK\r\n" +
		"Server: nginx\r\n" +
		"Content-Encoding: gzip\r\n" +
		"ETag: \"v1\"\r\n" +
		"Content-Length: 42\r\n" +
		"\r\n"

	if got != want {
		t.Errorf("promoted header block:\n got %q\nwant %q", got, want)
	}
}

func TestPromotedHeaderBlockLeavesAMessageWithoutFramingHeadersAlone(t *testing.T) {
	block := "HTTP/1.1 304 Not Modified\r\nETag: \"v1\"\r\n\r\n"

	got := string(promotedHeaderBlock([]byte(block), 0))

	if !strings.HasPrefix(got, "HTTP/1.1 304 Not Modified\r\nETag: \"v1\"\r\n") {
		t.Errorf("status line or headers altered: %q", got)
	}
	if !strings.HasSuffix(got, "Content-Length: 0\r\n\r\n") {
		t.Errorf("expected a computed Content-Length, got %q", got)
	}
}

func TestBareRecordIDUnwrapsTheURNForm(t *testing.T) {
	for raw, want := range map[string]string{
		"<urn:uuid:abc-123>": "abc-123",
		"urn:uuid:abc-123":   "abc-123",
		"abc-123":            "abc-123",
		"":                   "",
	} {
		if got := bareRecordID(raw); got != want {
			t.Errorf("bareRecordID(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestCaptureTimeParsesTheBatchTimestamp(t *testing.T) {
	batch := warc.NewRecordBatch(nil)
	batch.CaptureTime = "2026-09-04T01:02:03Z"

	if got := captureTime(batch); got.Year() != 2026 || got.Second() != 3 {
		t.Errorf("captureTime = %v", got)
	}

	batch.CaptureTime = "not a timestamp"
	if got := captureTime(batch); !got.IsZero() {
		t.Errorf("unparseable capture time should be zero, got %v", got)
	}
}

// ---------- record wrappers ----------

func TestGatedRecordSubmitArchivesAndRegistersDedupe(t *testing.T) {
	archiver := &fakeArchiver{}

	batch := buildBatch(t, "response", "https://a.example/x.css", "uuid-a", "sha1:P", responseRaw)

	rec, err := newGatedRecord(archiver, batch)
	if err != nil {
		t.Fatal(err)
	}

	if got := rec.PayloadBytes(); got != len("body here") {
		t.Errorf("PayloadBytes = %d, want %d", got, len("body here"))
	}

	if err := rec.Submit(); err != nil {
		t.Fatal(err)
	}

	submitted, _, _ := archiver.counts()
	if submitted != 1 {
		t.Fatalf("submitted %d batches, want 1", submitted)
	}

	if len(archiver.dedupe) != 1 {
		t.Fatalf("dedupe calls = %d, want 1", len(archiver.dedupe))
	}
	call := archiver.dedupe[0]
	if call.digest != "sha1:P" || call.targetURI != "https://a.example/x.css" || call.recordID != "uuid-a" {
		t.Errorf("dedupe registration = %+v", call)
	}
	if call.size != len("body here") {
		t.Errorf("dedupe size = %d, want %d", call.size, len("body here"))
	}
}

func TestGatedRecordDoesNotRegisterDedupeWhenTheSubmitFails(t *testing.T) {
	archiver := &fakeArchiver{submitErr: io.ErrClosedPipe}

	batch := buildBatch(t, "response", "https://a.example/x.css", "uuid-a", "sha1:P", responseRaw)
	rec, err := newGatedRecord(archiver, batch)
	if err != nil {
		t.Fatal(err)
	}

	if err := rec.Submit(); err == nil {
		t.Fatal("expected the submit error to surface")
	}
	if len(archiver.dedupe) != 0 {
		t.Error("a payload that was not archived must not be advertised for dedupe")
	}
}

func TestGatedRevisitSubmitAsRepointsTheRefersToHeaders(t *testing.T) {
	archiver := &fakeArchiver{}

	revisitRaw := "HTTP/1.1 200 OK\r\nContent-Type: text/css\r\n\r\n"
	batch := buildBatch(t, "revisit", "https://b.example/x.css", "uuid-b", "sha1:P", revisitRaw)
	batch.Records[0].Header.Set("WARC-Refers-To-Target-URI", "https://stale.example/x.css")
	batch.Records[0].Header.Set("WARC-Refers-To", "<urn:uuid:uuid-stale>")

	rev, err := newGatedRevisit(archiver, batch, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	when := time.Date(2026, 9, 4, 0, 0, 0, 0, time.UTC)
	err = rev.SubmitAs(Referent{TargetURI: "https://real.example/x.css", Date: when, RecordID: "uuid-real"})
	if err != nil {
		t.Fatal(err)
	}

	header := batch.Records[0].Header
	if got := header.Get("WARC-Refers-To-Target-URI"); got != "https://real.example/x.css" {
		t.Errorf("WARC-Refers-To-Target-URI = %q", got)
	}
	if got := header.Get("WARC-Refers-To"); got != "<urn:uuid:uuid-real>" {
		t.Errorf("WARC-Refers-To = %q", got)
	}
	if got := header.Get("WARC-Refers-To-Date"); !strings.HasPrefix(got, "2026-09-04T00:00:00") {
		t.Errorf("WARC-Refers-To-Date = %q", got)
	}
}

func TestGatedRevisitPromoteProducesAFullResponseRecord(t *testing.T) {
	archiver := &fakeArchiver{}

	revisitRaw := "HTTP/1.1 200 OK\r\nContent-Type: text/css\r\nETag: \"v1\"\r\nContent-Length: 9\r\n\r\n"
	batch := buildBatch(t, "revisit", "https://b.example/x.css", "uuid-b", "sha1:P", revisitRaw)
	header := batch.Records[0].Header
	header.Set("WARC-Profile", "http://netpreserve.org/warc/1.1/revisit/identical-payload-digest")
	header.Set("WARC-Refers-To-Target-URI", "https://a.example/x.css")
	header.Set("WARC-Refers-To-Date", "2026-09-03T00:00:00Z")
	header.Set("WARC-Refers-To", "<urn:uuid:uuid-a>")
	header.Set("WARC-Truncated", "length")
	header.Set("Content-Length", "77")
	header.Set("WARC-Block-Digest", "sha1:STALE")

	rev, err := newGatedRevisit(archiver, batch, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	payload := "adopted!!"
	if err := rev.Promote(strings.NewReader(payload), len(payload)); err != nil {
		t.Fatal(err)
	}

	submitted, _, _ := archiver.counts()
	if submitted != 1 {
		t.Fatalf("submitted %d batches, want 1", submitted)
	}

	promoted := batch.Records[0]

	if got := promoted.Header.Get("WARC-Type"); got != "response" {
		t.Errorf("WARC-Type = %q, want response", got)
	}
	for _, key := range []string{
		"WARC-Profile", "WARC-Refers-To", "WARC-Refers-To-Target-URI",
		"WARC-Refers-To-Date", "WARC-Truncated",
		"Content-Length", "WARC-Block-Digest",
	} {
		if got := promoted.Header.Get(key); got != "" {
			t.Errorf("%s should be cleared on a promoted record, got %q", key, got)
		}
	}
	if got := promoted.Header.Get("WARC-Payload-Digest"); got != "sha1:P" {
		t.Errorf("WARC-Payload-Digest = %q, want it preserved", got)
	}
	if got := promoted.Header.Get("WARC-Target-URI"); got != "https://b.example/x.css" {
		t.Errorf("WARC-Target-URI = %q, want the revisit's own URL", got)
	}

	// The content must be a well-formed HTTP response carrying the payload.
	if _, err := promoted.Content.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(promoted.Content), nil)
	if err != nil {
		t.Fatalf("promoted record is not a valid HTTP response: %s", err)
	}
	defer resp.Body.Close()

	if resp.ContentLength != int64(len(payload)) {
		t.Errorf("Content-Length = %d, want %d", resp.ContentLength, len(payload))
	}
	if got := resp.Header.Get("Etag"); got != `"v1"` {
		t.Errorf("ETag = %q, want it preserved from the revisit headers", got)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != payload {
		t.Errorf("body = %q, want %q", body, payload)
	}

	// The payload now lives here, so dedupe must point at this record.
	if len(archiver.dedupe) != 1 {
		t.Fatalf("dedupe calls = %d, want 1", len(archiver.dedupe))
	}
	if archiver.dedupe[0].targetURI != "https://b.example/x.css" {
		t.Errorf("dedupe repointed to %q, want the promoted record", archiver.dedupe[0].targetURI)
	}
}

// ---------- collection and hop classification ----------

func TestCollectGatesTheFinalResponseAndArchivesTheHops(t *testing.T) {
	archiver := &fakeArchiver{}
	gating := newTestGating(t, archiver)

	gate := gating.Begin()

	gate <- buildBatch(t, "response", "https://a.example/1", "uuid-1", "sha1:H1",
		"HTTP/1.1 302 Found\r\nLocation: /2\r\n\r\n")
	gate <- buildBatch(t, "response", "https://a.example/2", "uuid-2", "sha1:H2",
		"HTTP/1.1 302 Found\r\nLocation: /3\r\n\r\n")
	gate <- buildBatch(t, "response", "https://a.example/3", "uuid-3", "sha1:P", responseRaw)

	decision := gating.Collect(gate, "https://a.example/3")
	if decision == nil {
		t.Fatal("final response was not gated")
	}

	submitted, _, _ := archiver.counts()
	if submitted != 2 {
		t.Fatalf("archived %d batches during collection, want the 2 redirect hops", submitted)
	}

	counters := gating.Counters()
	if counters.HopsReleased != 2 || counters.Gated != 1 {
		t.Errorf("counters = %+v", counters)
	}

	// The gated record reaches the archive only once resolved.
	decision.Resolve(true)

	submitted, _, _ = archiver.counts()
	if submitted != 3 {
		t.Errorf("archived %d batches after resolving, want 3", submitted)
	}
}

func TestCollectDropsTheFinalResponseWhenTheVerdictSaysSo(t *testing.T) {
	archiver := &fakeArchiver{}
	gating := newTestGating(t, archiver)

	gate := gating.Begin()
	gate <- buildBatch(t, "response", "https://a.example/x.css", "uuid-1", "sha1:P", responseRaw)

	decision := gating.Collect(gate, "https://a.example/x.css")
	if decision == nil {
		t.Fatal("response was not gated")
	}

	decision.Resolve(false)

	// Held rather than discarded: a later capture of the same payload may
	// still need these bytes (see ArchiveLedger).
	submitted, discarded, _ := archiver.counts()
	if submitted != 0 || discarded != 0 {
		t.Fatalf("submitted=%d discarded=%d, want the record held", submitted, discarded)
	}

	gating.Ledger.FlushPending(true)

	submitted, discarded, _ = archiver.counts()
	if submitted != 0 || discarded != 1 {
		t.Errorf("after flush submitted=%d discarded=%d, want 0/1", submitted, discarded)
	}
}

func TestCollectFailsOpenWhenTheFinalBatchNeverArrives(t *testing.T) {
	archiver := &fakeArchiver{}
	gating := newTestGating(t, archiver)

	gate := gating.Begin()
	gate <- buildBatch(t, "response", "https://a.example/1", "uuid-1", "sha1:H1",
		"HTTP/1.1 302 Found\r\nLocation: /2\r\n\r\n")

	start := time.Now()
	decision := gating.Collect(gate, "https://a.example/never")
	elapsed := time.Since(start)

	if decision != nil {
		t.Fatal("no decision should be returned when the final batch is missing")
	}
	if elapsed < gating.FinalBatchTimeout {
		t.Errorf("gave up after %v, before the timeout", elapsed)
	}

	if got := gating.Counters().FinalBatchMissing; got != 1 {
		t.Errorf("FinalBatchMissing = %d, want 1", got)
	}

	// The hop it did see is still archived.
	if submitted, _, _ := archiver.counts(); submitted != 1 {
		t.Errorf("archived %d batches, want the one hop", submitted)
	}
}

func TestCollectStopsWaitingWhenTheCrawlContextIsDone(t *testing.T) {
	archiver := &fakeArchiver{}

	ledger := NewArchiveLedger(0)
	ctx, cancel := context.WithCancel(context.Background())
	gating := NewArchiveGating(ctx, ledger, archiver, t.TempDir(), 4)
	gating.FinalBatchTimeout = time.Hour

	gate := gating.Begin()
	cancel()

	done := make(chan struct{})
	go func() {
		gating.Collect(gate, "https://a.example/never")
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Collect ignored the cancelled crawl context")
	}
}

func TestRecycledGateReleasesStragglers(t *testing.T) {
	archiver := &fakeArchiver{}
	gating := newTestGating(t, archiver)

	gate := gating.Begin()
	gate <- buildBatch(t, "response", "https://a.example/x.css", "uuid-1", "sha1:P", responseRaw)
	gating.Abandon(gate)

	// The next Begin on this gate archives the abandoned batch.
	reused := gating.Begin()

	if submitted, _, _ := archiver.counts(); submitted != 1 {
		t.Errorf("straggler was not archived on reuse, submitted=%d", submitted)
	}
	if got := gating.Counters().StragglersReleased; got != 1 {
		t.Errorf("StragglersReleased = %d, want 1", got)
	}
	if len(reused) != 0 {
		t.Errorf("recycled gate still holds %d batches", len(reused))
	}
}

func TestDrainPoolArchivesWhatIsLeftAtShutdown(t *testing.T) {
	archiver := &fakeArchiver{}
	gating := newTestGating(t, archiver)

	gate := gating.Begin()
	gate <- buildBatch(t, "response", "https://a.example/x.css", "uuid-1", "sha1:P", responseRaw)
	gating.Abandon(gate)

	gating.DrainPool()

	if submitted, _, _ := archiver.counts(); submitted != 1 {
		t.Errorf("DrainPool archived %d batches, want 1", submitted)
	}
}

func TestUnwrappableBatchIsArchivedAnyway(t *testing.T) {
	archiver := &fakeArchiver{}
	gating := newTestGating(t, archiver)

	gate := gating.Begin()

	// A "metadata" record is not something the gate knows how to decide on.
	gate <- buildBatch(t, "metadata", "https://a.example/x", "uuid-1", "", "whatever")

	decision := gating.Collect(gate, "https://a.example/x")
	if decision != nil {
		t.Error("an unwrappable batch should yield no decision")
	}
	if submitted, _, _ := archiver.counts(); submitted != 1 {
		t.Errorf("unwrappable batch was not archived, submitted=%d", submitted)
	}
	if got := gating.Counters().Unwrappable; got != 1 {
		t.Errorf("Unwrappable = %d, want 1", got)
	}
}

func TestNilGatingIsInert(t *testing.T) {
	var gating *ArchiveGating

	if gate := gating.Begin(); gate != nil {
		t.Error("nil gating should produce no gate")
	}
	gating.Abandon(nil)
	if decision := gating.Collect(nil, ""); decision != nil {
		t.Error("nil gating should produce no decision")
	}
	gating.DrainPool()
}

// ---------- the filter stage ----------

func TestFilterPostparseKeepsWhatItCannotJudge(t *testing.T) {
	original := PostparseFilteringEnabled
	defer func() { PostparseFilteringEnabled = original }()

	meta := PageMetadata{URL: "https://a.example/x.css", ContentType: "text/css"}

	PostparseFilteringEnabled = false
	if keep, _ := FilterPostparse(meta, ParsedOutcome{}, nil); !keep {
		t.Error("disabled post-parse filtering must keep everything")
	}

	PostparseFilteringEnabled = true
	goals := ParseGoals([]string{"visual"})
	if keep, _ := FilterPostparse(meta, ParsedOutcome{Kind: CandidateStylesheet, Parsed: true}, goals); !keep {
		t.Error("a non-script resource carries no behavioural evidence and must be kept")
	}
}

// The full rule matrix is in filtering_test.go; this checks the rule is wired
// in and points the right way.
func TestFilterPostparseSmokeKeepAndDrop(t *testing.T) {
	original := PostparseFilteringEnabled
	defer func() { PostparseFilteringEnabled = original }()
	PostparseFilteringEnabled = true

	meta := PageMetadata{URL: "https://a.example/app.js", ContentType: "application/javascript"}
	ran := ParsedOutcome{Parsed: true, HandedForExecution: true, Executed: true}

	textual := ParseGoals([]string{"textual"})

	wroteText := ran
	wroteText.Signals = map[jsengine.Signal]int{jsengine.SignalDOMText: 1}
	if keep, _ := FilterPostparse(meta, wroteText, textual); !keep {
		t.Error("a script that writes text must be kept for a textual goal")
	}

	restyled := ran
	restyled.Signals = map[jsengine.Signal]int{jsengine.SignalDOMStyle: 1}
	keep, reason := FilterPostparse(meta, restyled, textual)
	if keep {
		t.Error("a script that only restyles serves no textual goal")
	}
	if !strings.Contains(reason, "dom-style=1") {
		t.Errorf("the drop reason should name the signals, got %q", reason)
	}
}
