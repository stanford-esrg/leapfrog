package warc

import (
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestArchiveGateContextRoundTrip(t *testing.T) {
	gate := make(chan *RecordBatch, 1)

	ctx := WithArchiveGate(t.Context(), gate)
	if got := archiveGateFrom(ctx); got == nil {
		t.Fatal("gate not retrievable from context")
	}

	if got := archiveGateFrom(t.Context()); got != nil {
		t.Fatal("bare context should carry no gate")
	}
}

// countRecordTypes reports how many records of each WARC-Type the WARC files
// under dir contain, so a test can assert on what actually reached disk.
func countRecordTypes(t *testing.T, dir string) map[string]int {
	t.Helper()

	paths, err := filepath.Glob(filepath.Join(dir, "*.warc.gz"))
	if err != nil {
		t.Fatal(err)
	}

	counts := map[string]int{}

	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}

		reader, err := NewReader(file)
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
				t.Fatalf("reading %s: %s", path, err)
			}
			counts[record.Header.Get("WARC-Type")]++
			record.Content.Close()
		}

		reader.Close()
		file.Close()
	}

	return counts
}

func fetchThroughGate(t *testing.T, gateSize int) (*CustomHTTPClient, *RotatorSettings, []*RecordBatch, func()) {
	t.Helper()

	rotatorSettings := defaultRotatorSettings(t)

	server := newTestImageServer(t, http.StatusOK)

	httpClient, err := NewWARCWritingHTTPClient(HTTPClientSettings{RotatorSettings: rotatorSettings})
	if err != nil {
		server.Close()
		t.Fatalf("Unable to init WARC writing HTTP client: %s", err)
	}
	waitForErrors := drainErrChan(t, httpClient.ErrChan)

	req, err := http.NewRequest("GET", server.URL+"/testdata/image.svg", nil)
	if err != nil {
		t.Fatal(err)
	}

	gate := make(chan *RecordBatch, gateSize)
	req = req.WithContext(WithArchiveGate(req.Context(), gate))

	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	// The gate is fed from the connection's own goroutine once the response
	// has been read off the wire, which is not necessarily before Do returns.
	var batches []*RecordBatch
	deadline := time.After(10 * time.Second)

collect:
	for {
		select {
		case batch := <-gate:
			batches = append(batches, batch)
			break collect
		case <-deadline:
			break collect
		}
	}

	finish := func() {
		server.Close()
		httpClient.Close()
		waitForErrors()
	}

	return httpClient, rotatorSettings, batches, finish
}

func TestArchiveGateReceivesTheBatchInsteadOfTheRotator(t *testing.T) {
	httpClient, rotatorSettings, batches, finish := fetchThroughGate(t, 8)

	if len(batches) != 1 {
		finish()
		t.Fatalf("gate received %d batches, want 1", len(batches))
	}

	batch := batches[0]

	// The fork drops the "request" record, so a gated batch carries exactly
	// the response.
	if len(batch.Records) != 1 {
		finish()
		t.Fatalf("batch has %d records, want 1", len(batch.Records))
	}

	record := batch.Records[0]
	if got := record.Header.Get("WARC-Type"); got != "response" {
		t.Errorf("WARC-Type = %q, want response", got)
	}
	if got := record.Header.Get("WARC-Target-URI"); !strings.HasSuffix(got, "/testdata/image.svg") {
		t.Errorf("WARC-Target-URI = %q", got)
	}
	if got := record.Header.Get("WARC-Payload-Digest"); got == "" {
		t.Error("WARC-Payload-Digest not set on a gated record")
	}
	if got := record.Header.Get("WARC-Record-ID"); got == "" {
		t.Error("WARC-Record-ID not set on a gated record")
	}
	if batch.CaptureTime == "" {
		t.Error("CaptureTime not set on a gated batch")
	}

	// Discarding it must leave nothing behind: the capture never reaches disk.
	if err := httpClient.DiscardBatch(batch); err != nil {
		t.Errorf("DiscardBatch: %s", err)
	}

	finish()

	counts := countRecordTypes(t, rotatorSettings.OutputDirectory)
	if counts["response"] != 0 {
		t.Errorf("discarded capture still reached disk: %v", counts)
	}
}

