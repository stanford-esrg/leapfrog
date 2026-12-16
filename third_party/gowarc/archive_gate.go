package warc

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"
)

// Leapfrog fork addition: the archive gate.
//
// Without a gate, writeWARCFromConnection hands each assembled batch straight
// to the WARC rotator, so a response is archived as a side effect of being
// fetched -- before the caller has even read its body, let alone parsed it. A
// gate redirects that handoff to a channel the caller owns, so an archival
// decision that depends on the parsed response can be made before anything
// reaches disk. The caller then submits the batch (SubmitBatch) or releases it
// unwritten (DiscardBatch).
//
// This follows the same shape as ContextKeyFeedback and ContextKeyWrappedConn:
// a per-request value carried on the request's context and read on the
// connection's own goroutine. Per-request rather than per-client because the
// decision is per-response, and because DiscardHook -- the only pre-write hook
// upstream offers -- gets neither the target URI nor a usable body.
const (
	// ContextKeyArchiveGate is the context key for a request's archive gate.
	// Use WithArchiveGate() for convenience.
	ContextKeyArchiveGate contextKey = "archiveGate"
)

// WithArchiveGate routes the WARC batches produced for this request to gate
// instead of to the rotator. The caller owns every batch it receives and must
// pass each one to SubmitBatch or DiscardBatch; a batch that is neither holds
// its spooled content open for the life of the process.
//
// A request that follows redirects opens one connection per hop (keep-alives
// are disabled), and each connection produces its own batch, so a gate can
// receive more than one. Size the channel for the hops a request may take;
// a send that would block falls through to the rotator instead of stalling
// the connection goroutine, so an undersized gate loses the decision, not the
// capture.
//
// Example:
//
//	gate := make(chan *warc.RecordBatch, 8)
//	req = req.WithContext(warc.WithArchiveGate(req.Context(), gate))
//	// ... perform request, then drain gate ...
func WithArchiveGate(ctx context.Context, gate chan *RecordBatch) context.Context {
	return context.WithValue(ctx, ContextKeyArchiveGate, gate)
}

// archiveGateFrom returns the request's gate, or nil if it has none.
func archiveGateFrom(ctx context.Context) chan *RecordBatch {
	value := ctx.Value(ContextKeyArchiveGate)
	if value == nil {
		return nil
	}

	gate, ok := value.(chan *RecordBatch)
	if !ok {
		return nil
	}

	return gate
}

// SubmitBatch archives a gated batch by handing it to the WARC writer pool.
//
// Close closes the writer channel, so a submit that races shutdown would send
// on a closed channel; that is returned as an error rather than allowed to
// panic, since the gate's owner is holding real captures and needs to know it
// lost them. Drain every gate before calling Close (see WithArchiveGate).
func (c *CustomHTTPClient) SubmitBatch(batch *RecordBatch) (err error) {
	if batch == nil || len(batch.Records) == 0 {
		return nil
	}

	defer func() {
		if recovered := recover(); recovered != nil {
			err = fmt.Errorf("SubmitBatch: WARC writer is closed: %v", recovered)
		}
	}()

	c.WARCWriter <- batch
	return nil
}

// DiscardBatch releases a gated batch without archiving it, closing each
// record's spooled content so the temp file backing it is freed.
//
// Anything waiting on the batch's FeedbackChan is released as well: a
// discarded batch never reaches the rotator, so nothing else will ever signal
// it. Discarding a batch twice is a no-op.
func (c *CustomHTTPClient) DiscardBatch(batch *RecordBatch) error {
	if batch == nil {
		return nil
	}

	var errs []error

	for _, r := range batch.Records {
		if r == nil || r.Content == nil {
			continue
		}
		if closeErr := r.Content.Close(); closeErr != nil {
			errs = append(errs, closeErr)
		}
	}

	batch.Records = nil

	if batch.FeedbackChan != nil {
		close(batch.FeedbackChan)
		batch.FeedbackChan = nil
	}

	return errors.Join(errs...)
}

// RegisterLocalDedupe records that the record at targetURI holds
// payloadDigest, so later captures of the same payload become revisit records
// pointing at it.
//
// writeWARCFromConnection registers this inline for ungated requests, but
// skips it for gated ones -- a payload advertised before its record is
// archived can attract revisits that end up pointing at a record that was
// dropped. The gate's owner calls this once it has actually archived the
// record, which is also what lets it repoint the digest at a different record
// after promoting one.
func (c *CustomHTTPClient) RegisterLocalDedupe(
	payloadDigest string,
	targetURI string,
	recordID string,
	date time.Time,
	size int,
) {
	if !c.dedupeOptions.LocalDedupe || c.dedupeHashTable == nil {
		return
	}
	if payloadDigest == "" || slices.Contains(emptyPayloadDigests, payloadDigest) {
		return
	}

	c.dedupeHashTable.Set(payloadDigest, revisitRecord{
		responseUUID: recordID,
		size:         size,
		targetURI:    targetURI,
		date:         date,
	})
}

// PayloadReader returns a reader over just the payload of the record's HTTP
// message -- Content with the header block skipped -- rewound and ready to
// read.
//
// This exists so a revisit record's headers can be paired with the payload of
// a capture that was not archived, producing a full response record for a URL
// whose own capture was dropped.
//
// The record keeps ownership of Content and the returned reader shares its
// cursor, so read it to completion before touching the record again.
func (r *Record) PayloadReader() (io.Reader, error) {
	if r == nil || r.Content == nil {
		return nil, errors.New("PayloadReader: record has no content")
	}

	offset, err := findEndOfHeadersOffset(r.Content)
	if err != nil {
		return nil, fmt.Errorf("PayloadReader: %w", err)
	}

	if _, err := r.Content.Seek(int64(offset), io.SeekStart); err != nil {
		return nil, fmt.Errorf("PayloadReader: seek to payload: %w", err)
	}

	return r.Content, nil
}

// PayloadLength is the size of the record's payload -- Content minus the HTTP
// header block. Distinct from the record's own Content-Length header, which
// covers the whole message.
//
// A promoted record needs this to declare an accurate Content-Length for the
// body it adopts, and the gate's owner needs it to account for how much it is
// holding while decisions are outstanding.
func (r *Record) PayloadLength() (int64, error) {
	if r == nil || r.Content == nil {
		return 0, errors.New("PayloadLength: record has no content")
	}

	offset, err := findEndOfHeadersOffset(r.Content)
	if err != nil {
		return 0, fmt.Errorf("PayloadLength: %w", err)
	}

	end, err := r.Content.Seek(0, io.SeekEnd)
	if err != nil {
		return 0, fmt.Errorf("PayloadLength: seek to end: %w", err)
	}

	if _, err := r.Content.Seek(0, io.SeekStart); err != nil {
		return 0, fmt.Errorf("PayloadLength: rewind: %w", err)
	}

	length := end - int64(offset)
	if length < 0 {
		return 0, nil
	}

	return length, nil
}
