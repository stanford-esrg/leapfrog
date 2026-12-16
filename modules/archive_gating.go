package modules

import (
	"context"
	"fmt"
	"sync"
	"time"

	warc "github.com/internetarchive/gowarc"
)

// defaultGateBuffer sizes one fetch's gate. A request produces one batch per
// redirect hop, at most 11 under Go's default redirect cap; the rest is
// headroom, because a full gate silently falls back to immediate archival.
const defaultGateBuffer = 50

// defaultFinalBatchTimeout bounds the wait for a request's final batch, which
// normally arrives as soon as the body is closed. It elapses only when the
// batch is never coming (a gowarc error, or a full gate).
const defaultFinalBatchTimeout = 2 * time.Second

// ArchiveGating holds a fetch's archival decision open until its response has
// been parsed. It is set up only when post-parse filtering is on. A gate (see
// warc.WithArchiveGate) is a per-request channel that diverts the records
// gowarc would write from the connection goroutine to here, and the ledger
// decides what reaches disk.
//
// Only resource fetches are gated. Pages are never dropped, and leaving them
// ungated lets gowarc register their payloads for dedupe inline, so a revisit
// of a page always points at an archived record.
type ArchiveGating struct {
	Ledger   *ArchiveLedger
	Archiver WARCBatchArchiver

	// TempDir is where a promoted record spools the payload it adopts.
	TempDir string

	// Ctx is the crawl context; its cancellation ends waits for batches.
	Ctx context.Context

	// FinalBatchTimeout overrides defaultFinalBatchTimeout when positive.
	FinalBatchTimeout time.Duration

	// pool recycles gate channels. Begin drains a recycled gate first, so a
	// batch arriving after its fetch stopped collecting is still archived.
	pool chan chan *warc.RecordBatch

	mu       sync.Mutex
	counters GatingCounters
}

// GatingCounters reports what the gate did, for the run summary.
type GatingCounters struct {
	// Gated counts fetches whose final response was held for a verdict.
	Gated int

	// HopsReleased counts redirect-hop records archived without a verdict.
	HopsReleased int

	// FinalBatchMissing counts fetches whose final batch did not arrive before
	// the timeout or crawl cancellation; its record, if any, is archived
	// without a verdict. It should stay zero.
	FinalBatchMissing int

	// StragglersReleased counts batches found in a recycled gate and archived
	// unconditionally.
	StragglersReleased int

	// Unwrappable counts batches the wrappers rejected, archived as-is.
	Unwrappable int

	Errors int
}

// NewArchiveGating returns a gating stage that registers captures with
// ledger. workers is the crawl's worker count, which sizes the gate pool.
func NewArchiveGating(
	ctx context.Context,
	ledger *ArchiveLedger,
	archiver WARCBatchArchiver,
	tempDir string,
	workers int,
) *ArchiveGating {
	if workers <= 0 {
		workers = 1
	}

	return &ArchiveGating{
		Ledger:            ledger,
		Archiver:          archiver,
		TempDir:           tempDir,
		Ctx:               ctx,
		FinalBatchTimeout: defaultFinalBatchTimeout,
		pool:              make(chan chan *warc.RecordBatch, workers),
	}
}

// Counters returns a snapshot of the gating counters.
func (g *ArchiveGating) Counters() GatingCounters {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.counters
}

func (g *ArchiveGating) count(f func(*GatingCounters)) {
	g.mu.Lock()
	f(&g.counters)
	g.mu.Unlock()
}

// Begin returns a gate to attach to a request's context, or nil if gating is
// off. Every gate must be handed back through Collect or Abandon.
func (g *ArchiveGating) Begin() chan *warc.RecordBatch {
	if g == nil {
		return nil
	}

	var gate chan *warc.RecordBatch

	select {
	case gate = <-g.pool:
		// Leftovers belong to a finished fetch; no verdict is coming.
		for {
			select {
			case batch := <-gate:
				g.releaseImmediately(batch)
				g.count(func(c *GatingCounters) { c.StragglersReleased++ })
				continue
			default:
			}
			break
		}
	default:
		gate = make(chan *warc.RecordBatch, defaultGateBuffer)
	}

	return gate
}

// Abandon returns a gate without collecting from it, for a fetch that failed
// before any record could be produced.
func (g *ArchiveGating) Abandon(gate chan *warc.RecordBatch) {
	if g == nil || gate == nil {
		return
	}
	g.recycle(gate)
}

// Collect drains gate and registers the record whose WARC-Target-URI is
// finalURL (the request's last batch) with the ledger, returning the decision
// the caller must resolve after parsing. Redirect-hop batches are archived
// immediately. It returns nil, leaving nothing to resolve, if the final batch
// does not arrive in time or cannot be wrapped.
func (g *ArchiveGating) Collect(gate chan *warc.RecordBatch, finalURL string) *ArchiveDecision {
	if g == nil || gate == nil {
		return nil
	}

	defer g.recycle(gate)

	timeout := g.FinalBatchTimeout
	if timeout <= 0 {
		timeout = defaultFinalBatchTimeout
	}

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	var final *warc.RecordBatch

	for final == nil {
		select {
		case batch := <-gate:
			if batchTargetURI(batch) == finalURL {
				final = batch
				continue
			}

			// A redirect hop: tiny, and replay needs it to follow the chain.
			g.releaseImmediately(batch)
			g.count(func(c *GatingCounters) { c.HopsReleased++ })

		case <-g.done():
			g.count(func(c *GatingCounters) { c.FinalBatchMissing++ })
			return nil

		case <-timer.C:
			g.count(func(c *GatingCounters) { c.FinalBatchMissing++ })
			return nil
		}
	}

	// Anything still buffered is an earlier hop that arrived out of order.
	for {
		select {
		case batch := <-gate:
			g.releaseImmediately(batch)
			g.count(func(c *GatingCounters) { c.HopsReleased++ })
			continue
		default:
		}
		break
	}

	return g.register(final)
}