func TestArchiveGateSubmitWritesTheBatch(t *testing.T) {
	httpClient, rotatorSettings, batches, finish := fetchThroughGate(t, 8)

	if len(batches) != 1 {
		finish()
		t.Fatalf("gate received %d batches, want 1", len(batches))
	}

	if err := httpClient.SubmitBatch(batches[0]); err != nil {
		t.Fatalf("SubmitBatch: %s", err)
	}

	finish()

	counts := countRecordTypes(t, rotatorSettings.OutputDirectory)
	if counts["response"] != 1 {
		t.Errorf("submitted capture = %v, want one response record", counts)
	}
}

func TestUngatedRequestStillArchivesImmediately(t *testing.T) {
	rotatorSettings := defaultRotatorSettings(t)

	server := newTestImageServer(t, http.StatusOK)
	defer server.Close()

	httpClient, err := NewWARCWritingHTTPClient(HTTPClientSettings{RotatorSettings: rotatorSettings})
	if err != nil {
		t.Fatalf("Unable to init WARC writing HTTP client: %s", err)
	}
	waitForErrors := drainErrChan(t, httpClient.ErrChan)

	req, err := http.NewRequest("GET", server.URL+"/testdata/image.svg", nil)
	if err != nil {
		t.Fatal(err)
	}

	feedback := make(chan struct{}, 1)
	req = req.WithContext(WithFeedbackChannel(req.Context(), feedback))

	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	<-feedback

	httpClient.Close()
	waitForErrors()

	counts := countRecordTypes(t, rotatorSettings.OutputDirectory)
	if counts["response"] != 1 {
		t.Errorf("ungated capture = %v, want one response record", counts)
	}
}

func TestFullGateFallsBackToTheRotator(t *testing.T) {
	// A gate with no room left and nobody draining it stands in for an owner
	// that is not keeping up -- an undersized gate, or a request that took
	// more redirect hops than its buffer allows. The capture must still be
	// archived, because losing it is unrecoverable while losing the archival
	// decision only costs space.
	rotatorSettings := defaultRotatorSettings(t)

	server := newTestImageServer(t, http.StatusOK)
	defer server.Close()

	httpClient, err := NewWARCWritingHTTPClient(HTTPClientSettings{RotatorSettings: rotatorSettings})
	if err != nil {
		t.Fatalf("Unable to init WARC writing HTTP client: %s", err)
	}
	waitForErrors := drainErrChan(t, httpClient.ErrChan)

	req, err := http.NewRequest("GET", server.URL+"/testdata/image.svg", nil)
	if err != nil {
		t.Fatal(err)
	}

	gate := make(chan *RecordBatch, 1)
	gate <- &RecordBatch{} // occupies the only slot; nothing drains it

	// The feedback channel is what makes the fallback observable: it is
	// signalled by the rotator, so receiving on it proves the batch went to
	// the writer pool rather than the gate.
	feedback := make(chan struct{}, 1)
	ctx := WithArchiveGate(req.Context(), gate)
	ctx = WithFeedbackChannel(ctx, feedback)
	req = req.WithContext(ctx)

	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	select {
	case <-feedback:
	case <-time.After(10 * time.Second):
		t.Fatal("capture was neither gated nor written")
	}

	httpClient.Close()
	waitForErrors()

	if len(gate) != 1 {
		t.Errorf("gate holds %d batches, want just the pre-filled one", len(gate))
	}

	counts := countRecordTypes(t, rotatorSettings.OutputDirectory)
	if counts["response"] != 1 {
		t.Errorf("fallback capture = %v, want one response record", counts)
	}
}

func TestSubmitBatchAfterCloseReturnsAnErrorInsteadOfPanicking(t *testing.T) {
	httpClient, _, batches, finish := fetchThroughGate(t, 8)

	if len(batches) != 1 {
		finish()
		t.Fatalf("gate received %d batches, want 1", len(batches))
	}

	batch := batches[0]
	finish()

	if err := httpClient.SubmitBatch(batch); err == nil {
		t.Error("SubmitBatch after Close should report that the writer is closed")
	}

	if err := httpClient.DiscardBatch(batch); err != nil {
		t.Errorf("DiscardBatch after Close: %s", err)
	}
}

