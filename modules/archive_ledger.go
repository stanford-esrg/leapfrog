package modules

import (
	"fmt"
	"io"
	"sort"
	"sync"
	"time"
)

// Referent identifies the record that holds a given payload. A revisit record
// is a headers-only WARC record that, instead of repeating a payload already
// archived, points at the record holding it (its referent). The fields fill
// the revisit's WARC-Refers-To-Target-URI, WARC-Refers-To-Date and
// WARC-Refers-To headers.
type Referent struct {
	TargetURI string
	Date      time.Time
	RecordID  string
}

func (r Referent) valid() bool { return r.TargetURI != "" }

// PendingRecord is a payload-bearing WARC response record awaiting an
// archival decision. The ledger calls exactly one of Submit/Discard on it.
type PendingRecord interface {
	Submit() error
	Discard() error

	// PayloadBytes is the payload size, counted against the retention cap.
	PayloadBytes() int

	// Referent identifies this record, for revisits to point at once it is
	// submitted.
	Referent() Referent

	// PayloadReader returns the payload body from the start, for promoting a
	// revisit. The record keeps ownership of the reader.
	PayloadReader() (io.Reader, error)
}

// PendingRevisit is a headers-only record referring to a payload captured
// elsewhere. The ledger calls exactly one of SubmitAs/Promote/Discard on it.
type PendingRevisit interface {
	// SubmitAs writes the record as a revisit pointing at ref, which may
	// differ from the referent it was built against if a promotion moved the
	// payload.
	SubmitAs(ref Referent) error

	// Promote writes the record as a full response: its own headers plus
	// payload, used when its referent was dropped but this record is wanted.
	Promote(payload io.Reader, payloadBytes int) error

	Discard() error

	// Referent is where this record lives once promoted.
	Referent() Referent
}

// archiveStatus is the ledger's state for one payload digest: the hash of a
// response body (its WARC-Payload-Digest), by which identical payloads are
// matched. A digest's first capture is the first registered record that
// carries the payload itself.
type archiveStatus int

const (
	// statusPending: a first capture is registered and undecided; revisits
	// queue behind it.
	statusPending archiveStatus = iota

	// statusKept: a record holding the payload was submitted; later revisits
	// are written unconditionally.
	statusKept

	// statusRetained: the first capture was dropped but is still held, so a
	// wanted revisit can be promoted with its payload, or the record can still
	// be submitted unchanged if the retention cap forces it out.
	statusRetained

	// statusDiscarded: terminal, reached only at flush.
	statusDiscarded
)

// ArchiveLedger decides, per payload digest, which records reach the archive.
// Each record's verdict (keep or drop, from post-parse filtering; see
// FilterPostparse) arrives only once its response has been parsed, or for a
// script once the page's JavaScript has run. By then other captures of the
// same payload may already be registered as revisits pointing at it, so
// dropping a record is not a local decision. Policy:
//
//	first capture, wanted      -> write the response
//	first capture, not wanted  -> hold the record (see statusRetained)
//	revisit, referent kept     -> write the revisit, verdict not consulted
//	revisit, referent dropped, wanted     -> promote: this record's headers
//	                                         plus the held payload
//	revisit, referent dropped, not wanted -> discard
//
// A revisit whose referent is undecided queues behind it, and is settled by
// whichever goroutine first has enough to decide: the referent's Resolve if
// the referent is kept; once it is dropped, the revisit's own Resolve, or
// another waiter's promotion, which it then points at. No caller blocks, and
// waiting is one level deep, so it cannot deadlock.
//
// Ambiguity (unknown digest, cap breach, shutdown) resolves toward keeping,
// which the counters call failing open. Record writes can block on gowarc's
// writer pool, so they run after the mutex is released.
type ArchiveLedger struct {
	mu sync.Mutex

	digests map[string]*digestState

	// retainedBytes is the payload total held (pending plus retained),
	// bounded by RetentionCap; a cap of zero or less means no bound.
	retainedBytes int64
	RetentionCap  int64

	// seq orders registrations so a cap breach can evict the oldest holder.
	seq uint64

	// OnError receives record Submit/Discard/Promote errors. Nil discards
	// them; they are counted either way.
	OnError func(error)

	counters ArchiveCounters
}

