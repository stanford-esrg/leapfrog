package modules

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeRecord and fakeRevisit record which terminal call the ledger made, so
// tests can assert the policy without a WARC writer.
type fakeRecord struct {
	mu sync.Mutex

	uri     string
	payload string

	submitted int
	discarded int
	readers   int
	readErr   error
	submitErr error
}

func newRecord(uri, payload string) *fakeRecord {
	return &fakeRecord{uri: uri, payload: payload}
}

func (f *fakeRecord) Submit() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submitted++
	return f.submitErr
}

func (f *fakeRecord) Discard() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discarded++
	return nil
}

func (f *fakeRecord) PayloadBytes() int { return len(f.payload) }

func (f *fakeRecord) Referent() Referent {
	return Referent{TargetURI: f.uri, Date: time.Unix(0, 0), RecordID: "id-" + f.uri}
}

func (f *fakeRecord) PayloadReader() (io.Reader, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readers++
	if f.readErr != nil {
		return nil, f.readErr
	}
	return strings.NewReader(f.payload), nil
}

func (f *fakeRecord) counts() (submitted, discarded int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submitted, f.discarded
}

type fakeRevisit struct {
	mu sync.Mutex

	uri string

	submittedAs []Referent
	promoted    []string
	discarded   int
}

func newRevisit(uri string) *fakeRevisit {
	return &fakeRevisit{uri: uri}
}

func (f *fakeRevisit) SubmitAs(ref Referent) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.submittedAs = append(f.submittedAs, ref)
	return nil
}

func (f *fakeRevisit) Promote(payload io.Reader, payloadBytes int) error {
	body, err := io.ReadAll(payload)
	if err != nil {
		return err
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	if len(body) != payloadBytes {
		return fmt.Errorf("promote %s: payload %d bytes, declared %d", f.uri, len(body), payloadBytes)
	}
	f.promoted = append(f.promoted, string(body))
	return nil
}

func (f *fakeRevisit) Discard() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.discarded++
	return nil
}

func (f *fakeRevisit) Referent() Referent {
	return Referent{TargetURI: f.uri, Date: time.Unix(0, 0), RecordID: "id-" + f.uri}
}

func (f *fakeRevisit) state() (submittedAs []Referent, promoted []string, discarded int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Referent(nil), f.submittedAs...), append([]string(nil), f.promoted...), f.discarded
}

// terminalCalls counts the terminal calls made on a record; the ledger must
// make exactly one per record by the time it is settled.
func (f *fakeRecord) terminalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.submitted + f.discarded
}

func (f *fakeRevisit) terminalCalls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.submittedAs) + len(f.promoted) + f.discarded
}

func newTestLedger(t *testing.T) *ArchiveLedger {
	t.Helper()
	ledger := NewArchiveLedger(0)
	ledger.OnError = func(err error) { t.Logf("ledger error: %v", err) }
	return ledger
}

// assertDrained checks that nothing is still held and no bytes are retained.
func assertDrained(t *testing.T, ledger *ArchiveLedger) {
	t.Helper()

	ledger.mu.Lock()
	defer ledger.mu.Unlock()

	if ledger.retainedBytes != 0 {
		t.Errorf("ledger still holding %d retained bytes", ledger.retainedBytes)
	}

	for digest, state := range ledger.digests {
		if state.held != nil && !state.held.settled {
			t.Errorf("digest %s still holds an unsettled record", digest)
		}
		for _, waiter := range state.waiters {
			if !waiter.settled {
				t.Errorf("digest %s still has an unsettled waiter", digest)
			}
		}
	}
}

// ---------- policy row 1 (see ArchiveLedger): first capture, wanted ----------

func TestFirstCaptureKeptIsWritten(t *testing.T) {
	ledger := newTestLedger(t)
	rec := newRecord("https://a.example/x.js", "payload")

	ledger.RegisterFirstCapture("sha1:P", rec).Resolve(true)

	if submitted, discarded := rec.counts(); submitted != 1 || discarded != 0 {
		t.Fatalf("submitted=%d discarded=%d, want 1/0", submitted, discarded)
	}
	if ref, ok := ledger.Lookup("sha1:P"); !ok || ref.TargetURI != "https://a.example/x.js" {
		t.Fatalf("referent = %+v ok=%v", ref, ok)
	}
	assertDrained(t, ledger)
}