func TestDiscardBatchReleasesFeedbackWaitersAndIsIdempotent(t *testing.T) {
	client := &CustomHTTPClient{}

	feedback := make(chan struct{}, 1)
	record := NewRecord("", false)
	record.Content.Write([]byte("HTTP/1.1 200 OK\r\n\r\nbody"))

	batch := NewRecordBatch(feedback)
	batch.Records = append(batch.Records, record)

	if err := client.DiscardBatch(batch); err != nil {
		t.Fatalf("DiscardBatch: %s", err)
	}

	select {
	case <-feedback:
	default:
		t.Error("a discarded batch must release anything waiting on its FeedbackChan")
	}

	if err := client.DiscardBatch(batch); err != nil {
		t.Errorf("second DiscardBatch should be a no-op, got %s", err)
	}
}

func TestPayloadReaderSkipsTheHeaderBlock(t *testing.T) {
	record := NewRecord("", false)
	record.Content.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nthe payload"))

	payload, err := record.PayloadReader()
	if err != nil {
		t.Fatalf("PayloadReader: %s", err)
	}

	body, err := io.ReadAll(payload)
	if err != nil {
		t.Fatal(err)
	}
	if string(body) != "the payload" {
		t.Errorf("payload = %q, want %q", body, "the payload")
	}

	record.Content.Close()
}

func TestPayloadReaderReportsAMessageWithNoHeaderTerminator(t *testing.T) {
	record := NewRecord("", false)
	record.Content.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain"))

	if _, err := record.PayloadReader(); err == nil {
		t.Error("expected an error for a message with no header terminator")
	}

	record.Content.Close()
}

func TestRegisterLocalDedupeIsANoOpWhenDedupeIsOff(t *testing.T) {
	client := &CustomHTTPClient{}

	// No dedupe table exists, so this must not panic.
	client.RegisterLocalDedupe("sha1:ABC", "https://example.com/", "id", time.Now(), 10)
}

func TestGatedBatchDoesNotSignalFeedbackUntilItIsSubmitted(t *testing.T) {
	// writeWARCFromConnection closes a request's FeedbackChan on the way out
	// if the batch was never handed off, which would report the capture as
	// finished while its archival decision is still outstanding. A gated
	// handoff has to count as a handoff.
	rotatorSettings := defaultRotatorSettings(t)

	server := newTestImageServer(t, http.StatusOK)
	defer server.Close()

	httpClient, err := NewWARCWritingHTTPClient(HTTPClientSettings{RotatorSettings: rotatorSettings})
	if err != nil {
		t.Fatalf("Unable to init WARC writing HTTP client: %s", err)
	}
	waitForErrors := drainErrChan(t, httpClient.ErrChan)

	req, err := http.NewRequest("GET", server.URL+"/testdata/image.svg", nil)
	if err != nil {
		t.Fatal(err)
	}

	gate := make(chan *RecordBatch, 8)
	feedback := make(chan struct{}, 1)
	ctx := WithArchiveGate(req.Context(), gate)
	ctx = WithFeedbackChannel(ctx, feedback)
	req = req.WithContext(ctx)

	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	var batch *RecordBatch
	select {
	case batch = <-gate:
	case <-time.After(10 * time.Second):
		t.Fatal("gate never received the batch")
	}

	select {
	case <-feedback:
		t.Fatal("a gated batch signalled completion before it was archived")
	case <-time.After(250 * time.Millisecond):
	}

	if err := httpClient.SubmitBatch(batch); err != nil {
		t.Fatalf("SubmitBatch: %s", err)
	}

	select {
	case <-feedback:
	case <-time.After(10 * time.Second):
		t.Fatal("feedback never arrived after the gated batch was submitted")
	}

	httpClient.Close()
	waitForErrors()

	counts := countRecordTypes(t, rotatorSettings.OutputDirectory)
	if counts["response"] != 1 {
		t.Errorf("submitted capture = %v, want one response record", counts)
	}
}

func TestPayloadLengthExcludesTheHeaderBlock(t *testing.T) {
	record := NewRecord("", false)
	record.Content.Write([]byte("HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\n\r\nthe payload"))
	defer record.Content.Close()

	length, err := record.PayloadLength()
	if err != nil {
		t.Fatalf("PayloadLength: %s", err)
	}
	if length != int64(len("the payload")) {
		t.Errorf("PayloadLength = %d, want %d", length, len("the payload"))
	}

	// The record must still be readable from the start afterwards.
	payload, err := record.PayloadReader()
	if err != nil {
		t.Fatalf("PayloadReader after PayloadLength: %s", err)
	}
	body, _ := io.ReadAll(payload)
	if string(body) != "the payload" {
		t.Errorf("payload = %q", body)
	}
}