// ArchiveCounters is a snapshot of the ledger's activity. Kept counts
// payload-bearing records written, Dropped counts records of either kind
// discarded, and Promoted counts promotions attempted.
type ArchiveCounters struct {
	FirstCaptures   int
	Revisits        int
	Kept            int
	Dropped         int
	Promoted        int
	RevisitsWritten int

	// FailedOpen counts records kept without a real decision: cap breach,
	// flush with a decision outstanding, or an unknown digest.
	FailedOpen int

	// AdoptedExternalReferent counts revisits written against the referent
	// they arrived with, for digests with no registered first capture.
	AdoptedExternalReferent int

	// DuplicateFirstCaptures counts second first captures registered while
	// the first was still pending.
	DuplicateFirstCaptures int

	// LateResolves counts Resolve calls on already-settled records, the
	// normal outcome for a queued revisit.
	LateResolves int

	Errors int

	PeakRetainedBytes int64
}

// digestState is what the ledger knows about one payload digest. referent is
// where revisits of it point: set once a record holding the payload is kept,
// or adopted from an arriving revisit, and empty before that.
type digestState struct {
	status   archiveStatus
	referent Referent

	// held is the first capture, kept alive while pending or retained.
	held *ArchiveDecision

	// waiters are queued revisits, in arrival order.
	waiters []*ArchiveDecision
}

// ArchiveDecision is one registered record awaiting a verdict. Resolve must
// be called once by the owning worker; it is a no-op if the ledger already
// settled the record. A record is settled once the ledger has chosen its one
// terminal call (submit, promote or discard).
type ArchiveDecision struct {
	ledger *ArchiveLedger
	digest string
	seq    uint64

	// Exactly one of rec (a first capture) and rev (a revisit) is set.
	rec PendingRecord
	rev PendingRevisit

	// external is the referent a revisit arrived with.
	external Referent

	// Set by Resolve, so a queued revisit's verdict can be acted on later,
	// when its referent is dropped (see drainWaitersLocked).
	verdictKnown bool
	verdictKeep  bool

	// settled guarantees exactly one terminal call per record.
	settled bool

	// onResolved runs outside the lock, on the settling goroutine, once the
	// record's fate is known.
	onResolved func(archived bool)
}

// OnResolved registers fn to run once this record's fate is known; archived
// is false if the record was discarded or its promotion failed. Setting it
// twice replaces the previous callback. fn only runs if set before the record
// is settled, and a revisit of an already-kept payload is settled during
// registration.
func (d *ArchiveDecision) OnResolved(fn func(archived bool)) *ArchiveDecision {
	if d == nil {
		return d
	}

	d.ledger.mu.Lock()
	d.onResolved = fn
	d.ledger.mu.Unlock()

	return d
}

// NewArchiveLedger returns an empty ledger that holds at most retentionCap
// bytes of undecided or dropped payloads; zero or less means no cap.
func NewArchiveLedger(retentionCap int64) *ArchiveLedger {
	return &ArchiveLedger{
		digests:      make(map[string]*digestState),
		RetentionCap: retentionCap,
	}
}

// Counters returns a snapshot.
func (l *ArchiveLedger) Counters() ArchiveCounters {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.counters
}

// Lookup reports what the ledger knows about a digest. Unlike gowarc's dedupe
// table it counts pending payloads as seen, so a concurrent second capture
// becomes a revisit rather than a second full record. The returned referent
// is empty until a record holding the payload is kept.
func (l *ArchiveLedger) Lookup(digest string) (Referent, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()

	state := l.digests[digest]
	if state == nil {
		return Referent{}, false
	}
	return state.referent, true
}