// ---------- policy row 2: first capture, not wanted ----------

func TestFirstCaptureDroppedIsHeldThenDiscardedAtFlush(t *testing.T) {
	ledger := newTestLedger(t)
	rec := newRecord("https://a.example/x.js", "payload")

	ledger.RegisterFirstCapture("sha1:P", rec).Resolve(false)

	// Held, not discarded: a later revisit may still need these bytes.
	if calls := rec.terminalCalls(); calls != 0 {
		t.Fatalf("record settled too early: %d terminal calls", calls)
	}

	ledger.FlushPending(true)

	if submitted, discarded := rec.counts(); submitted != 0 || discarded != 1 {
		t.Fatalf("submitted=%d discarded=%d, want 0/1", submitted, discarded)
	}
	assertDrained(t, ledger)
}

// ---------- policy row 3: revisit, referent kept ----------

func TestRevisitWithKeptReferentIsWrittenWithoutConsultingItsVerdict(t *testing.T) {
	for _, verdict := range []bool{true, false} {
		t.Run(fmt.Sprintf("verdict=%v", verdict), func(t *testing.T) {
			ledger := newTestLedger(t)
			rec := newRecord("https://a.example/x.js", "payload")
			ledger.RegisterFirstCapture("sha1:P", rec).Resolve(true)

			rev := newRevisit("https://b.example/x.js")
			ledger.RegisterRevisit("sha1:P", rec.Referent(), rev).Resolve(verdict)

			submittedAs, promoted, discarded := rev.state()
			if len(submittedAs) != 1 || len(promoted) != 0 || discarded != 0 {
				t.Fatalf("submittedAs=%v promoted=%v discarded=%d", submittedAs, promoted, discarded)
			}
			if submittedAs[0].TargetURI != "https://a.example/x.js" {
				t.Fatalf("revisit points at %q, want the kept first capture", submittedAs[0].TargetURI)
			}
			assertDrained(t, ledger)
		})
	}
}

// ---------- policy row 4: revisit wanted, referent dropped -> promote ----------

func TestRevisitIsPromotedWhenItsReferentWasDropped(t *testing.T) {
	ledger := newTestLedger(t)

	rec := newRecord("https://a.example/x.js", "the payload bytes")
	ledger.RegisterFirstCapture("sha1:P", rec).Resolve(false)

	rev := newRevisit("https://b.example/x.js")
	ledger.RegisterRevisit("sha1:P", rec.Referent(), rev).Resolve(true)

	_, promoted, discarded := rev.state()
	if len(promoted) != 1 || discarded != 0 {
		t.Fatalf("promoted=%v discarded=%d, want one promotion", promoted, discarded)
	}
	if promoted[0] != "the payload bytes" {
		t.Fatalf("promoted payload = %q", promoted[0])
	}

	// The held record is released once its bytes live in the promoted record.
	if submitted, dropped := rec.counts(); submitted != 0 || dropped != 1 {
		t.Fatalf("held record submitted=%d discarded=%d, want 0/1", submitted, dropped)
	}
	if ledger.Counters().Promoted != 1 {
		t.Fatalf("Promoted counter = %d", ledger.Counters().Promoted)
	}
	assertDrained(t, ledger)
}

// ---------- policy row 5: revisit not wanted, referent dropped ----------

func TestRevisitIsDiscardedWhenBothItAndItsReferentAreUnwanted(t *testing.T) {
	ledger := newTestLedger(t)

	rec := newRecord("https://a.example/x.js", "payload")
	ledger.RegisterFirstCapture("sha1:P", rec).Resolve(false)

	rev := newRevisit("https://b.example/x.js")
	ledger.RegisterRevisit("sha1:P", rec.Referent(), rev).Resolve(false)

	submittedAs, promoted, discarded := rev.state()
	if len(submittedAs) != 0 || len(promoted) != 0 || discarded != 1 {
		t.Fatalf("submittedAs=%v promoted=%v discarded=%d, want a discard", submittedAs, promoted, discarded)
	}

	ledger.FlushPending(true)

	if submitted, dropped := rec.counts(); submitted != 0 || dropped != 1 {
		t.Fatalf("held record submitted=%d discarded=%d, want 0/1", submitted, dropped)
	}
	assertDrained(t, ledger)
}