// register hands one batch to the ledger as either a payload-bearing record
// or a revisit, depending on what gowarc made of it.
func (g *ArchiveGating) register(batch *warc.RecordBatch) *ArchiveDecision {
	record, err := soleRecord(batch)
	if err != nil {
		g.reportUnwrappable(batch, err)
		return nil
	}

	digest := record.Header.Get("WARC-Payload-Digest")

	switch record.Header.Get("WARC-Type") {
	case "revisit":
		revisit, err := newGatedRevisit(g.Archiver, batch, g.TempDir)
		if err != nil {
			g.reportUnwrappable(batch, err)
			return nil
		}

		external := Referent{
			TargetURI: record.Header.Get("WARC-Refers-To-Target-URI"),
			Date:      refersToDate(record),
			RecordID:  bareRecordID(record.Header.Get("WARC-Refers-To")),
		}

		g.count(func(c *GatingCounters) { c.Gated++ })
		return g.Ledger.RegisterRevisit(digest, external, revisit)

	case "response":
		rec, err := newGatedRecord(g.Archiver, batch)
		if err != nil {
			g.reportUnwrappable(batch, err)
			return nil
		}

		g.count(func(c *GatingCounters) { c.Gated++ })
		return g.Ledger.RegisterFirstCapture(digest, rec)

	default:
		g.reportUnwrappable(batch, fmt.Errorf(
			"unexpected gated WARC-Type %q", record.Header.Get("WARC-Type")))
		return nil
	}
}

// DrainPool archives anything left in recycled gates. Called once at
// shutdown, before the WARC client is closed.
func (g *ArchiveGating) DrainPool() {
	if g == nil {
		return
	}

	for {
		select {
		case gate := <-g.pool:
			for {
				select {
				case batch := <-gate:
					g.releaseImmediately(batch)
					g.count(func(c *GatingCounters) { c.StragglersReleased++ })
					continue
				default:
				}
				break
			}
			continue
		default:
		}
		break
	}
}

// releaseImmediately archives a batch with no verdict and registers its
// payload for dedupe, as an ungated request would have.
func (g *ArchiveGating) releaseImmediately(batch *warc.RecordBatch) {
	if batch == nil {
		return
	}

	// Read everything before submitting: the writer then owns the batch and
	// seeks its content, and a late PayloadLength (which also seeks) could
	// truncate the record being written.
	var (
		dedupe   bool
		digest   string
		referent Referent
		payload  int64
	)

	if record, err := soleRecord(batch); err == nil &&
		record.Header.Get("WARC-Type") == "response" {
		if length, err := record.PayloadLength(); err == nil {
			dedupe = true
			digest = record.Header.Get("WARC-Payload-Digest")
			referent = referentFor(record, batch)
			payload = length
		}
	}

	if err := g.Archiver.SubmitBatch(batch); err != nil {
		g.count(func(c *GatingCounters) { c.Errors++ })
		return
	}

	if dedupe {
		g.Archiver.RegisterLocalDedupe(
			digest,
			referent.TargetURI,
			referent.RecordID,
			referent.Date,
			int(payload),
		)
	}
}

func (g *ArchiveGating) reportUnwrappable(batch *warc.RecordBatch, err error) {
	g.count(func(c *GatingCounters) { c.Unwrappable++ })

	if g.Ledger != nil && g.Ledger.OnError != nil {
		g.Ledger.OnError(fmt.Errorf("archive gate: %w", err))
	}

	// Keep the capture even though the decision is lost.
	g.releaseImmediately(batch)
}

func (g *ArchiveGating) recycle(gate chan *warc.RecordBatch) {
	select {
	case g.pool <- gate:
	default:
		// Dropped; batches arriving later would be lost. The pool is sized
		// to the worker count, the most gates that can be in flight.
	}
}

// done returns the crawl context's Done channel. Without a context it returns
// nil, which never fires, so only the timeout ends a wait.
func (g *ArchiveGating) done() <-chan struct{} {
	if g.Ctx == nil {
		return nil
	}
	return g.Ctx.Done()
}

func batchTargetURI(batch *warc.RecordBatch) string {
	record, err := soleRecord(batch)
	if err != nil {
		return ""
	}
	return record.Header.Get("WARC-Target-URI")
}

func refersToDate(record *warc.Record) time.Time {
	raw := record.Header.Get("WARC-Refers-To-Date")
	if raw == "" {
		return time.Time{}
	}

	parsed, err := time.Parse(time.RFC3339Nano, raw)
	if err != nil {
		return time.Time{}
	}

	return parsed
}