// RegisterFirstCapture takes ownership of a payload-bearing record. The
// returned decision must be resolved exactly once. The payload counts against
// RetentionCap until settled, so registering can force out (write) the oldest
// held record.
func (l *ArchiveLedger) RegisterFirstCapture(digest string, rec PendingRecord) *ArchiveDecision {
	l.mu.Lock()

	l.seq++
	decision := &ArchiveDecision{
		ledger: l,
		digest: digest,
		seq:    l.seq,
		rec:    rec,
	}

	l.counters.FirstCaptures++

	state := l.digests[digest]
	if state == nil {
		state = &digestState{status: statusPending}
		l.digests[digest] = state
		state.held = decision
	} else {
		// Two concurrent fetches of the same bytes: both are decided
		// independently, possibly archiving two full copies.
		l.counters.DuplicateFirstCaptures++
	}

	l.hold(rec.PayloadBytes())
	actions := l.enforceCapLocked()
	l.mu.Unlock()

	runArchiveActions(l, actions)
	return decision
}

// RegisterRevisit takes ownership of a headers-only record referring to
// digest. external is the referent the record arrived with, used when the
// ledger has no first capture for the digest. A revisit of a kept payload is
// written immediately; one whose first capture is undecided or dropped queues
// until a verdict settles it.
func (l *ArchiveLedger) RegisterRevisit(digest string, external Referent, rev PendingRevisit) *ArchiveDecision {
	l.mu.Lock()

	l.seq++
	decision := &ArchiveDecision{
		ledger:   l,
		digest:   digest,
		seq:      l.seq,
		rev:      rev,
		external: external,
	}

	l.counters.Revisits++

	state := l.digests[digest]
	if state == nil {
		// No registered first capture (e.g. a page record, archived
		// immediately): trust the referent the record arrived with.
		state = &digestState{status: statusKept, referent: external}
		l.digests[digest] = state
		l.counters.AdoptedExternalReferent++
	}

	var actions []func()

	switch state.status {
	case statusKept:
		actions = append(actions, l.submitRevisitLocked(decision, state.referent))

	case statusPending, statusRetained:
		// Without its own verdict the revisit can be neither promoted nor
		// discarded yet; Resolve settles it.
		state.waiters = append(state.waiters, decision)

	case statusDiscarded:
		// Finalised at flush, so there is no payload to promote with.
		l.counters.FailedOpen++
		actions = append(actions, l.submitRevisitLocked(decision, external))
	}

	l.mu.Unlock()
	runArchiveActions(l, actions)

	return decision
}

// Resolve applies a verdict to one registered record. On a record the ledger
// already settled (normal for a queued revisit) it is a counted no-op.
func (d *ArchiveDecision) Resolve(keep bool) {
	if d == nil {
		return
	}

	l := d.ledger

	l.mu.Lock()

	if d.settled {
		l.counters.LateResolves++
		l.mu.Unlock()
		return
	}

	d.verdictKnown = true
	d.verdictKeep = keep

	var actions []func()
	if d.rec != nil {
		actions = l.resolveFirstCaptureLocked(d, keep)
	} else {
		actions = l.resolveRevisitLocked(d, keep)
	}

	l.mu.Unlock()
	runArchiveActions(l, actions)
}

// resolveFirstCaptureLocked settles a payload-bearing record and, on a keep,
// everything queued behind it.
func (l *ArchiveLedger) resolveFirstCaptureLocked(d *ArchiveDecision, keep bool) []func() {
	state := l.digests[d.digest]
	if state == nil {
		// Unreachable: registration always creates the state. Fail open.
		l.counters.FailedOpen++
		return []func(){l.submitRecordLocked(d)}
	}

	if !keep {
		// Held, not discarded: a later wanted revisit needs these bytes.
		state.status = statusRetained
		state.held = d
		return l.drainWaitersLocked(state)
	}

	state.status = statusKept
	state.referent = d.rec.Referent()
	state.held = nil

	actions := []func(){l.submitRecordLocked(d)}
	l.release(d.rec.PayloadBytes())

	// Every queued revisit is now writable regardless of its own verdict.
	for _, waiter := range state.waiters {
		actions = append(actions, l.submitRevisitLocked(waiter, state.referent))
	}
	state.waiters = nil

	return actions
}