// ---------- queue-and-wait ----------

func TestRevisitOnPendingReferentWaitsAndIsSettledByTheReferent(t *testing.T) {
	ledger := newTestLedger(t)

	rec := newRecord("https://a.example/x.js", "payload")
	first := ledger.RegisterFirstCapture("sha1:P", rec)

	rev := newRevisit("https://b.example/x.js")
	queued := ledger.RegisterRevisit("sha1:P", rec.Referent(), rev)

	if calls := rev.terminalCalls(); calls != 0 {
		t.Fatalf("queued revisit settled early: %d calls", calls)
	}

	first.Resolve(true)

	submittedAs, _, _ := rev.state()
	if len(submittedAs) != 1 || submittedAs[0].TargetURI != "https://a.example/x.js" {
		t.Fatalf("queued revisit not drained: %v", submittedAs)
	}

	// The revisit's own worker resolves later; that must not write it twice.
	queued.Resolve(true)
	if calls := rev.terminalCalls(); calls != 1 {
		t.Fatalf("revisit got %d terminal calls, want exactly 1", calls)
	}
	if ledger.Counters().LateResolves != 1 {
		t.Fatalf("LateResolves = %d, want 1", ledger.Counters().LateResolves)
	}
	assertDrained(t, ledger)
}

func TestQueuedRevisitWithVerdictIsPromotedWhenReferentIsDropped(t *testing.T) {
	ledger := newTestLedger(t)

	rec := newRecord("https://a.example/x.js", "bytes")
	first := ledger.RegisterFirstCapture("sha1:P", rec)

	rev := newRevisit("https://b.example/x.js")
	queued := ledger.RegisterRevisit("sha1:P", rec.Referent(), rev)

	// The revisit's verdict lands first; the referent is still undecided.
	queued.Resolve(true)
	if calls := rev.terminalCalls(); calls != 0 {
		t.Fatalf("revisit settled before its referent: %d calls", calls)
	}

	first.Resolve(false)

	_, promoted, _ := rev.state()
	if len(promoted) != 1 || promoted[0] != "bytes" {
		t.Fatalf("expected promotion on referent drop, got %v", promoted)
	}
	assertDrained(t, ledger)
}

// ---------- promotion repoints the digest ----------

func TestPromotionRepointsSoAThirdSightingReferencesTheNewHolder(t *testing.T) {
	ledger := newTestLedger(t)

	first := newRecord("https://a.example/x.js", "bytes")
	ledger.RegisterFirstCapture("sha1:P", first).Resolve(false)

	second := newRevisit("https://b.example/x.js")
	ledger.RegisterRevisit("sha1:P", first.Referent(), second).Resolve(true)

	third := newRevisit("https://c.example/x.js")
	ledger.RegisterRevisit("sha1:P", first.Referent(), third).Resolve(true)

	submittedAs, promoted, _ := third.state()
	if len(promoted) != 0 {
		t.Fatalf("third sighting should not promote again: %v", promoted)
	}
	if len(submittedAs) != 1 {
		t.Fatalf("third sighting = %v, want one revisit", submittedAs)
	}
	if submittedAs[0].TargetURI != "https://b.example/x.js" {
		t.Fatalf("third sighting points at %q, want the promoted record", submittedAs[0].TargetURI)
	}
	if ledger.Counters().Promoted != 1 {
		t.Fatalf("Promoted = %d, want exactly 1", ledger.Counters().Promoted)
	}
	assertDrained(t, ledger)
}