// resolveRevisitLocked settles a revisit whose referent was dropped, or
// records the verdict for one still waiting on an undecided referent. Only
// queued revisits reach here, so only the pending and retained cases are live;
// the others are defensive.
func (l *ArchiveLedger) resolveRevisitLocked(d *ArchiveDecision, keep bool) []func() {
	state := l.digests[d.digest]
	if state == nil {
		l.counters.FailedOpen++
		return []func(){l.submitRevisitLocked(d, d.external)}
	}

	switch state.status {
	case statusPending:
		// Acted on when the referent resolves.
		return nil

	case statusRetained:
		return l.settleAgainstRetainedLocked(state, d, keep)

	case statusKept:
		return []func(){l.submitRevisitLocked(d, state.referent)}

	default:
		l.counters.FailedOpen++
		return []func(){l.submitRevisitLocked(d, d.external)}
	}
}

// settleAgainstRetainedLocked applies the referent-was-dropped branch to one
// revisit: promote it if wanted, discard it otherwise.
func (l *ArchiveLedger) settleAgainstRetainedLocked(
	state *digestState,
	d *ArchiveDecision,
	keep bool,
) []func() {
	state.waiters = removeDecision(state.waiters, d)

	if !keep {
		return []func(){l.discardRevisitLocked(d)}
	}

	held := state.held
	if held == nil || held.rec == nil {
		// Nothing to promote with: fail open against the arrival referent.
		l.counters.FailedOpen++
		return []func(){l.submitRevisitLocked(d, d.external)}
	}

	promote := l.promoteRevisitLocked(d, held.rec)

	// Later revisits point at the promoted record; the held one is freed.
	state.status = statusKept
	state.referent = d.rev.Referent()
	state.held = nil

	actions := []func(){promote, l.discardRecordLocked(held)}
	l.release(held.rec.PayloadBytes())

	// The other waiters become revisits of the promoted record, except those
	// already resolved as unwanted. Waiters with no verdict yet are written.
	for _, waiter := range state.waiters {
		if waiter.verdictKnown && !waiter.verdictKeep {
			actions = append(actions, l.discardRevisitLocked(waiter))
			continue
		}
		actions = append(actions, l.submitRevisitLocked(waiter, state.referent))
	}
	state.waiters = nil

	return actions
}

// drainWaitersLocked settles every queued revisit that already has a verdict,
// for a digest whose referent was just dropped. Waiters without a verdict stay
// queued until their own Resolve.
func (l *ArchiveLedger) drainWaitersLocked(state *digestState) []func() {
	var actions []func()

	// Iterate over a copy: settleAgainstRetainedLocked filters state.waiters
	// in place.
	for _, waiter := range append([]*ArchiveDecision(nil), state.waiters...) {
		if !waiter.verdictKnown {
			continue
		}
		actions = append(actions, l.settleAgainstRetainedLocked(state, waiter, waiter.verdictKeep)...)
		if state.status == statusKept {
			// A promotion happened and took the remaining waiters with it.
			break
		}
	}

	return actions
}