func TestOnlyTheFirstWantedWaiterIsPromoted(t *testing.T) {
	ledger := newTestLedger(t)

	rec := newRecord("https://a.example/x.js", "bytes")
	first := ledger.RegisterFirstCapture("sha1:P", rec)

	revB := newRevisit("https://b.example/x.js")
	revC := newRevisit("https://c.example/x.js")
	ledger.RegisterRevisit("sha1:P", rec.Referent(), revB).Resolve(true)
	ledger.RegisterRevisit("sha1:P", rec.Referent(), revC).Resolve(true)

	first.Resolve(false)

	_, promotedB, _ := revB.state()
	submittedC, promotedC, _ := revC.state()

	if len(promotedB) != 1 {
		t.Fatalf("first waiter should carry the payload, got %v", promotedB)
	}
	if len(promotedC) != 0 || len(submittedC) != 1 {
		t.Fatalf("second waiter should be a revisit, got submitted=%v promoted=%v", submittedC, promotedC)
	}
	if submittedC[0].TargetURI != "https://b.example/x.js" {
		t.Fatalf("second waiter points at %q, want the promoted record", submittedC[0].TargetURI)
	}
	assertDrained(t, ledger)
}

// ---------- unknown digests ----------

func TestRevisitForUnknownDigestIsWrittenAgainstTheReferentItArrivedWith(t *testing.T) {
	ledger := newTestLedger(t)

	external := Referent{TargetURI: "https://page.example/", Date: time.Unix(0, 0), RecordID: "id-page"}
	rev := newRevisit("https://other.example/")

	ledger.RegisterRevisit("sha1:UNSEEN", external, rev).Resolve(false)

	submittedAs, _, discarded := rev.state()
	if len(submittedAs) != 1 || discarded != 0 {
		t.Fatalf("submittedAs=%v discarded=%d, want one revisit", submittedAs, discarded)
	}
	if submittedAs[0].TargetURI != "https://page.example/" {
		t.Fatalf("revisit points at %q", submittedAs[0].TargetURI)
	}
	if ledger.Counters().AdoptedExternalReferent != 1 {
		t.Fatalf("AdoptedExternalReferent = %d", ledger.Counters().AdoptedExternalReferent)
	}
	assertDrained(t, ledger)
}

func TestRevisitWithNoUsableReferentIsDiscardedRatherThanDangling(t *testing.T) {
	ledger := newTestLedger(t)

	var reported []error
	ledger.OnError = func(err error) { reported = append(reported, err) }

	rev := newRevisit("https://other.example/")
	ledger.RegisterRevisit("sha1:UNSEEN", Referent{}, rev).Resolve(true)

	submittedAs, _, discarded := rev.state()
	if len(submittedAs) != 0 || discarded != 1 {
		t.Fatalf("submittedAs=%v discarded=%d, want a discard", submittedAs, discarded)
	}
	if len(reported) == 0 {
		t.Fatal("expected an error report for a referent-less revisit")
	}
}

// ---------- retention cap ----------

func TestCapBreachSubmitsTheOldestHolderAndFailsOpen(t *testing.T) {
	ledger := NewArchiveLedger(10)
	ledger.OnError = func(err error) { t.Logf("ledger error: %v", err) }

	oldest := newRecord("https://a.example/1", "aaaaaa") // 6 bytes
	newer := newRecord("https://a.example/2", "bbbbbb")  // 6 bytes, breaches 10

	first := ledger.RegisterFirstCapture("sha1:1", oldest)
	ledger.RegisterFirstCapture("sha1:2", newer)

	if submitted, _ := oldest.counts(); submitted != 1 {
		t.Fatalf("oldest holder should have been submitted on cap breach, submitted=%d", submitted)
	}
	if submitted, _ := newer.counts(); submitted != 0 {
		t.Fatalf("newer holder should still be held, submitted=%d", submitted)
	}
	if ledger.Counters().FailedOpen != 1 {
		t.Fatalf("FailedOpen = %d, want 1", ledger.Counters().FailedOpen)
	}

	// A late verdict on the evicted record must not settle it again.
	first.Resolve(false)
	if calls := oldest.terminalCalls(); calls != 1 {
		t.Fatalf("evicted record got %d terminal calls, want 1", calls)
	}
}

func TestCapBreachOnARetainedRecordSubmitsItAnyway(t *testing.T) {
	ledger := NewArchiveLedger(8)
	ledger.OnError = func(err error) { t.Logf("ledger error: %v", err) }

	dropped := newRecord("https://a.example/1", "aaaaaa")
	ledger.RegisterFirstCapture("sha1:1", dropped).Resolve(false)

	rev := newRevisit("https://b.example/1")
	ledger.RegisterRevisit("sha1:1", dropped.Referent(), rev)

	// Another holder breaches the cap and forces the retained record out.
	other := newRecord("https://a.example/2", "bbbbbb")
	ledger.RegisterFirstCapture("sha1:2", other)

	if submitted, discarded := dropped.counts(); submitted != 1 || discarded != 0 {
		t.Fatalf("retained record submitted=%d discarded=%d, want 1/0", submitted, discarded)
	}

	submittedAs, promoted, _ := rev.state()
	if len(promoted) != 0 || len(submittedAs) != 1 {
		t.Fatalf("waiter should become a plain revisit: submitted=%v promoted=%v", submittedAs, promoted)
	}
	if submittedAs[0].TargetURI != "https://a.example/1" {
		t.Fatalf("waiter points at %q", submittedAs[0].TargetURI)
	}
}

// ---------- flush ----------

func TestFlushKeepsUndecidedFirstCaptures(t *testing.T) {
	ledger := newTestLedger(t)

	rec := newRecord("https://a.example/x.js", "payload")
	decision := ledger.RegisterFirstCapture("sha1:P", rec)

	ledger.FlushPending(true)

	if submitted, discarded := rec.counts(); submitted != 1 || discarded != 0 {
		t.Fatalf("submitted=%d discarded=%d, want 1/0", submitted, discarded)
	}
	if ledger.Counters().FailedOpen != 1 {
		t.Fatalf("FailedOpen = %d, want 1", ledger.Counters().FailedOpen)
	}

	decision.Resolve(false)
	if calls := rec.terminalCalls(); calls != 1 {
		t.Fatalf("record got %d terminal calls after flush, want 1", calls)
	}
	assertDrained(t, ledger)
}

func TestFlushPromotesAnUndecidedWaiterOnADroppedReferent(t *testing.T) {
	ledger := newTestLedger(t)

	rec := newRecord("https://a.example/x.js", "bytes")
	ledger.RegisterFirstCapture("sha1:P", rec).Resolve(false)

	rev := newRevisit("https://b.example/x.js")
	ledger.RegisterRevisit("sha1:P", rec.Referent(), rev)

	ledger.FlushPending(true)

	_, promoted, discarded := rev.state()
	if len(promoted) != 1 || discarded != 0 {
		t.Fatalf("promoted=%v discarded=%d, want the waiter kept via promotion", promoted, discarded)
	}
	assertDrained(t, ledger)
}

func TestFlushWithoutKeepAllDiscardsUndecidedWaiters(t *testing.T) {
	ledger := newTestLedger(t)

	rec := newRecord("https://a.example/x.js", "bytes")
	ledger.RegisterFirstCapture("sha1:P", rec).Resolve(false)

	rev := newRevisit("https://b.example/x.js")
	ledger.RegisterRevisit("sha1:P", rec.Referent(), rev)

	ledger.FlushPending(false)

	_, promoted, discarded := rev.state()
	if len(promoted) != 0 || discarded != 1 {
		t.Fatalf("promoted=%v discarded=%d, want a discard", promoted, discarded)
	}
	if submitted, dropped := rec.counts(); submitted != 0 || dropped != 1 {
		t.Fatalf("held record submitted=%d discarded=%d, want 0/1", submitted, dropped)
	}
	assertDrained(t, ledger)
}

// ---------- error paths ----------

func TestPromotionFailureDiscardsRatherThanWritingAnEmptyResponse(t *testing.T) {
	ledger := newTestLedger(t)

	var reported []error
	ledger.OnError = func(err error) { reported = append(reported, err) }

	rec := newRecord("https://a.example/x.js", "bytes")
	rec.readErr = errors.New("spool gone")
	ledger.RegisterFirstCapture("sha1:P", rec).Resolve(false)

	rev := newRevisit("https://b.example/x.js")
	ledger.RegisterRevisit("sha1:P", rec.Referent(), rev).Resolve(true)

	_, promoted, discarded := rev.state()
	if len(promoted) != 0 || discarded != 1 {
		t.Fatalf("promoted=%v discarded=%d, want a discard", promoted, discarded)
	}
	if len(reported) == 0 {
		t.Fatal("expected the payload error to be reported")
	}
	if ledger.Counters().Errors == 0 {
		t.Fatal("expected the error to be counted")
	}
}