// FlushPending settles everything outstanding. Call it once, after all
// workers return and before the WARC client is closed (a later submit writes
// to a closed channel). Undecided first captures are always written. For a
// dropped first capture, keepAll decides whether its undecided revisits are
// kept (one is promoted to carry the payload) or discarded; with none, the
// held record is discarded.
func (l *ArchiveLedger) FlushPending(keepAll bool) {
	l.mu.Lock()

	var actions []func()

	digests := make([]string, 0, len(l.digests))
	for digest := range l.digests {
		digests = append(digests, digest)
	}
	sort.Strings(digests)

	for _, digest := range digests {
		state := l.digests[digest]

		switch state.status {
		case statusPending:
			if state.held != nil && !state.held.settled {
				l.counters.FailedOpen++
				actions = append(actions, l.resolveFirstCaptureLocked(state.held, true)...)
			}

		case statusRetained:
			actions = append(actions, l.flushRetainedLocked(state, keepAll)...)
		}
	}

	// Any waiter still unsettled has no first capture left to settle it, so it
	// is written against the referent it arrived with.
	for _, digest := range digests {
		state := l.digests[digest]
		for _, waiter := range state.waiters {
			if waiter.settled {
				continue
			}
			l.counters.FailedOpen++
			actions = append(actions, l.submitRevisitLocked(waiter, waiter.external))
		}
		state.waiters = nil
	}

	l.mu.Unlock()
	runArchiveActions(l, actions)
}

// flushRetainedLocked finalises a digest whose first capture was dropped.
func (l *ArchiveLedger) flushRetainedLocked(state *digestState, keepAll bool) []func() {
	unsettled := make([]*ArchiveDecision, 0, len(state.waiters))
	for _, waiter := range state.waiters {
		if !waiter.settled {
			unsettled = append(unsettled, waiter)
		}
	}

	if len(unsettled) == 0 {
		held := state.held
		state.status = statusDiscarded
		state.held = nil

		if held == nil || held.settled {
			return nil
		}

		l.release(held.rec.PayloadBytes())
		return []func(){l.discardRecordLocked(held)}
	}

	if !keepAll {
		actions := make([]func(), 0, len(unsettled))
		for _, waiter := range unsettled {
			actions = append(actions, l.discardRevisitLocked(waiter))
		}
		state.waiters = nil

		held := state.held
		state.status = statusDiscarded
		state.held = nil
		if held != nil && !held.settled {
			l.release(held.rec.PayloadBytes())
			actions = append(actions, l.discardRecordLocked(held))
		}
		return actions
	}

	// Undecided revisits are kept, so one must carry the payload.
	l.counters.FailedOpen++
	return l.settleAgainstRetainedLocked(state, unsettled[0], true)
}

// enforceCapLocked keeps the held payload total under RetentionCap by
// submitting (failing open on) the oldest holders.
func (l *ArchiveLedger) enforceCapLocked() []func() {
	if l.RetentionCap <= 0 || l.retainedBytes <= l.RetentionCap {
		return nil
	}

	var actions []func()

	for l.retainedBytes > l.RetentionCap {
		oldest := l.oldestHolderLocked()
		if oldest == nil {
			break
		}

		l.counters.FailedOpen++

		state := l.digests[oldest.digest]
		if state != nil && state.status == statusRetained {
			// A dropped first capture is written after all, and its queued
			// revisits point at it.
			state.status = statusKept
			state.referent = oldest.rec.Referent()
			state.held = nil

			actions = append(actions, l.submitRecordLocked(oldest))
			l.release(oldest.rec.PayloadBytes())

			for _, waiter := range state.waiters {
				actions = append(actions, l.submitRevisitLocked(waiter, state.referent))
			}
			state.waiters = nil
			continue
		}

		actions = append(actions, l.resolveFirstCaptureLocked(oldest, true)...)
	}

	return actions
}

func (l *ArchiveLedger) oldestHolderLocked() *ArchiveDecision {
	var oldest *ArchiveDecision

	for _, state := range l.digests {
		held := state.held
		if held == nil || held.settled || held.rec == nil {
			continue
		}
		if oldest == nil || held.seq < oldest.seq {
			oldest = held
		}
	}

	return oldest
}

func (l *ArchiveLedger) hold(bytes int) {
	l.retainedBytes += int64(bytes)
	if l.retainedBytes > l.counters.PeakRetainedBytes {
		l.counters.PeakRetainedBytes = l.retainedBytes
	}
}

func (l *ArchiveLedger) release(bytes int) {
	l.retainedBytes -= int64(bytes)
	if l.retainedBytes < 0 {
		l.retainedBytes = 0
	}
}

// The *Locked builders below mark a decision settled and return the archive
// call to run after the mutex is released, since record writes can block.

func (l *ArchiveLedger) submitRecordLocked(d *ArchiveDecision) func() {
	d.settled = true
	l.counters.Kept++
	rec := d.rec
	notify := d.resolvedNotifier(true)
	return func() {
		l.report(rec.Submit())
		notify()
	}
}

func (l *ArchiveLedger) discardRecordLocked(d *ArchiveDecision) func() {
	d.settled = true
	l.counters.Dropped++
	rec := d.rec
	notify := d.resolvedNotifier(false)
	return func() {
		l.report(rec.Discard())
		notify()
	}
}

// submitRevisitLocked is the one place that does not fail open: a revisit
// with an invalid referent would dangle at replay, so it is discarded.
func (l *ArchiveLedger) submitRevisitLocked(d *ArchiveDecision, ref Referent) func() {
	d.settled = true
	rev := d.rev

	if !ref.valid() {
		l.counters.Dropped++
		digest := d.digest
		notify := d.resolvedNotifier(false)
		return func() {
			l.report(fmt.Errorf("revisit %s: no referent to point at", digest))
			l.report(rev.Discard())
			notify()
		}
	}

	l.counters.RevisitsWritten++
	notify := d.resolvedNotifier(true)
	return func() {
		l.report(rev.SubmitAs(ref))
		notify()
	}
}

func (l *ArchiveLedger) discardRevisitLocked(d *ArchiveDecision) func() {
	d.settled = true
	l.counters.Dropped++
	rev := d.rev
	notify := d.resolvedNotifier(false)
	return func() {
		l.report(rev.Discard())
		notify()
	}
}

// promoteRevisitLocked writes d as a full response carrying source's payload.
// If the payload cannot be read, the revisit is discarded instead.
func (l *ArchiveLedger) promoteRevisitLocked(d *ArchiveDecision, source PendingRecord) func() {
	d.settled = true
	l.counters.Promoted++
	rev := d.rev
	bytes := source.PayloadBytes()
	digest := d.digest
	notifyKept := d.resolvedNotifier(true)
	notifyLost := d.resolvedNotifier(false)

	return func() {
		payload, err := source.PayloadReader()
		if err != nil {
			l.report(fmt.Errorf("promote %s: payload unavailable: %w", digest, err))
			l.report(rev.Discard())
			notifyLost()
			return
		}

		if err := rev.Promote(payload, bytes); err != nil {
			l.report(err)
			notifyLost()
			return
		}

		notifyKept()
	}
}

// resolvedNotifier takes the callback under the lock and returns a func that
// runs it outside the lock.
func (d *ArchiveDecision) resolvedNotifier(archived bool) func() {
	fn := d.onResolved
	d.onResolved = nil

	if fn == nil {
		return func() {}
	}

	return func() { fn(archived) }
}

func (l *ArchiveLedger) report(err error) {
	if err == nil {
		return
	}

	l.mu.Lock()
	l.counters.Errors++
	l.mu.Unlock()

	if l.OnError != nil {
		l.OnError(err)
	}
}

func runArchiveActions(l *ArchiveLedger, actions []func()) {
	for _, action := range actions {
		if action != nil {
			action()
		}
	}
}

// removeDecision filters target out of list in place, reusing its backing
// array.
func removeDecision(list []*ArchiveDecision, target *ArchiveDecision) []*ArchiveDecision {
	out := list[:0]
	for _, d := range list {
		if d != target {
			out = append(out, d)
		}
	}
	return out
}