func TestSubmitErrorsAreCountedNotSwallowed(t *testing.T) {
	ledger := newTestLedger(t)

	var reported []error
	ledger.OnError = func(err error) { reported = append(reported, err) }

	rec := newRecord("https://a.example/x.js", "payload")
	rec.submitErr = errors.New("rotator closed")

	ledger.RegisterFirstCapture("sha1:P", rec).Resolve(true)

	if len(reported) != 1 || ledger.Counters().Errors != 1 {
		t.Fatalf("reported=%v Errors=%d", reported, ledger.Counters().Errors)
	}
}

// ---------- concurrency ----------

func TestLedgerUnderConcurrentRegistrationsOnSharedDigests(t *testing.T) {
	ledger := NewArchiveLedger(0)
	ledger.OnError = func(err error) { t.Errorf("unexpected ledger error: %v", err) }

	const (
		digests      = 8
		perDigest    = 24
		payloadBytes = 32
	)

	records := make([][]*fakeRecord, digests)
	revisits := make([][]*fakeRevisit, digests)

	var wg sync.WaitGroup

	for d := 0; d < digests; d++ {
		digest := fmt.Sprintf("sha1:%d", d)
		payload := strings.Repeat("x", payloadBytes)
		firstRec := newRecord(fmt.Sprintf("https://first%d.example/", d), payload)
		records[d] = []*fakeRecord{firstRec}
		revisits[d] = make([]*fakeRevisit, perDigest)

		// Even digests kept, odd dropped, racing against their revisits.
		keep := d%2 == 0
		first := ledger.RegisterFirstCapture(digest, firstRec)

		for i := 0; i < perDigest; i++ {
			rev := newRevisit(fmt.Sprintf("https://r%d-%d.example/", d, i))
			revisits[d][i] = rev

			wg.Add(1)
			go func(i int, rev *fakeRevisit) {
				defer wg.Done()
				decision := ledger.RegisterRevisit(digest, firstRec.Referent(), rev)
				decision.Resolve(i%3 != 0)
			}(i, rev)
		}

		wg.Add(1)
		go func(first *ArchiveDecision, keep bool) {
			defer wg.Done()
			first.Resolve(keep)
		}(first, keep)
	}

	wg.Wait()
	ledger.FlushPending(true)

	for d := 0; d < digests; d++ {
		for _, rec := range records[d] {
			if calls := rec.terminalCalls(); calls != 1 {
				t.Errorf("digest %d record got %d terminal calls, want 1", d, calls)
			}
		}
		for i, rev := range revisits[d] {
			if calls := rev.terminalCalls(); calls != 1 {
				t.Errorf("digest %d revisit %d got %d terminal calls, want 1", d, i, calls)
			}
		}
	}

	// No record may point at a referent that was never written.
	written := map[string]bool{}
	for d := 0; d < digests; d++ {
		for _, rec := range records[d] {
			if submitted, _ := rec.counts(); submitted > 0 {
				written[rec.Referent().TargetURI] = true
			}
		}
		for _, rev := range revisits[d] {
			if _, promoted, _ := rev.state(); len(promoted) > 0 {
				written[rev.Referent().TargetURI] = true
			}
		}
	}
	for d := 0; d < digests; d++ {
		for i, rev := range revisits[d] {
			submittedAs, _, _ := rev.state()
			for _, ref := range submittedAs {
				if !written[ref.TargetURI] {
					t.Errorf("digest %d revisit %d points at unwritten %q", d, i, ref.TargetURI)
				}
			}
		}
	}

	assertDrained(t, ledger)

	if got := ledger.Counters().Errors; got != 0 {
		t.Errorf("Errors = %d, want 0", got)
	}
}
